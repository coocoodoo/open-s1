#!/usr/bin/env python3
"""Pretend printer: plays the control chips of a Kobra S1 on a PC.

    pretend_printer.py --config printer.cfg --dictionary chip.dict.json
                       --dir /tmp/pretend [--sensors temperature_sensors.cfg]
                       [--heat-speed 1] [--filament 0|1] [--ace 0..4]

For every "[mcu ...]" section of the printer config it opens a pseudo
serial port and answers there like the chip's firmware would: it serves
the command list, takes the configuration, reports temperatures that follow
the heater power, counts motor steps into a head position, raises the end
stops when the head reaches the frame, and raises the nozzle-touch signal
when the nozzle reaches the bed (only while the strain gauge is switched
on, like on the real head).

It writes into --dir:
    printer.cfg     the given config with the serial ports replaced
    <chip>.tty      the pseudo serial ports (links)
    state.json      where the head is, temperatures, what went wrong
    sim.log         what the chips were told that the simulation does not
                    know, and every shutdown

With "--ace 1" a pretend ACE Pro is plugged in as well (pretend_ace.py):
one more pseudo serial port, and a model of where the filament is that
drives the head's filament switch, the cutter's switch and the filament
tracker.  The cutter's switch reads high while its lever is pressed against
the front of the printer (X >= 259 and Y <= 2).

Like the real chips it shuts down on a heater left on without refresh, a
temperature reading out of range, or a move scheduled in the past.  That
is the point: an engine that would trip the real chips trips here first.

The head carries two sensors that follow the motor steps the engine sends:

  * the vibration sensor sits on a frame that rings (RING_X=44.2 and
    RING_Y=39.8 Hz, RING_DAMPING=0.08).  ACCEL=sc7a20 plugs in the other
    kind of sensor, ACCEL=none one that does not answer.
  * the gauge also feels the pressure in the nozzle, which follows the
    extruder with a delay (PA_TRUE=0.030 s between 1 and 6 mm/s of
    filament, PA_THIN=0.6 for plastic that thins, 1 for a plain liquid;
    PA_NOISE=300 counts).  Without filament in the head there is none.

Nothing here comes from Anycubic's firmware: the wire format is Klipper's
(GPLv3, https://www.klipper3d.org/Protocol.html) and the rest is a model.
"""
import argparse
import json
import math
import os
import pty
import random
import re
import select
import sys
import termios
import time
import tty
import zlib

MESSAGE_MIN, MESSAGE_MAX, SYNC, DEST, SEQ_MASK = 5, 64, 0x7E, 0x10, 0x0F
PAST_WARN, PAST_FAIL = 0.002, 0.050  # seconds a scheduled event may be late


def crc16(buf):
    crc = 0xFFFF
    for data in buf:
        data ^= crc & 0xFF
        data ^= (data & 0x0F) << 4
        crc = ((data << 8) | (crc >> 8)) ^ (data >> 4) ^ (data << 3)
        crc &= 0xFFFF
    return crc


def enc_int(v, out):
    v = int(v)
    if v >= 0x80000000:
        v -= 1 << 32
    if v >= 0xC000000 or v < -0x4000000:
        out.append((v >> 28) & 0x7F | 0x80)
    if v >= 0x180000 or v < -0x80000:
        out.append((v >> 21) & 0x7F | 0x80)
    if v >= 0x3000 or v < -0x1000:
        out.append((v >> 14) & 0x7F | 0x80)
    if v >= 0x60 or v < -0x20:
        out.append((v >> 7) & 0x7F | 0x80)
    out.append(v & 0x7F)


def dec_int(buf, pos):
    c = buf[pos]
    pos += 1
    v = c & 0x7F
    if (c & 0x60) == 0x60:
        v |= -0x20
    while c & 0x80:
        c = buf[pos]
        pos += 1
        v = (v << 7) | (c & 0x7F)
    return v, pos


SIGNED = {"%i", "%hi"}


class Dictionary:
    def __init__(self, path):
        self.raw = open(path, "rb").read()
        doc = json.loads(self.raw)
        self.packed = zlib.compress(self.raw)
        self.by_id, self.by_name = {}, {}
        for group in ("commands", "responses"):
            for fmt, mid in doc[group].items():
                parts = fmt.split()
                params = [tuple(p.split("=")) for p in parts[1:]]
                self.by_id[mid] = (parts[0], params)
                self.by_name[parts[0]] = (mid, params)
        self.pins, self.strings = {}, {}
        for name, val in doc.get("enumerations", {}).get("pin", {}).items():
            if isinstance(val, list):
                root = name.rstrip("0123456789")
                first = int(name[len(root):] or 0)
                for i in range(val[1]):
                    self.pins[f"{root}{first + i}"] = val[0] + i
            else:
                self.pins[name] = val
        for text, val in doc.get("enumerations", {}).get("static_string_id", {}).items():
            self.strings[text] = val
        self.config = doc.get("config", {})

    def decode(self, payload):
        """Yield (name, {param: value}) for each command in a block."""
        pos = 0
        while pos < len(payload):
            mid, pos = dec_int(payload, pos)
            if mid not in self.by_id:
                yield "?unknown", {"id": mid}
                return
            name, params = self.by_id[mid]
            args = {}
            for pname, ptype in params:
                if ptype.endswith("s"):
                    n = payload[pos]
                    args[pname] = bytes(payload[pos + 1:pos + 1 + n])
                    pos += 1 + n
                else:
                    v, pos = dec_int(payload, pos)
                    args[pname] = v if ptype in SIGNED else v & 0xFFFFFFFF
            yield name, args

    def encode(self, name, **args):
        mid, params = self.by_name[name]
        out = []
        enc_int(mid, out)
        for pname, ptype in params:
            v = args[pname]
            if ptype.endswith("s"):
                out.append(len(v))
                out.extend(v)
            else:
                enc_int(v, out)
        return out


def read_config(path):
    """A printer config as {section: {option: value}} (first line of each value)."""
    doc, section, option = {}, None, None
    for line in open(path, encoding="utf-8", errors="replace"):
        bare = line.split("#")[0].rstrip()
        if not bare.strip():
            continue
        if bare[0] in " \t":
            continue
        m = re.match(r"\[(.+?)\]", bare)
        if m:
            section = m.group(1).strip()
            doc.setdefault(section, {})
            continue
        m = re.match(r"([A-Za-z0-9_]+)\s*[:=]\s*(.*)", bare)
        if m and section is not None:
            option = m.group(1)
            doc[section][option] = m.group(2).strip()
    return doc


def pin_of(text):
    """'!nozzle_mcu:PA11' -> ('nozzle_mcu', 'PA11', inverted)"""
    text = text.strip()
    inverted = "!" in text
    text = text.replace("!", "").replace("^", "").replace("~", "")
    chip, _, pin = text.rpartition(":")
    return chip or "mcu", pin.strip(), inverted


class Thermistor:
    """Klipper's thermistor maths, used backwards: temperature -> ADC share."""

    def __init__(self, params, pullup):
        self.pullup = pullup
        t1, r1 = float(params["temperature1"]) + 273.15, float(params["resistance1"])
        if "beta" in params:
            beta = float(params["beta"])
            self.c3 = 0.0
            self.c2 = 1.0 / beta
            self.c1 = 1.0 / t1 - self.c2 * math.log(r1)
            return
        t2, r2 = float(params["temperature2"]) + 273.15, float(params["resistance2"])
        t3, r3 = float(params["temperature3"]) + 273.15, float(params["resistance3"])
        ln1, ln2, ln3 = math.log(r1), math.log(r2), math.log(r3)
        ln3_1, ln3_2, ln3_3 = ln1 ** 3, ln2 ** 3, ln3 ** 3
        inv12, inv13 = 1.0 / t1 - 1.0 / t2, 1.0 / t1 - 1.0 / t3
        ln12, ln13 = ln1 - ln2, ln1 - ln3
        ln3_12, ln3_13 = ln3_1 - ln3_2, ln3_1 - ln3_3
        self.c3 = (inv12 - inv13 * ln12 / ln13) / (ln3_12 - ln3_13 * ln12 / ln13)
        self.c2 = (inv12 - self.c3 * ln3_12) / ln12
        self.c1 = 1.0 / t1 - self.c2 * ln1 - self.c3 * ln3_1

    def share(self, temp_c):
        want = 1.0 / (temp_c + 273.15)
        lo, hi = -5.0, 20.0  # ln(ohms); 1/T rises with ln(R)
        for _ in range(60):
            mid = (lo + hi) / 2
            if self.c1 + self.c2 * mid + self.c3 * mid ** 3 < want:
                lo = mid
            else:
                hi = mid
        r = math.exp((lo + hi) / 2)
        return r / (self.pullup + r)


