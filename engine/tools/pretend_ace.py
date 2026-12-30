#!/usr/bin/env python3
"""Pretend ACE Pro: the filament hub of the pretend printer.

Used by pretend_printer.py when it is started with "--ace 1".  It opens one
more pseudo serial port (<dir>/by-id/usb-ANYCUBIC_ACE_PRETEND-if00) and
answers there in the hub's version 1 wire format:

    FF AA <length, 2 bytes, low first> <JSON> <checksum, 2 bytes, low first> FE

    request  {"id": n, "method": "...", "params": {...}}
    answer   {"id": n, "code": 0, "msg": "success", "result": {...}}

It also keeps the model of where the filament is.  Each slot has a tip that
sits somewhere along one path, in mm from the hub:

    park ..... tracker ......... switch . gear . cutter ... nozzle

    tracker   the printer's filament tracker (two ADC pins on the main chip)
    switch    the filament switch of the head (a pin of the nozzle chip)
    gear      the extruder: from here on only the extruder moves the filament
    cutter    where the cutter's blade goes through
    nozzle    the end; pushing on from here is filament coming out

The hub moves a tip between park and gear, the extruder moves it between
gear and nozzle, and pressing the cutter's lever shortens it to "cutter".

Environment:
    ACE_PATH=<mm>       hub to head switch (default 1900; shorter runs faster)
    ACE_SLOTS=<list>    four slots, "type:r,g,b" or "empty", separated by ";"
                        (default "PLA:230,40,40;PLA:40,60,230;empty;PETG:250,250,250")
    ACE_LOADED=<slot>   this slot starts loaded to the nozzle
    ACE_SHORT=<slot>:<mm>  this slot has only so much filament left on its spool
    ACE_DROP=<n>        leave every n-th request without an answer
    ACE_ASSIST=ready    report "ready" while helping the extruder (default:
                        "busy" with the action "assisting")

Nothing here comes from Anycubic's firmware: it is a model of how the hub
answers, written to try the engine's hub layer on a PC.
"""
import json
import os
import pty
import time
import tty

START_1, START_2, END = 0xFF, 0xAA, 0xFE
WHEEL_MM = 1.865  # filament per change of the tracker's wheel signal


def crc16(buf):
    crc = 0xFFFF
    for data in buf:
        data ^= crc & 0xFF
        data ^= (data & 0x0F) << 4
        crc = ((data << 8) | (crc >> 8)) ^ (data >> 4) ^ (data << 3)
        crc &= 0xFFFF
    return crc


def frame(payload):
    crc = crc16(payload)
    return bytes([START_1, START_2, len(payload) & 0xFF, len(payload) >> 8]) + payload + bytes([crc & 0xFF, crc >> 8, END])


def take_frames(buf):
    """Cut the whole, sound frames out of buf; return (payloads, rest)."""
    out = []
    while True:
        start = buf.find(bytes([START_1, START_2]))
        if start < 0:
            return out, (buf[-1:] if buf[-1:] == bytes([START_1]) else b"")
        buf = buf[start:]
        if len(buf) < 4:
            return out, buf
        size = buf[2] | buf[3] << 8
        if size > 8192:
            buf = buf[2:]
            continue
        total = 4 + size + 3
        if len(buf) < total:
            return out, buf
        payload = buf[4:4 + size]
        if buf[total - 1] == END and (buf[4 + size] | buf[5 + size] << 8) == crc16(payload):
            out.append(payload)
            buf = buf[total:]
        else:
            buf = buf[2:]


