#!/bin/bash
# Run the engine against the pretend printer (tools/pretend_printer.py).
#
#   tools/pretend_run_wsl.sh <printer config> <chip dictionary .json> <requests file>
#
# The requests file holds one request per line in the words of
# tools/uds_client.py (gcode:..., query:..., until:..., wait:...).
#
# Environment:
#   SENSORS=<temperature_sensors.cfg>  (default: next to the printer config)
#   MUTABLE=<file>     saved values to start with (printer_mutable.cfg)
#   GCODES=<folder>    files to put where the engine looks for print files
#   HEAT_SPEED=<n>     heat moves n times faster than real (default 1; the
#                      printer's own heater tuning only settles at 1)
#   FILAMENT=1         filament is in the head
#   ACE=1              a pretend ACE Pro is plugged in, 2 to 4: several (tools/pretend_ace.py
#                      lists its own settings: ACE_PATH, ACE_SLOTS, ACE_LOADED ...)
#   LAST_Z=<mm>        bed height on record before the engine starts
#   POWER_CUT=1        at the end everything stops in one moment
#   RESUME_FROM=<folder>  put the power loss record of another run in place
#   START_Z=<mm>       how high the nozzle stands at the start
#   ARM=1              run the printer build (dist/arm) under qemu-arm
#   KEEP=1             do not rebuild the engine first
#   RUN=<folder>       where to run (default /tmp/open-s1-pretend)
#   QUIET=1            throw the engine's console output away, as Open S1 does
#                      when it starts the engine on the printer
set -uo pipefail

CFG="$(readlink -f "$1")"
DICT="$(readlink -f "$2")"
REQ="$(readlink -f "$3")"
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
RUN="${RUN:-/tmp/open-s1-pretend}"
SENSORS="${SENSORS:-$(dirname "$CFG")/temperature_sensors.cfg}"
export PATH="$PATH:/usr/local/go/bin:$HOME/go/bin"

TARGET=x64
[ "${ARM:-0}" = 1 ] && TARGET=arm
if [ "${KEEP:-0}" != 1 ]; then
  WORK="${WORK:-/tmp/open-s1-engine-build}" bash "$SRC/tools/build_wsl.sh" "$TARGET" || exit 1
fi

rm -rf "$RUN" && mkdir -p "$RUN/gcodes"
cp "$SRC/dist/$TARGET/gklib" "$SRC/dist/$TARGET/libc_helper.so" "$RUN/"
cp "$SENSORS" "$RUN/temperature_sensors.cfg"
[ -n "${GCODES:-}" ] && cp "$GCODES"/* "$RUN/gcodes/" 2>/dev/null
if [ -n "${MUTABLE:-}" ]; then
  cp "$(readlink -f "$MUTABLE")" "$RUN/printer_mutable.cfg"
  export USE_MUTABLE_CONFIG=1
fi

if [ "${ACE:-0}" != 0 ]; then
  # the engine looks for the hub's port in this folder instead of /dev/serial/by-id
  export S1_ACE_SCAN_DIR="$RUN/by-id"
fi
python3 "$SRC/tools/pretend_printer.py" --config "$CFG" --dictionary "$DICT" --dir "$RUN" \
  --sensors "$SENSORS" --heat-speed "${HEAT_SPEED:-1}" --filament "${FILAMENT:-0}" --ace "${ACE:-0}" \
  >"$RUN/sim.out" 2>&1 &
SIM=$!
for _ in $(seq 1 40); do [ -f "$RUN/state.json" ] && break; sleep 0.1; done
# the engine reads print files from the folder its config names
sed -i "s#^path *[:=].*#path: $RUN/gcodes#" "$RUN/printer.cfg"

cd "$RUN" || exit 1
OUT="$RUN/stdout.log"
[ "${QUIET:-0}" = 1 ] && OUT=/dev/null
export LAST_Z_FILE="$RUN/last_z"
export S1_RESUME_FILE="${S1_RESUME_FILE:-$RUN/resume.json}"
[ -n "${RESUME_FROM:-}" ] && cp "$RESUME_FROM"/resume*.json "$RESUME_FROM"/ams_config.cfg "$RUN/" 2>/dev/null
[ -n "${LAST_Z:-}" ] && printf '%s' "$LAST_Z" >"$LAST_Z_FILE"
if [ "$TARGET" = arm ]; then
  TC="${ARMTC:-$HOME/rv1106-toolchain/arm-rockchip830-linux-uclibcgnueabihf}"
  SYSROOT="$(ls -d "$TC"/*/sysroot 2>/dev/null | head -n 1)"
  QEMU_LD_PREFIX="$SYSROOT" LD_LIBRARY_PATH="$RUN" qemu-arm -E LD_LIBRARY_PATH="$RUN" ./gklib \
    -a "$RUN/uds" -l "$RUN/gklib.log" printer.cfg >"$OUT" 2>"$RUN/stderr.log" &