class Heater:
    """A heater and its sensor: the element warms up first, the sensor
    follows it with a delay, as in a real heater block or bed."""

    def __init__(self, name, gain, loss, lag, ambient=24.0):
        self.name, self.gain, self.loss, self.lag, self.ambient = name, gain, loss, lag, ambient
        self.core = self.temp = ambient
        self.duty = 0.0

    def step(self, dt):
        while dt > 0:
            h = min(dt, 0.05)
            self.core += (self.duty * self.gain - (self.core - self.ambient) * self.loss) * h
            self.temp += (self.core - self.temp) * min(1.0, h / self.lag)
            dt -= h


class Gauge:
    """The strain gauge in the head, as the nozzle chip treats it.

    The chip does not compare the force with a fixed level.  It keeps a fast
    and a slow running average of the readings and raises the touch line
    while the two differ by more than the configured sensitivity, in either
    direction.  So the line rises when the nozzle starts to press on the bed,
    falls again by itself when the force holds still, rises once more when
    the nozzle lifts off, and does not move at all while the gauge is off.
    """
    RATE = 1280.0  # readings per second
    STIFF = 2.0e6  # reading counts per mm the nozzle is pressed in (a guess:
    #                it sets how deep a touch goes, not whether one is seen)

    def __init__(self):
        self.on = False
        self.sens = -2500
        self.slow = self.fast = 0.0
        self.pin = False
        self.owed = 0.0

    def run(self, dt, press):
        if not self.on:
            return
        self.owed += dt * self.RATE
        n = int(self.owed)
        self.owed -= n
        raw = -self.STIFF * press
        for _ in range(min(n, 2000)):
            self.slow += (raw - self.slow) / 128.0
            self.fast += (raw - self.fast) / 32.0
        d = self.fast - self.slow
        self.pin = d < self.sens or d > -self.sens


class Trace:
    """What the motors did, in slices of half a millisecond."""
    SLICE = 0.0005

    def __init__(self):
        self.on, self.mm = False, {}

    def add(self, t, mm):
        k = int(t / self.SLICE)
        self.mm[k] = self.mm.get(k, 0.0) + mm

    def take(self, k):
        return self.mm.pop(k, 0.0)


class Ringing:
    """The head on a frame that gives way: one spring for X, one for Y."""

    def __init__(self):
        env = os.environ.get
        d = float(env("RING_DAMPING") or 0.08)
        self.axes = [[2 * math.pi * float(env("RING_X") or 44.2), d, 0.0, 0.0, 0.0, 0.0],
                     [2 * math.pi * float(env("RING_Y") or 39.8), d, 0.0, 0.0, 0.0, 0.0]]
        self.k = None

    def start(self, now):
        self.k = int(now / Trace.SLICE)
        for ax in self.axes:
            ax[2:] = [0.0, 0.0, 0.0, 0.0]  # head, its speed, motor, its speed

    def until(self, t, traces):
        """Go on to the time t; says how the head is accelerated there."""
        acc = [0.0, 0.0]
        dt, end = Trace.SLICE, int(t / Trace.SLICE)
        while self.k < end:
            a, b = traces["a"].take(self.k), traces["b"].take(self.k)
            for i, moved in ((0, (a + b) / 2), (1, (a - b) / 2)):
                ax = self.axes[i]
                ax[4] += moved
                ax[5] += (moved / dt - ax[5]) * dt / 0.002
                acc[i] = ax[0] ** 2 * (ax[4] - ax[2]) + 2 * ax[1] * ax[0] * (ax[5] - ax[3])
                ax[3] += acc[i] * dt
                ax[2] += ax[3] * dt
            self.k += 1
        return acc


class Melt:
    """The pressure in the nozzle, as the length of filament it holds back."""

    def __init__(self):
        env = os.environ.get
        self.n = float(env("PA_THIN") or 0.6)
        k = float(env("PA_TRUE") or 0.030)
        self.stiff = k * 5.0 / (6.0 ** self.n - 1.0)
        self.counts = 60000.0 / (self.stiff * 6.0 ** self.n)
        self.noise = float(env("PA_NOISE") or 300.0)
        self.held, self.k = 0.0, None

    def until(self, t, trace, filament):
        dt, end = Trace.SLICE, int(t / Trace.SLICE)
        if self.k is None or end - self.k > 20000:
            self.k = end - 1
        while self.k < end:
            mm = trace.take(self.k)
            if filament:
                self.held += mm
                for _ in range(4):
                    out = (max(self.held, 0.0) / self.stiff) ** (1.0 / self.n)
                    self.held = max(0.0, self.held - out * dt / 4)
            else:
                self.held = 0.0
            self.k += 1
        return self.held * self.counts + random.gauss(0.0, self.noise)


class World:
    """The parts of the printer the chips are wired to."""

    def __init__(self, cfg, args):
        sx, sy, sz = cfg["stepper_x"], cfg["stepper_y"], cfg["stepper_z"]
        self.lim = {"x": (float(sx["position_min"]), float(sx["position_max"]) + 1.0),
                    "y": (float(sy["position_min"]), float(sy["position_max"]) + 1.0)}
        # START_Z=<mm>: how high the nozzle stands when the power comes on
        self.pos = {"x": 150.0, "y": 140.0, "z": float(os.environ.get("START_Z") or 12.0), "e": 0.0}
        self.z_top = float(sz["position_max"]) + 5.0
        self.gauge = Gauge()
        self.heat_speed = args.heat_speed
        self.heaters = {"extruder": Heater("extruder", 6.0, 0.016, 2.5),
                        "heater_bed": Heater("heater_bed", 1.0, 0.006, 6.0)}
        # START_WARM=<nozzle>:<bed>: warm already, which saves minutes
        for heater, warm in zip(self.heaters.values(), (os.environ.get("START_WARM") or "").split(":")):
            if warm:
                heater.core = heater.temp = float(warm)
        self.filament = bool(args.filament)
        # FILAMENT_END=<mm>:<seconds>: without an ACE, the filament ends after so much and is new again later
        end = [float(v) for v in (os.environ.get("FILAMENT_END") or "").split(":") if v]
        self.ends_after, self.new_at = (end if len(end) == 2 else None), None
        self.laid = {}  # mm of filament pushed out above the bed, by height
        self.rows = {}  # the same by height and Y, for files that print lines along X
        self.events, self.touches = [], []
        self.deepest_press = 0.0
        self.path = None  # the filament model of the pretend ACE, if there is one
        self.trace = {"a": Trace(), "b": Trace(), "e": Trace()}
        self.ringing, self.melt = Ringing(), Melt()
        self.cutter_down, self.cutter_presses, self.cutter_low_y = False, 0, None

    def bed_z(self, x=None, y=None):
        x = self.pos["x"] if x is None else x
        y = self.pos["y"] if y is None else y
        return -0.0020 * (x - 125.0) - 0.0012 * (y - 125.0)

    def note(self, text):
        stamp = time.strftime("%H:%M:%S")
        self.events.append(f"{stamp} {text}")
        del self.events[:-200]

    def move(self, role, mm):
        p = self.pos
        if role == "a":
            p["x"] += mm / 2
            p["y"] += mm / 2
        elif role == "b":
            p["x"] += mm / 2
            p["y"] -= mm / 2
        elif role == "z":
            p["z"] += mm
        elif role == "e":
            p["e"] += mm
            if mm > 0 and p["y"] < 240.0:  # not over the waste chute
                z = round(p["z"], 2)
                self.laid[z] = self.laid.get(z, 0.0) + mm
                row = f"{z:.1f}/{round(p['y'])}"
                self.rows[row] = self.rows.get(row, 0.0) + mm
            if self.path:
                self.path.extruder_moves(mm)
            elif self.ends_after and self.filament and p["e"] >= self.ends_after[0]:
                self.filament, self.new_at = False, time.time() + self.ends_after[1]
                self.ends_after = None
                self.note("the spool on the holder ran out")
            return
        for axis in ("x", "y"):
            lo, hi = self.lim[axis]
            p[axis] = min(max(p[axis], lo), hi)
        down = p["x"] >= 259.0 and p["y"] <= 2.0
        if down and (self.cutter_low_y is None or p["y"] < self.cutter_low_y):
            self.cutter_low_y = p["y"]
        if down != self.cutter_down:
            self.cutter_down = down
            if down:
                self.cutter_presses += 1
                if self.path:
                    self.path.cut()
                else:
                    self.note("cutter pressed")
        press = self.bed_z() - p["z"]
        if press > self.deepest_press:
            self.deepest_press = press
            if press > 1.0 and not any("CRASH" in e for e in self.events[-3:]):
                self.note(f"CRASH: nozzle {press:.2f} mm into the bed at X{p['x']:.1f} Y{p['y']:.1f}"
                          f" (gauge {'on' if self.gauge.on else 'OFF'})")
        p["z"] = min(p["z"], self.z_top)

    def at_stop(self, axis):
        return self.pos[axis] <= self.lim[axis][0] + 1e-6

    def press(self):
        return max(0.0, self.bed_z() - self.pos["z"])

    def touching(self):
        return self.gauge.pin

    def button(self, role):
        """The level of one of the head's switches."""
        if role == "cutter":
            return self.cutter_down
        if self.new_at and time.time() >= self.new_at:
            self.filament, self.new_at = True, None
            self.note("new filament was pushed into the head")
        return self.path.at_switch() if self.path else self.filament