class Path:
    """Where each slot's filament tip is."""

    def __init__(self, length, slots, loaded, note, short=None):
        self.switch = float(length)
        self.tracker = round(length * 10 / 19.0)
        self.gear, self.cutter, self.nozzle = self.switch + 15, self.switch + 30, self.switch + 60
        self.park = max(self.tracker - 300.0, 20.0)
        self.tips = [self.park if s else None for s in slots]
        if loaded is not None and self.tips[loaded] is not None:
            self.tips[loaded] = self.nozzle
        # how long each slot's filament is from its tip to its end; None: no end in sight
        self.length = [None] * len(slots)
        if short and self.tips[short[0]] is not None:
            self.length[short[0]] = self.tips[short[0]] + short[1]
        self.note = note
        self.wheel = 0.0      # filament that went through the tracker, both ways
        self.pushed_out = 0.0  # mm that came out of the nozzle
        self.cuts = 0
        self.empty_cuts = 0
        self.jam = False

    def tail(self, i):
        """Where slot i's filament ends (below 0: still on the spool)."""
        return -1e9 if self.length[i] is None else self.tips[i] - self.length[i]

    def spans(self, i, mark):
        tip = self.tips[i]
        return tip is not None and tip >= mark and self.tail(i) < mark

    def front(self):
        """The slot whose filament is in the shared tube, or None."""
        best = None
        for i in range(len(self.tips)):
            if self.spans(i, self.tracker) and (best is None or self.tips[i] > self.tips[best]):
                best = i
        return best

    def at_tracker(self):
        return self.front() is not None

    def at_switch(self):
        return any(self.spans(i, self.switch) for i in range(len(self.tips)))

    def wheel_high(self):
        return int(self.wheel / WHEEL_MM) % 2 == 1

    def _set(self, i, new):
        old = self.tips[i]
        if max(old, new) >= self.tracker:
            self.wheel += abs(min(max(new, self.tracker), 1e9) - min(max(old, self.tracker), 1e9))
        self.tips[i] = new

    def hub_moves(self, i, mm):
        """The hub pushes (mm > 0) or pulls (mm < 0) slot i."""
        tip = self.tips[i]
        if tip is None or self.tail(i) > 0:
            return  # nothing in the hub to move
        if tip > self.gear:
            return  # the extruder holds it
        new = min(tip + mm, self.gear) if mm > 0 else max(tip + mm, 0.0)
        if mm > 0 and tip < self.tracker <= new:
            other = self.front()
            if other is not None and other != i:
                if not self.jam:
                    self.jam = True
                    self.note(f"JAM: slot {i} was pushed into the tube while slot {other} is still in it")
                new = self.tracker - 1.0
        self._set(i, new)

    def extruder_moves(self, mm):
        for i, tip in enumerate(self.tips):
            if tip is None or tip < self.gear - 0.01 or self.tail(i) >= self.gear:
                continue
            new = tip + mm
            if new > self.nozzle:
                out = new - self.nozzle
                self.pushed_out += out
                if self.length[i] is not None:
                    self.length[i] -= out
                    if self.tail(i) > 0 >= self.tail(i) - out:
                        self.note(f"slot {i}: the spool is empty, the end of the filament left the hub")
                if self.tail(i) < self.tracker:
                    self.wheel += out
                new = self.nozzle
            new = max(new, self.gear - 0.5)
            self._set(i, new)
            return

    def cut(self):
        for i, tip in enumerate(self.tips):
            if tip is not None and tip > self.cutter and self.tail(i) < self.cutter:
                if self.length[i] is not None:
                    self.length[i] -= tip - self.cutter
                self.tips[i] = self.cutter
                self.cuts += 1
                self.note(f"cutter pressed: filament of slot {i} cut")
                return
        self.empty_cuts += 1
        self.note("cutter pressed: no filament under the blade")


