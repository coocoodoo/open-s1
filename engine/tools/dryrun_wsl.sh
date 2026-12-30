#!/bin/bash
# Dry run: start the engine on this PC with no printer attached.
#
#   tools/dryrun_wsl.sh <printer config> <chip dictionary .json> [seconds] [client script]
#
# What would go to the chips is written to files; the chips' command list
# comes from the dictionary.  The engine listens on a socket like on the
# printer, so a client can talk to it.  When a client script is given it
# is run (with the socket path as its first argument) once the engine is
# up.  After that, or after the given number of seconds, the engine is
# stopped and the end of its log is shown.
#
# Environment: MUTABLE=<file> saved values to start with, RUN=<folder> to
# run in, MAXERR / TAILN how much of the log to show.
set -uo pipefail

CFG="$(readlink -f "$1")"
DICT="$(readlink -f "$2")"
SECS="${3:-15}"
CLIENT="${4:-}"
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
RUN="${RUN:-/tmp/open-s1-engine-run}"
export PATH="$PATH:/usr/local/go/bin:$HOME/go/bin"

WORK="${WORK:-/tmp/open-s1-engine-build}" bash "$SRC/tools/build_wsl.sh" x64 || exit 1

rm -rf "$RUN" && mkdir -p "$RUN/gcodes"
cp "$SRC/dist/x64/gklib" "$SRC/dist/x64/libc_helper.so" "$RUN/"
cp "$CFG" "$RUN/printer.cfg"
cp "$(dirname "$CFG")"/*.cfg "$RUN/" 2>/dev/null || true
cp "$CFG" "$RUN/printer.cfg"
# MUTABLE=<file>: start with that file as the printer's saved values
# (printer_mutable.cfg), the way the printer's own start scripts do.
rm -f "$RUN/printer_mutable.cfg"
if [ -n "${MUTABLE:-}" ]; then
  cp "$(readlink -f "$MUTABLE")" "$RUN/printer_mutable.cfg"
  export USE_MUTABLE_CONFIG=1
fi
cd "$RUN" || exit 1

LD_LIBRARY_PATH="$RUN" ./gklib -a "$RUN/uds" -l "$RUN/gklib.log" \
  -o "$RUN/chip-out" -d "$DICT" printer.cfg >"$RUN/stdout.log" 2>&1 &
PID=$!

if [ -n "$CLIENT" ]; then
  for _ in $(seq 1 40); do [ -S "$RUN/uds" ] && break; sleep 0.25; done
  sleep 2
  python3 "$CLIENT" "$RUN/uds" || echo "client exit: $?"
else
  sleep "$SECS"
fi

if kill -0 "$PID" 2>/dev/null; then
  echo "== engine still running after the test (good), stopping it"
  kill "$PID" 2>/dev/null
  sleep 0.5
  kill -9 "$PID" 2>/dev/null
else
  wait "$PID"
  echo "== engine ended by itself, exit code $?"
fi

echo "== stdout/stderr (last 25 lines)"
tail -n 25 "$RUN/stdout.log" | cut -c1-220
echo "== log: $(wc -l < "$RUN/gklib.log" 2>/dev/null || echo 0) lines; errors and warnings:"
grep -nE "ERROR|PANIC|panic|WARN|rror:|Unable|not (found|supported|valid)|Unknown|mismatch" "$RUN/gklib.log" 2>/dev/null \
  | cut -c1-230 | head -n "${MAXERR:-40}"
echo "== log (last ${TAILN:-12} lines)"
tail -n "${TAILN:-12}" "$RUN/gklib.log" 2>/dev/null | cut -c1-230
echo "== chip output files: $(ls -la "$RUN" | grep chip-out | awk '{print $9"="$5}' | tr '\n' ' ')"