class Stepper:
    def __init__(self, oid):
        self.oid = oid
        self.role, self.mm, self.invert = None, 0.0, False
        self.queue = []  # [interval, count, add, dir]
        self.base = 0  # 64-bit clock of the last step taken (or the reset clock)
        self.done = 0  # steps taken of queue[0]
        self.next_dir = 0
        self.pos = 0
        self.stop_on = None
        self.need_reset = False  # after an end stop: wait for a new start clock
        self.dropped = 0

    def step_time(self, k):
        i, _, a, _ = self.queue[0]
        return self.base + k * i + a * k * (k - 1) // 2


class Chip:
    def __init__(self, name, serial_path, d, world, cfg, log, tmc_faults=None):
        self.name, self.d, self.world, self.cfg, self.log = name, d, world, cfg, log
        tf = tmc_faults or {}
        self.tmc_fail_addrs = set(tf.get("addrs", ()))
        rate = float(tf.get("rate", 0.0))
        if rate <= 0.0 and self.tmc_fail_addrs:
            rate = 1.0
        self.tmc_fail_rate = rate
        self.tmc_fail_after = int(tf.get("after", 0))
        self.tmc_fail_mode = tf.get("mode", "ff")
        self.tmc_strict_overlap = bool(tf.get("strict_overlap", False))
        seed = tf.get("seed", "")
        self.tmc_rng = random.Random(int(seed)) if str(seed).strip() else random.Random()
        self.master, self.slave = pty.openpty()
        tty.setraw(self.master)
        tty.setraw(self.slave)
        os.set_blocking(self.master, False)
        self.link = serial_path
        if os.path.islink(self.link) or os.path.exists(self.link):
            os.remove(self.link)
        os.symlink(os.ttyname(self.slave), self.link)
        self.freq = float(d.config.get("CLOCK_FREQ", 72000000))
        self.rx, self.tx = bytearray(), bytearray()
        self.unknown = {}
        self.late = 0
        self.trace = bool(os.environ.get("TRACE"))
        self.power_on(time.monotonic())
        self.wire(cfg)

    # ---- wiring: which pin does what -----------------------------------
    def wire(self, cfg):
        self.step_pins, self.stop_pins, self.adc_pins, self.heat_pins = {}, {}, {}, {}
        num = self.d.pins

        def mine(text):
            chip, pin, inv = pin_of(text)
            return (num.get(pin), inv) if chip == self.name else (None, inv)

        for section, role in (("stepper_x", "a"), ("stepper_y", "b"), ("stepper_z", "z"), ("extruder", "e")):
            s = cfg.get(section, {})
            if "step_pin" not in s:
                continue
            pin, _ = mine(s["step_pin"])
            if pin is None:
                continue
            _, _, dir_inv = pin_of(s["dir_pin"])
            full = float(s.get("full_steps_per_rotation", 200)) * float(s.get("microsteps", 16))
            self.step_pins[pin] = (role, float(s["rotation_distance"]) / full, dir_inv)
        for section, axis in (("stepper_x", "x"), ("stepper_y", "y")):
            text = cfg.get(section, {}).get("endstop_pin", "")
            if text and "virtual" not in text:
                pin, _ = mine(text)
                if pin is not None:
                    self.stop_pins[pin] = axis
        if "pin" in cfg.get("probe", {}):
            pin, _ = mine(cfg["probe"]["pin"])
            if pin is not None:
                self.stop_pins[pin] = "probe"
        for section in ("extruder", "heater_bed"):
            s = cfg.get(section, {})
            if "sensor_pin" in s:
                pin, _ = mine(s["sensor_pin"])
                if pin is not None:
                    self.adc_pins[pin] = section
            if "heater_pin" in s:
                pin, _ = mine(s["heater_pin"])
                if pin is not None:
                    self.heat_pins[pin] = section
        ft = cfg.get("filament_tracker", {})
        for opt, role in (("tracker_detect_pin", "filament"), ("tracker_break_pin", "filament"),
                          ("tracker_encoder_pin", "filament_wheel"), ("tracker_block_pin", "filament_wheel")):
            if opt in ft:
                pin, _ = mine(ft[opt])
                if pin is not None:
                    self.adc_pins[pin] = role
        self.button_pins = {}
        hub = cfg.get("filament_hub", {})
        for opt, role in (("switch_pin", "switch"), ("cutter_pin", "cutter")):
            if opt in hub:
                pin, _ = mine(hub[opt])
                if pin is not None:
                    self.button_pins[pin] = role

    def power_on(self, now):
        self.t0 = now
        self.seq = DEST
        self.is_config, self.crc, self.shutdown_text = 0, 0, None
        self.steppers, self.endstops, self.trsyncs = {}, {}, {}
        self.adcs, self.outs, self.tmc = {}, {}, {}
        self.buttons = {}
        self.tmc_regs, self.tmc_writes = {}, {}
        self.tmc_pending = {}
        self.tmc_tx_count = 0
        self.tmc_faults = {"tx": 0, "injected": 0, "overlap": 0}
        self.gauge_oid = None
        self.gauge_report = None  # [ticks between two, clock of the next]
        self.resets = []
        self.accel = None

    # ---- clock ---------------------------------------------------------
    def clock(self, now):
        return int((now - self.t0) * self.freq)

    def ext(self, c32, now64):
        return now64 + ((c32 - now64 + (1 << 31)) & 0xFFFFFFFF) - (1 << 31)

    # ---- output --------------------------------------------------------
    n_in = 0   # commands received, for the recording
    n_out = 0  # answers and reports sent

    def block(self, payload):
        self.n_out += 1
        buf = [MESSAGE_MIN + len(payload), self.seq] + list(payload)
        crc = crc16(buf)
        self.tx.extend(buf + [crc >> 8, crc & 0xFF, SYNC])

    def send(self, name, **args):
        self.block(self.d.encode(name, **args))

    def flush(self):
        while self.tx:
            try:
                n = os.write(self.master, bytes(self.tx[:4096]))
            except BlockingIOError:
                return
            del self.tx[:n]

    def shutdown(self, text, now):
        if self.shutdown_text:
            return
        self.shutdown_text = text
        self.world.note(f"SHUTDOWN of chip '{self.name}': {text}")
        self.log(f"{self.name}: shutdown: {text}")
        for out in self.outs.values():
            out["duty"] = 0.0
            self.apply_out(out)
        for s in self.steppers.values():
            s.queue.clear()
        sid = self.d.strings.get(text, 0)
        self.send("shutdown", clock=self.clock(now) & 0xFFFFFFFF, static_string_id=sid)

    def past(self, when64, now64, what, now):
        late = (now64 - when64) / self.freq
        if late > PAST_FAIL:
            self.shutdown("Timer too close", now)
            self.log(f"{self.name}: {what} was scheduled {late * 1000:.1f} ms in the past")
        elif late > PAST_WARN:
            self.late += 1

    # ---- input ---------------------------------------------------------
    def read(self, now):
        try:
            data = os.read(self.master, 65536)
        except (BlockingIOError, OSError):
            return
        self.rx.extend(data)
        while True:
            if len(self.rx) < MESSAGE_MIN:
                return
            n = self.rx[0]
            if n < MESSAGE_MIN or n > MESSAGE_MAX:
                del self.rx[0]
                continue
            if len(self.rx) < n:
                return
            blk = self.rx[:n]
            crc = crc16(blk[:n - 3])
            if blk[n - 1] != SYNC or blk[n - 3] != crc >> 8 or blk[n - 2] != crc & 0xFF:
                del self.rx[0]
                continue
            del self.rx[:n]
            if blk[1] != self.seq:
                self.block([])  # not the block expected next: say which one is
                continue
            self.seq = ((blk[1] + 1) & SEQ_MASK) | DEST
            for name, args in self.d.decode(blk[2:n - 3]):
                self.command(name, args, now)
            self.block([])

    def command(self, name, a, now):
        self.n_in += 1
        now64 = self.clock(now)
        fn = getattr(self, "cmd_" + name, None)
        if self.shutdown_text and name not in ("get_config", "get_clock", "get_uptime", "identify",
                                               "reset", "clear_shutdown", "emergency_stop",
                                               "tmcuart_send", "stepper_get_position"):
            self.send("is_shutdown", static_string_id=self.d.strings.get(self.shutdown_text, 0))
            return
        if fn is None:
            self.unknown[name] = self.unknown.get(name, 0) + 1
            if self.unknown[name] == 1 and not name.startswith(("config_", "debug_")):
                self.log(f"{self.name}: no model for '{name}' {a}")
            return
        fn(a, now, now64)

    # ---- basics --------------------------------------------------------
    def cmd_identify(self, a, now, now64):
        chunk = self.d.packed[a["offset"]:a["offset"] + a["count"]]
        self.send("identify_response", offset=a["offset"], data=chunk)

    def cmd_get_uptime(self, a, now, now64):
        self.send("uptime", high=(now64 >> 32) & 0xFFFFFFFF, clock=now64 & 0xFFFFFFFF)

    def cmd_get_clock(self, a, now, now64):
        self.send("clock", clock=now64 & 0xFFFFFFFF)

    def cmd_get_config(self, a, now, now64):
        self.send("config", is_config=self.is_config, crc=self.crc,
                  is_shutdown=1 if self.shutdown_text else 0,
                  move_count=1024 if self.is_config else 0)

    def cmd_allocate_oids(self, a, now, now64):
        pass

    def cmd_finalize_config(self, a, now, now64):
        self.is_config, self.crc = 1, a["crc"]
        self.log(f"{self.name}: configured, crc {a['crc']}; no model for: "
                 + (", ".join(sorted(k for k in self.unknown)) or "nothing"))

    def cmd_emergency_stop(self, a, now, now64):
        self.shutdown("Command request", now)

    def cmd_clear_shutdown(self, a, now, now64):
        self.shutdown_text = None

    def cmd_reset(self, a, now, now64):
        self.log(f"{self.name}: reset")
        self.world.note(f"chip '{self.name}' was reset")
        if self.gauge_oid is not None:
            self.world.gauge.on = False
        self.power_on(now)

    # ---- temperatures --------------------------------------------------
    def cmd_config_analog_in(self, a, now, now64):
        self.adcs[a["oid"]] = {"oid": a["oid"], "role": self.adc_pins.get(a["pin"]), "next": None}

    def cmd_query_analog_in(self, a, now, now64):
        adc = self.adcs[a["oid"]]
        adc.update(a)
        adc["next"] = self.ext(a["clock"], now64) if a["rest_ticks"] else None
        adc["bad"] = 0

    def adc_sample(self, role):
        w = self.world
        if role in w.heaters:
            share = self.sensors[role].share(w.heaters[role].temp)
        elif role in ("filament", "filament_wheel"):
            # the tracker, as measured on the real printer with an empty
            # path: the detect pin reads low (0.04) and goes high with
            # filament; the wheel pin rests high (0.94) and goes low and
            # high again as the filament turns its wheel
            here = w.path.at_tracker() if w.path else w.filament
            if role == "filament":
                share = 0.94 if here else 0.04
            else:
                share = 0.04 if (here and w.path and not w.path.wheel_high()) else 0.94
        else:
            share = 0.5
        return int(round(share * float(self.d.config.get("ADC_MAX", 4095))))

    def run_adcs(self, now, now64):
        for adc in self.adcs.values():
            while adc["next"] is not None and adc["next"] <= now64:
                value = self.adc_sample(adc["role"]) * adc["sample_count"]
                adc["next"] += adc["rest_ticks"]
                self.send("analog_in_state", oid=adc["oid"], next_clock=adc["next"] & 0xFFFFFFFF, value=value)
                if adc["range_check_count"] and not adc["min_value"] <= value <= adc["max_value"]:
                    adc["bad"] += 1
                    if adc["bad"] >= adc["range_check_count"]:
                        self.shutdown("ADC out of range", now)
                else:
                    adc["bad"] = 0

    # ---- heaters, fans, other outputs ----------------------------------
    def cmd_config_digital_out(self, a, now, now64):
        self.outs[a["oid"]] = {"role": self.heat_pins.get(a["pin"]), "cycle": 0, "duty": float(a["value"]),
                               "default": float(a["default_value"]), "max": a["max_duration"],
                               "fresh": now64, "pending": [], "pin": a["pin"]}

    def cmd_set_digital_out_pwm_cycle(self, a, now, now64):
        self.outs[a["oid"]]["cycle"] = a["cycle_ticks"]

    def cmd_queue_digital_out(self, a, now, now64):
        out = self.outs[a["oid"]]
        when = self.ext(a["clock"], now64)
        self.past(when, now64, "a heater or fan setting", now)
        duty = a["on_ticks"] / out["cycle"] if out["cycle"] else float(bool(a["on_ticks"]))
        out["pending"].append((when, min(duty, 1.0)))

    def cmd_update_digital_out(self, a, now, now64):
        out = self.outs[a["oid"]]
        out["pending"].append((now64, float(a["value"])))

    def cmd_config_pwm_out(self, a, now, now64):
        top = float(self.d.config.get("PWM_MAX", 255))
        self.outs[a["oid"]] = {"role": self.heat_pins.get(a["pin"]), "cycle": top, "duty": a["value"] / top,
                               "default": a["default_value"] / top, "max": a["max_duration"],
                               "fresh": now64, "pending": [], "pin": a["pin"]}

    def cmd_queue_pwm_out(self, a, now, now64):
        out = self.outs[a["oid"]]
        when = self.ext(a["clock"], now64)
        self.past(when, now64, "a fan or heater power setting", now)
        out["pending"].append((when, min(a["value"] / out["cycle"], 1.0)))

    def apply_out(self, out):
        if out["role"] in self.world.heaters:
            self.world.heaters[out["role"]].duty = out["duty"]

    def run_outs(self, now, now64):
        for out in self.outs.values():
            while out["pending"] and out["pending"][0][0] <= now64:
                when, duty = out["pending"].pop(0)
                if out["role"] is None and (duty > 0) != (out["duty"] > 0):
                    self.log(f"{self.name}: output pin {out['pin']} {'on' if duty > 0 else 'off'} ({duty:.2f})")
                out["duty"], out["fresh"] = duty, when
                self.apply_out(out)
            if (out["max"] and out["duty"] != out["default"] and not out["pending"]
                    and now64 - out["fresh"] > out["max"]):
                self.shutdown("Missed scheduling of next digital out event", now)

    # ---- motors --------------------------------------------------------
    def cmd_config_stepper(self, a, now, now64):
        s = Stepper(a["oid"])
        s.role, s.mm, s.invert = self.step_pins.get(a["step_pin"], (None, 0.0, False))
        self.steppers[a["oid"]] = s

    def cmd_queue_step(self, a, now, now64):
        s = self.steppers[a["oid"]]
        interval, count, add = a["interval"], a["count"], a["add"]
        if add >= 0x8000:
            add -= 0x10000
        if s.need_reset:
            s.dropped += 1
            return
        if not s.queue:
            # the chip counts in 32 bits: the first step is the nearest moment
            # whose low 32 bits are "last step + interval"
            first = self.ext((s.base + interval) & 0xFFFFFFFF, now64)
            s.base = first - interval
            late = (now64 - first) / self.freq
            if late > PAST_FAIL:
                self.shutdown("Stepper too far in past", now)
                self.log(f"{self.name}: a step of motor {s.role} was due {late * 1000:.1f} ms ago")
                return
            if late > PAST_WARN:
                self.late += 1
        s.queue.append([interval, count, add, s.next_dir])

    def cmd_set_next_step_dir(self, a, now, now64):
        self.steppers[a["oid"]].next_dir = a["dir"]

    def cmd_reset_step_clock(self, a, now, now64):
        s = self.steppers[a["oid"]]
        if s.queue:
            self.shutdown("Can't reset time when stepper active", now)
            return
        s.base = a["clock"]
        s.need_reset = False

    def cmd_stepper_get_position(self, a, now, now64):
        self.send("stepper_position", oid=a["oid"], pos=self.steppers[a["oid"]].pos)

    def cmd_stepper_stop_on_trigger(self, a, now, now64):
        self.steppers[a["oid"]].stop_on = a["trsync_oid"]

    def take(self, s, n):
        """Take the next n steps of the stepper's current move."""
        move = s.queue[0]
        sign = 1 if move[3] else -1
        s.pos += sign * n
        trace = self.world.trace.get(s.role)
        if trace and trace.on:
            mm = (-sign if s.invert else sign) * s.mm
            for k in range(s.done + 1, s.done + n + 1):
                trace.add(self.t0 + s.step_time(k) / self.freq, mm)
        if s.role:
            self.world.move(s.role, (-sign if s.invert else sign) * n * s.mm)
        s.done += n
        if s.done >= move[1]:
            s.base = s.step_time(move[1])
            s.queue.pop(0)
            s.done = 0

    def run_steppers(self, now, now64):
        homing = [e for e in self.endstops.values() if e["homing"]]
        if homing:
            # step by step, oldest first, so a stop is seen at the very step
            while True:
                due = [(s.step_time(s.done + 1), s.oid) for s in self.steppers.values()
                       if s.queue and s.step_time(s.done + 1) <= now64]
                if not due:
                    break
                when, oid = min(due)
                self.take(self.steppers[oid], 1)
                if self.check_endstops(when, now):
                    break
            self.check_endstops(now64, now)
            return
        for s in self.steppers.values():
            while s.queue:
                move = s.queue[0]
                if s.step_time(move[1]) <= now64:
                    self.take(s, move[1] - s.done)
                    continue
                lo, hi = s.done, move[1]
                while lo < hi:  # the last step whose time has come
                    mid = (lo + hi + 1) // 2
                    if s.step_time(mid) <= now64:
                        lo = mid
                    else:
                        hi = mid - 1
                if lo > s.done:
                    self.take(s, lo - s.done)
                break

    # ---- end stops and the nozzle touch ---------------------------------
    def cmd_config_endstop(self, a, now, now64):
        self.endstops[a["oid"]] = {"oid": a["oid"], "role": self.stop_pins.get(a["pin"]),
                                   "homing": 0, "pin_value": 1, "trsync": None, "reason": 0, "start": 0}

    def stop_active(self, role):
        w = self.world
        if role == "probe":
            return w.touching()
        if role in ("x", "y"):
            return w.at_stop(role)
        return False

    def cmd_endstop_home(self, a, now, now64):
        e = self.endstops[a["oid"]]
        e["homing"] = 1 if a["sample_count"] else 0
        e["pin_value"], e["trsync"], e["reason"] = a["pin_value"], a["trsync_oid"], a["trigger_reason"]
        if self.trace:
            p = self.world.pos
            self.log(f"{self.name}: end stop {e['role']} watch {'on' if e['homing'] else 'off'} at "
                     f"X{p['x']:.2f} Y{p['y']:.2f} Z{p['z']:.3f}; motors: "
                     + ", ".join(f"{s.role}:pos={s.pos} queued={len(s.queue)} dropped={s.dropped}"
                                 f"{' WAITS-FOR-RESET' if s.need_reset else ''}"
                                 for s in self.steppers.values()))
        e["start"] = self.ext(a["clock"], now64) if e["homing"] else 0
        if e["homing"]:
            self.past(e["start"], now64, "the start of an end stop watch", now)

    def cmd_endstop_query_state(self, a, now, now64):
        e = self.endstops[a["oid"]]
        active = self.stop_active(e["role"])
        level = e["pin_value"] if active else 1 - e["pin_value"]
        self.send("endstop_state", oid=a["oid"], homing=e["homing"], next_clock=now64 & 0xFFFFFFFF, pin_value=level)

    def check_endstops(self, when64, now):
        hit = False
        for e in self.endstops.values():
            if e["homing"] and when64 >= e["start"] and self.stop_active(e["role"]):
                e["homing"] = 0
                hit = True
                p = self.world.pos
                if e["role"] == "probe":
                    self.world.touches.append([round(p["x"], 3), round(p["y"], 3), round(p["z"], 4)])
                    del self.world.touches[:-400]
                else:
                    self.world.note(f"end stop {e['role']} reached at X{p['x']:.2f} Y{p['y']:.2f}")
                self.trigger(e["trsync"], e["reason"], when64)
        return hit

    def cmd_config_trsync(self, a, now, now64):
        self.trsyncs[a["oid"]] = {"oid": a["oid"], "can": 0, "reason": 0, "report": None, "ticks": 0,
                                  "timeout": None, "expire": 0}

    def cmd_trsync_start(self, a, now, now64):
        t = self.trsyncs[a["oid"]]
        t["can"], t["reason"] = 1, 0
        t["ticks"], t["expire"] = a["report_ticks"], a["expire_reason"]
        t["report"] = self.ext(a["report_clock"], now64) if a["report_ticks"] else None
        t["timeout"] = None

    def cmd_trsync_set_timeout(self, a, now, now64):
        self.trsyncs[a["oid"]]["timeout"] = self.ext(a["clock"], now64)

    def cmd_trsync_trigger(self, a, now, now64):
        self.trigger(a["oid"], a["reason"], now64)
        t = self.trsyncs[a["oid"]]
        self.send("trsync_state", oid=t["oid"], can_trigger=t["can"], trigger_reason=t["reason"],
                  clock=now64 & 0xFFFFFFFF)

    def trigger(self, oid, reason, when64):
        t = self.trsyncs.get(oid)
        if t is None or not t["can"]:
            return
        t["can"], t["reason"], t["report"], t["timeout"] = 0, reason, None, None
        if self.trace:
            self.log(f"{self.name}: trigger group {oid} fired, reason {reason}")
        for s in self.steppers.values():
            if s.stop_on == oid:
                s.queue.clear()
                s.done = 0
                s.need_reset = True
        self.send("trsync_state", oid=oid, can_trigger=0, trigger_reason=reason, clock=when64 & 0xFFFFFFFF)

    def run_trsyncs(self, now, now64):
        for t in self.trsyncs.values():
            if t["can"] and t["timeout"] is not None and t["timeout"] <= now64:
                self.trigger(t["oid"], t["expire"], t["timeout"])
            while t["can"] and t["report"] is not None and t["report"] <= now64:
                self.send("trsync_state", oid=t["oid"], can_trigger=1, trigger_reason=0,
                          clock=t["report"] & 0xFFFFFFFF)
                t["report"] += t["ticks"]

    # ---- motor drivers (TMC2209 on one wire) ---------------------------
    @staticmethod
    def tmc_bits(data):
        out = pos = 0
        for d in data:
            out |= ((d << 1) | 0x200) << pos
            pos += 10
        return bytes((out >> (i * 8)) & 0xFF for i in range((pos + 7) // 8))

    @staticmethod
    def tmc_unbits(data):
        val = int.from_bytes(data, "little")
        return bytes((val >> (i * 10 + 1)) & 0xFF for i in range(len(data) * 8 // 10))

    @staticmethod
    def tmc_crc(data):
        crc = 0
        for b in data:
            for _ in range(8):
                crc = ((crc << 1) ^ 0x07) if (crc >> 7) ^ (b & 1) else (crc << 1)
                crc &= 0xFF
                b >>= 1
        return crc

    def cmd_config_tmcuart(self, a, now, now64):
        self.tmc[a["oid"]] = a

    def run_tmc(self, now):
        if not self.tmc_pending:
            return
        done = [oid for oid, (due, _, _) in self.tmc_pending.items() if now >= due]
        for oid in done:
            _, reply, _ = self.tmc_pending.pop(oid)
            self.send("tmcuart_response", oid=oid, read=reply)

    def _tmc_corrupt_reply(self, reply, read_len):
        if self.tmc_fail_mode == "empty" or not read_len:
            return b""
        if self.tmc_fail_mode == "crc" and reply:
            return reply[:-1] + bytes([reply[-1] ^ 0x01])
        return bytes([0xFF] * read_len)

    def cmd_tmcuart_send(self, a, now, now64):
        oid = a["oid"]
        read_len = a["read"]
        self.tmc_tx_count += 1
        self.tmc_faults["tx"] += 1
        if self.tmc_strict_overlap:
            self.run_tmc(now)
            if oid in self.tmc_pending:
                self.tmc_faults["overlap"] += 1
                if self.tmc_faults["overlap"] <= 5:
                    self.log(f"{self.name}: TMC UART overlap on oid={oid} (count={self.tmc_faults['overlap']})")
                due, prev_reply, prev_read_len = self.tmc_pending[oid]
                self.tmc_pending[oid] = (due, self._tmc_corrupt_reply(prev_reply, prev_read_len), prev_read_len)
                self.send("tmcuart_response", oid=oid, read=self._tmc_corrupt_reply(b"", read_len))
                return
        msg = self.tmc_unbits(a["write"])
        if len(msg) < 4:
            self.send("tmcuart_response", oid=oid, read=b"")
            return
        addr = msg[1]
        key = (oid, addr)
        regs = self.tmc_regs.setdefault(key, {0x06: 0x21000000})
        if msg[2] & 0x80 and len(msg) >= 8:
            regs[msg[2] & 0x7F] = int.from_bytes(msg[3:7], "big")
            self.tmc_writes[key] = self.tmc_writes.get(key, 0) + 1
            reply = b""
        else:
            reg = msg[2] & 0x7F
            val = self.tmc_writes.get(key, 0) & 0xFF if reg == 0x02 else regs.get(reg, 0)
            body = bytes([0x05, 0xFF, reg]) + val.to_bytes(4, "big")
            reply = self.tmc_bits(body + bytes([self.tmc_crc(body)])) if read_len else b""
            if read_len and self.tmc_fail_rate > 0.0 and self.tmc_tx_count > self.tmc_fail_after:
                if not self.tmc_fail_addrs or addr in self.tmc_fail_addrs:
                    if self.tmc_fail_rate >= 1.0 or self.tmc_rng.random() < self.tmc_fail_rate:
                        self.tmc_faults["injected"] += 1
                        if self.tmc_faults["injected"] <= 5:
                            self.log(f"{self.name}: TMC UART fault injected (mode={self.tmc_fail_mode}"
                                     f" addr={addr} reg=0x{reg:02x} tx={self.tmc_tx_count})")
                        reply = self._tmc_corrupt_reply(reply, read_len)
        if self.tmc_strict_overlap:
            bits = len(a["write"]) * 8 + read_len * 8
            bit_time = self.tmc.get(oid, {}).get("bit_time") or int(self.freq / 40000)
            wire_s = min(max(bits * bit_time / self.freq, 0.001), 0.005)
            self.tmc_pending[oid] = (now + wire_s, reply, read_len)
        else:
            self.send("tmcuart_response", oid=oid, read=reply)

    # ---- strain gauge, vibration sensor, the rest ----------------------
    def cmd_config_cs1237(self, a, now, now64):
        self.gauge_oid = a["oid"]
        sens = a["sensitivity"]
        self.world.gauge.sens = sens - (1 << 32) if sens >= 1 << 31 else sens

    def cmd_enable_cs1237(self, a, now, now64):
        self.world.gauge.on = bool(a["state"])
        if self.trace:
            self.log(f"{self.name}: strain gauge {'on' if a['state'] else 'off'}")

    def cmd_reset_cs1237(self, a, now, now64):
        self.resets.append(a["count"])
        del self.resets[:-12]

    def cmd_start_cs1237_report(self, a, now, now64):
        trace = self.world.trace["e"]
        trace.on, trace.mm = bool(a["enable"]), {}
        self.world.melt.k = None
        self.gauge_report = [a["ticks"], now64 + a["ticks"]] if a["enable"] else None

    def run_gauge_report(self, now, now64):
        while self.gauge_report and self.gauge_report[1] <= now64:
            t = self.t0 + self.gauge_report[1] / self.freq
            self.gauge_report[1] += self.gauge_report[0]
            w = self.world
            raw = 0
            if w.gauge.on:
                raw = int(-250000 - Gauge.STIFF * w.press() - w.melt.until(t, w.trace["e"], w.button("switch")))
            self.send("cs1237_state", oid=self.gauge_oid, adc=raw & 0xFFFFFFFF, raw=raw & 0xFFFFFFFF, state=0)

    def cmd_query_cs1237_diff(self, a, now, now64):
        self.send("cs1237_diff", oid=a["oid"], diff=0, raw=0)

    # The vibration sensor hangs on the SPI wires of the head's chip.
    def cmd_config_lis2dw12(self, a, now, now64):
        kind = os.environ.get("ACCEL") or "lis2dw12"
        # who it says it is, samples a second (never quite the round number),
        # mm/s^2 for one count, the bits that carry something, the kind the
        # chip's program has to be told
        spec = {"lis2dw12": (0x44, 396.0, 9806.65 / 16384, ~3, 0),
                "sc7a20": (0x11, 1466.0, 9806.65 / 2048, ~15, 2), "none": (0xFF, 400.0, 1.0, ~0, 0)}[kind]
        self.accel = {"oid": a["oid"], "spi": a["spi_oid"], "spec": spec, "regs": {0x0F: spec[0]}, "kind": 0,
                      "start": None, "n": 0, "seq": 0, "data": bytearray()}

    def cmd_set_lis2dw12_chip_type(self, a, now, now64):
        self.accel["kind"] = a["lis_chip_type"]

    def cmd_spi_transfer(self, a, now, now64):
        data, back = bytes(a["data"]), bytes(len(a["data"]))
        ax = self.accel
        if ax and ax["spi"] == a["oid"] and data[0] & 0x80:
            back = bytes([0]) + bytes(ax["regs"].get((data[0] & 0x3F) + i, 0) for i in range(len(data) - 1))
        self.send("spi_transfer_response", oid=a["oid"], response=back)

    def cmd_spi_send(self, a, now, now64):
        data, ax = bytes(a["data"]), self.accel
        if ax and ax["spi"] == a["oid"] and len(data) == 2 and data[0] != 0x0F:
            ax["regs"][data[0] & 0x3F] = data[1]

    def accel_ready(self):
        """Do the registers say what the sensor needs to run?"""
        g, kind = self.accel["regs"].get, self.accel["spec"][4]
        if self.accel["kind"] != kind:
            return False
        if kind == 2:
            return g(0x20) == 0x87 and g(0x24) == 0x40 and g(0x23) == 0x30
        return g(0x20, 0) >> 4 == 7 and g(0x2E, 0) & 0xE0 == 0xC0

    def cmd_query_lis2dw12(self, a, now, now64):
        ax = self.accel
        if not a["rest_ticks"]:
            self.run_accel(now)
            if ax["start"] is not None and ax["data"]:
                self.accel_block()
            ax["start"] = None
            for role in ("a", "b"):
                self.world.trace[role].on, self.world.trace[role].mm = False, {}
            self.cmd_query_lis2dw12_status(a, now, now64)
            return
        if not self.accel_ready():
            self.log(f"{self.name}: the vibration sensor was started without its settings: {ax['regs']}, kind {ax['kind']}")
        ax["start"], ax["n"], ax["seq"], ax["data"] = now, 0, 0, bytearray()
        for role in ("a", "b"):
            self.world.trace[role].on, self.world.trace[role].mm = True, {}
        self.world.ringing.start(now)

    def accel_block(self):
        ax = self.accel
        self.send("lis2dw12_data", oid=ax["oid"], sequence=ax["seq"] & 0xFFFF, data=bytes(ax["data"]))
        ax["data"], ax["seq"] = bytearray(), ax["seq"] + 1

    def run_accel(self, now):
        ax = self.accel
        if not ax or ax["start"] is None or not self.accel_ready():
            return
        _, rate, scale, bits, _ = ax["spec"]
        # 20 ms behind: the other chip's steps of that moment are in by then
        while ax["start"] + (ax["n"] + 1) / rate <= now - 0.02:
            ax["n"] += 1
            x, y = self.world.ringing.until(ax["start"] + ax["n"] / rate, self.world.trace)
            # the sensor lies on its side: its Y is the printer's Z
            raw = [max(-32768, min(32767, int((v + random.gauss(0, 40)) / scale))) & bits & 0xFFFF
                   for v in (x, 9806.65, y)]
            ax["data"] += bytes([v & 0xFF for v in raw] + [v >> 8 for v in raw])
            if len(ax["data"]) == 48:
                self.accel_block()

    def cmd_query_lis2dw12_status(self, a, now, now64):
        ax = self.accel
        waiting = 0
        if ax["start"] is not None:
            waiting = max(0, int((now - ax["start"]) * ax["spec"][1]) - ax["n"])
        self.send("lis2dw12_status", oid=a["oid"], clock=now64 & 0xFFFFFFFF, query_ticks=1500,
                  next_sequence=ax["seq"] & 0xFFFF, buffered=len(ax["data"]), fifo=min(waiting, 31), limit_count=0)

    def cmd_query_ota_local_info(self, a, now, now64):
        self.send("ota_local_info", oid=a["oid"], flag=0, crc32=0, version_major=1, version_minor=4,
                  version_patch=41)

    # ---- buttons: pins that report each change -------------------------
    def cmd_config_buttons(self, a, now, now64):
        self.buttons[a["oid"]] = {"oid": a["oid"], "roles": {}, "on": False, "pressed": 0, "invert": 0,
                                  "reports": [], "acked": 0, "resend": 0.0}

    def cmd_buttons_add(self, a, now, now64):
        if a["oid"] in self.buttons:
            self.buttons[a["oid"]]["roles"][a["pos"]] = self.button_pins.get(a["pin"])

    def cmd_buttons_query(self, a, now, now64):
        b = self.buttons.get(a["oid"])
        if b:
            # the chip starts from "nothing pressed": a pin that already
            # differs from that is reported as its first change
            b.update(on=bool(a["rest_ticks"]), invert=a["invert"], pressed=a["invert"], reports=[], acked=0)

    def cmd_buttons_ack(self, a, now, now64):
        b = self.buttons.get(a["oid"])
        if b:
            del b["reports"][:a["count"]]
            b["acked"] = (b["acked"] + a["count"]) & 0xFF

    def run_buttons(self, now):
        for b in self.buttons.values():
            if not b["on"]:
                continue
            bits = b["invert"]
            for pos, role in b["roles"].items():
                if role is not None:
                    bits = bits | (1 << pos) if self.world.button(role) else bits & ~(1 << pos)
            if bits != b["pressed"] and len(b["reports"]) < 8:
                b["pressed"] = bits
                b["reports"].append(bits)
                b["resend"] = 0.0
            if b["reports"] and now >= b["resend"]:
                b["resend"] = now + 0.05
                self.send("buttons_state", oid=b["oid"], ack_count=b["acked"], state=bytes(b["reports"]))

    def cmd_set_digital_out(self, a, now, now64):
        pass

    def tick(self, now):
        now64 = self.clock(now)
        if not self.shutdown_text:
            self.run_steppers(now, now64)
            self.run_trsyncs(now, now64)
            self.run_outs(now, now64)
            self.run_buttons(now)
            self.run_gauge_report(now, now64)
            self.run_accel(now)
        self.run_adcs(now, now64)
        self.run_tmc(now)
        self.flush()


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--config", required=True)
    ap.add_argument("--dictionary", required=True)
    ap.add_argument("--dir", required=True)
    ap.add_argument("--sensors", default="")
    ap.add_argument("--heat-speed", type=float, default=1.0, help="how many times faster than real heat moves")
    ap.add_argument("--filament", type=int, default=0, help="1: filament is in the head's sensor")
    ap.add_argument("--ace", type=int, default=0, choices=range(5), help="how many pretend ACE Pros are plugged in (pretend_ace.py)")
    ap.add_argument("--seconds", type=float, default=0, help="stop after this long (0: run until stopped)")
    ap.add_argument("--tmc-fail-rate", type=float, default=float(os.environ.get("PRETEND_TMC_FAIL_RATE") or 0.0),
                    help="opt-in TMC UART read corruption rate 0..1 (env: PRETEND_TMC_FAIL_RATE)")
    ap.add_argument("--tmc-fail-addrs", default=os.environ.get("PRETEND_TMC_FAIL_ADDRS", ""),
                    help="comma-separated TMC UART addresses to inject faults on (env: PRETEND_TMC_FAIL_ADDRS)")
    ap.add_argument("--tmc-fail-after", type=int, default=int(os.environ.get("PRETEND_TMC_FAIL_AFTER") or 0),
                    help="allow N TMC UART transactions per chip before fault injection activates (env: PRETEND_TMC_FAIL_AFTER)")
    ap.add_argument("--tmc-fail-mode", choices=("ff", "crc", "empty"),
                    default=os.environ.get("PRETEND_TMC_FAIL_MODE") or "ff",
                    help="corrupted tmcuart_response payload: ff (all 0xFF), crc (flipped CRC bit), empty (env: PRETEND_TMC_FAIL_MODE)")
    ap.add_argument("--tmc-fail-seed", default=os.environ.get("PRETEND_TMC_FAIL_SEED", ""),
                    help="optional RNG seed for deterministic TMC UART fault injection (env: PRETEND_TMC_FAIL_SEED)")
    ap.add_argument("--tmc-strict-overlap", type=int, default=int(os.environ.get("PRETEND_TMC_STRICT_OVERLAP") or 0),
                    help="1: enforce wire-time in-flight overlap detection per TMC UART oid (env: PRETEND_TMC_STRICT_OVERLAP)")
    args = ap.parse_args()

    os.makedirs(args.dir, exist_ok=True)
    logf = open(os.path.join(args.dir, "sim.log"), "a", encoding="utf-8")

    def log(text):
        logf.write(f"{time.strftime('%H:%M:%S')} {text}\n")
        logf.flush()

    cfg = read_config(args.config)
    sensors = read_config(args.sensors) if args.sensors else {}
    world = World(cfg, args)
    d = Dictionary(args.dictionary)

    tmc_addrs = [int(x.strip()) for x in args.tmc_fail_addrs.split(",") if x.strip()]
    tmc_fault_cfg = {
        "rate": args.tmc_fail_rate,
        "addrs": tmc_addrs,
        "after": args.tmc_fail_after,
        "mode": args.tmc_fail_mode,
        "seed": args.tmc_fail_seed,
        "strict_overlap": bool(args.tmc_strict_overlap),
    }
    if tmc_fault_cfg["rate"] > 0.0 or tmc_addrs or tmc_fault_cfg["strict_overlap"]:
        log(f"TMC UART fault model enabled: {tmc_fault_cfg}")

    chips, ports = [], {}
    for section in cfg:
        if section == "mcu" or section.startswith("mcu "):
            name = section.split()[-1]
            ports[section] = os.path.join(args.dir, name + ".tty")
            chips.append(Chip(name, ports[section], d, world, cfg, log, tmc_faults=tmc_fault_cfg))
    # PRECONFIGURED=<crc>: the chips come up already set up by another engine,
    # as they are when one engine is ended and the next one connects.
    if os.environ.get("PRECONFIGURED"):
        for chip in chips:
            chip.is_config, chip.crc = 1, int(os.environ["PRECONFIGURED"])
        log(f"chips start as set up by another engine (crc {os.environ['PRECONFIGURED']})")
    # PRESHUTDOWN=1: the chips come up shut down, as they are when an engine
    # was ended while it held a heater on.
    if os.environ.get("PRESHUTDOWN"):
        for chip in chips:
            chip.shutdown_text = "Missed scheduling of next digital out event"
        log("chips start shut down")
    table = {}
    for section in ("extruder", "heater_bed"):
        kind = cfg[section]["sensor_type"]
        params = sensors.get("thermistor " + kind) or cfg.get("thermistor " + kind)
        if params is None:
            sys.exit(f"no thermistor table for '{kind}' (give --sensors temperature_sensors.cfg)")
        table[section] = Thermistor(params, float(cfg[section].get("pullup_resistor", 4700)))
    for chip in chips:
        chip.sensors = table
    ace = None
    if args.ace:
        import pretend_ace
        ace = pretend_ace.Aces(args.ace, world, args.dir, log)
        world.path = ace.path

    # the engine's copy of the config: same, but with the pretend ports
    out, section = [], None
    for line in open(args.config, encoding="utf-8", errors="replace"):
        m = re.match(r"\s*\[(.+?)\]", line)
        if m:
            section = m.group(1).strip()
        if section in ports and re.match(r"\s*serial\s*[:=]", line):
            line = f"serial: {ports[section]}\n"
        out.append(line)
    with open(os.path.join(args.dir, "printer.cfg"), "w", encoding="utf-8", newline="\n") as f:
        f.writelines(out)
    log("pretend printer up: " + ", ".join(f"{c.name} at {c.link}" for c in chips))

    # RECORD=<file>: a time line of the pretend printer, one JSON value per
    # line, for replaying a run.  A list is a sample (see "cols"), an object
    # with "ev" is something that happened.
    rec = None
    if os.environ.get("RECORD"):
        rec = open(os.environ["RECORD"], "w", encoding="utf-8", newline="\n")
        rec.write(json.dumps({"cols": ["t", "x", "y", "z", "e", "nozzle", "bed", "nozzle_power", "bed_power",
                                       "gauge_on", "touching", "msgs_in", "msgs_out"],
                              "limits": world.lim, "tilt": "bed_z = -0.0020*(x-125) - 0.0012*(y-125)"}) + "\n")
    rec_t0, rec_last, rec_at, rec_events = time.monotonic(), None, 0.0, 0

    last = time.monotonic()
    saved = 0.0
    tap_every, tap_next, tap_until = float(os.environ.get("TAP_EVERY") or 0), 0.0, 0.0
    end = last + args.seconds if args.seconds else None
    fds = {c.master: c for c in chips}
    if ace:
        for one in ace.all:
            fds[one.master] = one
    while end is None or time.monotonic() < end:
        ready, _, _ = select.select(list(fds), [], [], 0.001)
        now = time.monotonic()
        for fd in ready:
            fds[fd].read(now)
        dt = now - last
        last = now
        for h in world.heaters.values():
            h.step(dt * world.heat_speed)
        press = world.press()
        if tap_every and world.gauge.on:
            # TAP_EVERY=<seconds>: a finger taps the nozzle now and then
            # while the gauge is on
            if tap_next == 0.0:
                tap_next = now + tap_every
            if now >= tap_next:
                tap_next, tap_until = now + tap_every, now + 0.1
                world.note("a finger taps the nozzle")
            if now < tap_until:
                press += 0.02
        else:
            tap_next = 0.0
        world.gauge.run(dt, press)
        if ace:
            ace.tick(now, dt)
        for c in chips:
            c.tick(now)
        if rec and now - rec_at >= 0.05:
            rec_at = now
            p, hs = world.pos, world.heaters
            row = [round(p["x"], 2), round(p["y"], 2), round(p["z"], 3), round(p["e"], 1),
                   round(hs["extruder"].temp, 1), round(hs["heater_bed"].temp, 1),
                   round(hs["extruder"].duty, 2), round(hs["heater_bed"].duty, 2),
                   int(world.gauge.on), int(world.gauge.pin),
                   sum(c.n_in for c in chips), sum(c.n_out for c in chips)]
            while rec_events < len(world.events):
                rec.write(json.dumps({"t": round(now - rec_t0, 2), "ev": world.events[rec_events][9:]}) + "\n")
                rec_events += 1
            if row != rec_last:
                rec_last = row
                rec.write(json.dumps([round(now - rec_t0, 2)] + row) + "\n")
                rec.flush()
        if now - saved > 0.25:
            saved = now
            state = {
                "pos": {k: round(v, 4) for k, v in world.pos.items()},
                "bed_under_nozzle": round(world.bed_z(), 4),
                "temps": {k: round(h.temp, 1) for k, h in world.heaters.items()},
                "power": {k: round(h.duty, 3) for k, h in world.heaters.items()},
                "gauge_on": world.gauge.on,
                "gauge_line_high": world.gauge.pin,
                "gauge_resets": [r for c in chips for r in c.resets],
                "deepest_press_mm": round(world.deepest_press, 3),
                "touches": world.touches[-60:],
                "touch_count": len(world.touches),
                "events": world.events[-40:],
                "cutter_down": world.cutter_down,
                "laid_mm": {str(z): round(mm, 1) for z, mm in sorted(world.laid.items()) if mm > 0.5},
                "laid_rows": {row: round(mm, 1) for row, mm in world.rows.items() if mm > 0.05},
                "cutter_presses": world.cutter_presses,
                "cutter_low_y": None if world.cutter_low_y is None else round(world.cutter_low_y, 3),
                "ace": ace.state() if ace else None,
                "chips": {c.name: {"configured": c.is_config, "crc": c.crc, "shutdown": c.shutdown_text,
                                   "late_events": c.late, "no_model": c.unknown,
                                   "tmc_faults": c.tmc_faults} for c in chips},
            }
            tmp = os.path.join(args.dir, "state.json.tmp")
            with open(tmp, "w", encoding="utf-8") as f:
                json.dump(state, f, indent=1)
            os.replace(tmp, os.path.join(args.dir, "state.json"))


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        pass
