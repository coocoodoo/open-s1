"""Compare the chip messages the engine source uses with a chip dictionary.

A Klipper chip firmware carries the list of commands it accepts.  The host
program refuses to start when it needs a command the chip does not have, or
when a command's fields differ.  This check finds such cases on the PC,
before anything runs on a printer.

usage: python -I tools/check_chip_commands.py <chip dictionary .json> [<source dir>]

The dictionary is the JSON that tools/find_chip_dictionary.py extracts from
a chip firmware file.
"""
import json
import re
import sys
from pathlib import Path

dict_path = Path(sys.argv[1])
src = Path(sys.argv[2]) if len(sys.argv) > 2 else Path(__file__).resolve().parent.parent / "project"

LIT = re.compile(r'"((?:[^"\\\n]|\\.)*)"')
JOIN = re.compile(r'"\s*\+\s*"')
MSG = re.compile(r'^[a-z][a-z0-9_]+( [A-Za-z0-9_]+=%[-0-9.*a-z]+)+$')
FIELD = re.compile(r' ([A-Za-z0-9_]+)=(%[-0-9.*a-z]+)')

chip = json.loads(dict_path.read_text(encoding="utf-8"))


def split(fmt):
    name = fmt.split(" ", 1)[0]
    return name, [f for f, _ in FIELD.findall(fmt)]


known = {}
for kind in ("commands", "responses"):
    for fmt in chip.get(kind, {}):
        name, fields = split(fmt)
        known[name] = (kind, fmt, fields)
# "output" messages are debug prints from the chip; a host never looks them up.

used = {}
for f in sorted(src.rglob("*.go")):
    if f.name.endswith("_test.go"):
        continue
    text = f.read_text(encoding="utf-8", errors="replace")
    # a message written as "part one"+ "part two" is one message
    text = JOIN.sub("", text)
    for m in LIT.finditer(text):
        s = m.group(1)
        line = text.count("\n", 0, m.start()) + 1
        if MSG.match(s):
            used.setdefault(s, []).append(f"{f.name}:{line}")
        elif s in known and not known[s][2]:
            used.setdefault(s, []).append(f"{f.name}:{line}")

ok, field_diff, unknown = [], [], []
seen_names = set()
for fmt, where in sorted(used.items()):
    name, fields = split(fmt)
    seen_names.add(name)
    if name not in known:
        unknown.append((fmt, where))
    elif fields != known[name][2]:
        field_diff.append((fmt, known[name][1], where))
    else:
        ok.append(fmt)

unused = sorted(fmt for name, (_, fmt, _) in known.items() if name not in seen_names)

print(f"chip: {chip.get('version')} ({chip.get('config', {}).get('MCU')}), "
      f"{len(chip.get('commands', {}))} commands, {len(chip.get('responses', {}))} responses")
print(f"engine source: {len(used)} chip messages; {len(ok)} match the chip, "
      f"{len(field_diff)} differ in their fields, {len(unknown)} are not in the chip")

print(f"\n--- fields differ ({len(field_diff)}): the engine would refuse to start if it uses these")
for fmt, chipfmt, where in field_diff:
    print(f"  engine: {fmt}\n  chip:   {chipfmt}\n          at {', '.join(where[:3])}")

print(f"\n--- not in the chip ({len(unknown)}): fine only if that part is not configured")
for fmt, where in unknown:
    print(f"  {fmt[:110]}   [{where[0]}]")

print(f"\n--- in the chip, never used by the engine ({len(unused)})")
for fmt in unused:
    print(f"  {fmt[:120]}")