else
  LD_LIBRARY_PATH="$RUN" ./gklib -a "$RUN/uds" -l "$RUN/gklib.log" printer.cfg >"$OUT" 2>"$RUN/stderr.log" &
fi
ENGINE=$!

for _ in $(seq 1 80); do [ -S "$RUN/uds" ] && break; sleep 0.25; done
sleep "${SETTLE:-3}"
echo "== requests"
REQUESTS="$REQ" WIDTH="${WIDTH:-300}" python3 "$SRC/tools/dry_client.py" "$RUN/uds"
echo "== client exit code: $?"

if [ "${POWER_CUT:-0}" = 1 ]; then
  echo "== the power goes"
  kill -9 "$SIM" "$ENGINE" 2>/dev/null; sleep 0.3
elif kill -0 "$ENGINE" 2>/dev/null; then
  echo "== engine still running at the end (good)"
  kill "$ENGINE" 2>/dev/null; sleep 0.5; kill -9 "$ENGINE" 2>/dev/null
else
  wait "$ENGINE"; echo "== ENGINE ENDED BY ITSELF, exit code $?"
fi
sleep 0.4
kill "$SIM" 2>/dev/null

echo "== pretend printer state"
python3 - "$RUN/state.json" <<'PY'
import json, os, sys
s = json.load(open(sys.argv[1]))
print("head:", s["pos"], "| bed under nozzle:", s["bed_under_nozzle"], "| deepest press mm:", s["deepest_press_mm"])
print("temps:", s["temps"], "| power:", s["power"], "| gauge on:", s["gauge_on"], "| touch line high:", s["gauge_line_high"],
      "| touches:", s["touch_count"], "| last gauge resets:", s["gauge_resets"])
for name, c in s["chips"].items():
    print(f"chip {name}: configured={c['configured']} shutdown={c['shutdown']} late={c['late_events']}"
          f" no model for: {', '.join(sorted(c['no_model'])) or '-'}")
for e in s["events"][-int(os.environ.get("EVENTN") or 12):]:
    print("  event:", e)
a = s.get("ace")
if a:
    print("cutter presses:", s["cutter_presses"], "| lowest Y while pressed:", s["cutter_low_y"], "| filament cut:", a["cuts"], "| presses with nothing to cut:", a["empty_cuts"],
          "| jam:", a["jam"], "| pushed out of the nozzle mm:", a["pushed_out_mm"])
    print("ACE: action", a["action"], "| tips", a["tips"], "| ends", a["ends"], "| at tracker:", a["at_tracker"], "| at head switch:", a["at_switch"])
    print("ACE marks:", a["marks"], "| dryer:", a["dryer"])
    print("ACE requests:", a["requests"], "| refused:", a["refused"])
    for r in a["last_requests"][-int(os.environ.get("ACEN") or 14):]:
        print("  ace:", r)
if s["touches"]:
    print("  last touches (x, y, z):", s["touches"][-8:])
PY
echo "== bed height on record: $(cat "$RUN/last_z" 2>/dev/null || echo none)"
if [ -f "$RUN/printer_mutable.cfg" ]; then
  echo "== saved values file ($(wc -c <"$RUN/printer_mutable.cfg") bytes)"; cut -c1-200 "$RUN/printer_mutable.cfg" | head -n "${MUTN:-30}"
fi
echo "== pretend printer log"; tail -n "${SIMN:-8}" "$RUN/sim.log" | cut -c1-240; cat "$RUN/sim.out" | tail -n 12
[ -s "$RUN/stderr.log" ] && { echo "== engine's error output"; tail -n 6 "$RUN/stderr.log" | cut -c1-240; }
echo "== engine log: errors and warnings"
grep -nE "ERROR|PANIC|panic|WARN|rror:|Unable|shutdown|Shutdown|Timeout|timeout" "$RUN/gklib.log" 2>/dev/null \
  | grep -v "cast/cast.go" | grep -v " DEBUG \|DEBUG project" | sed -e 's/\x1b\[[0-9;]*m//g' -e 's/^\([0-9]*:\)[0-9T:.-]* /\1/' | cut -c1-230 | head -n "${MAXERR:-25}"
echo "== engine log (last ${TAILN:-6} lines)"
tail -n "${TAILN:-6}" "$RUN/gklib.log" 2>/dev/null | sed -e 's/\x1b\[[0-9;]*m//g' -e 's/^[0-9T:.-]* //' | cut -c1-230