class Ace:
    def __init__(self, world, run_dir, log):
        self.world, self.log = world, log
        text = os.environ.get("ACE_SLOTS") or "PLA:230,40,40;PLA:40,60,230;empty;PETG:250,250,250"
        self.slots = []
        for part in (text.split(";") + ["empty"] * 4)[:4]:
            part = part.strip()
            if not part or part == "empty":
                self.slots.append(None)
                continue
            kind, _, rgb = part.partition(":")
            colour = [int(v) for v in rgb.split(",")] if rgb else [255, 255, 255]
            self.slots.append({"type": kind, "color": colour})
        loaded = os.environ.get("ACE_LOADED")
        short = None
        if os.environ.get("ACE_SHORT"):
            slot, _, mm = os.environ["ACE_SHORT"].partition(":")
            short = (int(slot), float(mm))
        self.path = Path(float(os.environ.get("ACE_PATH") or "1900"), self.slots,
                         int(loaded) if loaded not in (None, "") else None, world.note, short)
        self.drop = int(os.environ.get("ACE_DROP") or 0)
        self.assist_busy = (os.environ.get("ACE_ASSIST") or "busy") != "ready"
        self.action = None  # {"name", "index", "speed", "left"}
        self.dryer = {"status": "stop", "target_temp": 0, "duration": 0, "remain_time": 0}
        self.dry_left = 0.0
        self.temp = 26.0
        self.rfid = 1
        self.count = 0
        self.seen, self.history, self.refused = {}, [], 0
        self.rx = b""

        self.master, self.slave = pty.openpty()
        tty.setraw(self.master)
        tty.setraw(self.slave)
        os.set_blocking(self.master, False)
        by_id = os.path.join(run_dir, "by-id")
        os.makedirs(by_id, exist_ok=True)
        self.link = os.path.join(by_id, "usb-ANYCUBIC_ACE_PRETEND-if00")
        if os.path.islink(self.link) or os.path.exists(self.link):
            os.remove(self.link)
        os.symlink(os.ttyname(self.slave), self.link)
        self.reqlog = open(os.path.join(run_dir, "ace.log"), "a", encoding="utf-8")
        log(f"pretend ACE at {self.link}: path {self.path.switch:.0f} mm, tracker at {self.path.tracker:.0f},"
            f" tips {self.path.tips}")

    # ---- what the hub says about itself ---------------------------------
    def slot_status(self, i):
        if self.slots[i] is None or self.path.tail(i) > 0:
            return "empty"
        if self.action and self.action["index"] == i:
            return {"feeding": "feeding", "unwinding": "rollback", "assisting": "assisting"}[self.action["name"]]
        return "ready"

    def status(self):
        busy = self.action is not None and (self.action["name"] != "assisting" or self.assist_busy)
        slots = []
        for i, s in enumerate(self.slots):
            slots.append({"index": i, "status": self.slot_status(i), "sku": "PRETEND-%d" % i if s else "",
                          "type": s["type"] if s else "", "color": s["color"] if s else [0, 0, 0],
                          "rfid": 2 if s else 0, "source": 2 if s else 0,
                          "colors": [s["color"] + [255]] if s else [], "icon_type": 0, "remain": 80 if s else 0})
        return {"status": "busy" if busy else "ready", "action": self.action["name"] if busy else "",
                "temp": int(self.temp), "humidity": 31, "enable_rfid": self.rfid, "dryer_status": dict(self.dryer),
                "feed_assist_count": 0, "cont_assist_time": 0.0, "slots": slots, "keystate": 0}

    # ---- requests -------------------------------------------------------
    def read(self, now):
        try:
            data = os.read(self.master, 4096)
        except (BlockingIOError, OSError):
            return
        payloads, self.rx = take_frames(self.rx + data)
        for payload in payloads:
            try:
                req = json.loads(payload)
            except ValueError:
                continue
            self.count += 1
            method, params = req.get("method", ""), req.get("params") or {}
            self.seen[method] = self.seen.get(method, 0) + 1
            if method != "get_status":
                self.history.append(f"{method} {json.dumps(params, separators=(',', ':'))}" if params else method)
                del self.history[:-60]
                self.reqlog.write(f"{time.strftime('%H:%M:%S')} {method} {json.dumps(params)}\n")
                self.reqlog.flush()
            if self.drop and self.count % self.drop == 0:
                continue
            code, msg, result = self.handle(method, params)
            if code:
                self.refused += 1
                self.world.note(f"ACE refused {method} {params}: {msg}")
            answer = {"id": req.get("id"), "code": code, "msg": msg, "result": result}
            try:
                os.write(self.master, frame(json.dumps(answer, separators=(",", ":")).encode()))
            except OSError:
                pass

    def handle(self, method, p):
        ok = (0, "success", {})
        if method == "get_status":
            return 0, "success", self.status()
        if method == "get_info":
            return 0, "success", {"id": 0, "slots": 4, "SN": "PRETEND000000001", "date": "2026-01-01",
                                  "model": "Anycubic Color Engine Pro", "firmware": "V1.3.84",
                                  "structure_version": "0"}
        if method in ("enable_rfid", "disable_rfid"):
            self.rfid = 1 if method == "enable_rfid" else 0
            return ok
        if method == "drying":
            self.dryer = {"status": "drying", "target_temp": int(p.get("temp", 0)),
                          "duration": int(p.get("duration", 0)), "remain_time": int(p.get("duration", 0))}
            self.dry_left = float(p.get("duration", 0)) * 60
            return ok
        if method == "drying_stop":
            self.dryer = {"status": "stop", "target_temp": 0, "duration": 0, "remain_time": 0}
            return ok
        if method in ("continue_filament", "set_fan_speed"):
            return ok

        index = p.get("index")
        if not isinstance(index, int) or not 0 <= index < 4:
            return 1, "FORBIDDEN", {}
        slot = self.slots[index]
        if method == "get_filament_info":
            if slot is None:
                return 0, "success", {"index": index, "sku": "", "brand": "", "type": "", "color": [0, 0, 0],
                                      "extruder_temp": {"min": 0, "max": 0}, "hotbed_temp": {"min": 0, "max": 0},
                                      "diameter": 0.0, "rfid": 0, "source": 0, "colors": [], "icon_type": 0,
                                      "remain": 0}
            return 0, "success", {"index": index, "sku": "PRETEND-%d" % index, "brand": "Pretend",
                                  "type": slot["type"], "color": slot["color"],
                                  "extruder_temp": {"min": 190, "max": 230}, "hotbed_temp": {"min": 50, "max": 60},
                                  "diameter": 1.75, "rfid": 2, "source": 2, "colors": [slot["color"] + [255]],
                                  "icon_type": 0, "remain": 80}
        if method == "filament_recognition":
            return ok
        a = self.action
        mine = a is not None and a["index"] == index
        starts = {"feed_filament": "feeding", "unwind_filament": "unwinding", "start_feed_assist": "assisting"}
        if method in starts:
            if slot is None or a is not None:
                return 1, "FORBIDDEN", {}
            self.action = {"name": starts[method], "index": index, "speed": float(p.get("speed", 0) or 0),
                           "left": float(p.get("length", 0) or 0)}
            return ok
        if method in ("update_feeding_speed", "update_unwinding_speed"):
            want = "feeding" if method == "update_feeding_speed" else "unwinding"
            if mine and a["name"] == want:
                a["speed"] = float(p.get("speed", a["speed"]))
            return ok
        stops = {"stop_feed_filament": "feeding", "stop_unwind_filament": "unwinding", "stop_feed_assist": "assisting"}
        if method in stops:
            if mine and a["name"] == stops[method]:
                self.action = None
            return ok
        return 1, "unknown method", {}

    # ---- time -----------------------------------------------------------
    def tick(self, now, dt):
        a = self.action
        if a and a["name"] in ("feeding", "unwinding"):
            step = min(a["speed"] * dt, a["left"])
            a["left"] -= step
            self.path.hub_moves(a["index"], step if a["name"] == "feeding" else -step)
            if a["left"] <= 1e-9 or (a["name"] == "unwinding" and self.path.tips[a["index"]] <= 0.0):
                self.action = None
        if self.dryer["status"] == "drying":
            self.dry_left -= dt
            self.temp = min(self.temp + dt * 0.5, self.dryer["target_temp"])
            self.dryer["remain_time"] = max(0, int(self.dry_left / 60 + 0.999))
            if self.dry_left <= 0:
                self.dryer = {"status": "stop", "target_temp": 0, "duration": 0, "remain_time": 0}
        else:
            self.temp = max(self.temp - dt * 0.2, 26.0)

    def state(self):
        p = self.path
        return {"action": self.action, "tips": [None if t is None else round(t, 1) for t in p.tips],
                "ends": [None if p.length[i] is None else round(p.tail(i), 1) for i in range(len(p.tips))],
                "marks": {"park": p.park, "tracker": p.tracker, "switch": p.switch, "gear": p.gear,
                          "cutter": p.cutter, "nozzle": p.nozzle},
                "at_tracker": p.at_tracker(), "at_switch": p.at_switch(), "pushed_out_mm": round(p.pushed_out, 1),
                "cuts": p.cuts, "empty_cuts": p.empty_cuts, "jam": p.jam, "dryer": self.dryer,
                "requests": self.seen, "refused": self.refused, "last_requests": self.history[-40:]}
