"""Find Klipper chip dictionaries (zlib-compressed JSON) inside binary files.

A Klipper chip firmware carries its own list of commands as zlib-compressed
JSON.  This scans files for such blocks and saves each one found.
Read-only on the inputs.

usage: python -I find_dict.py <out dir> <file> [<file> ...]
"""
import json
import sys
import zlib
from pathlib import Path

out = Path(sys.argv[1])
out.mkdir(parents=True, exist_ok=True)

for name in sys.argv[2:]:
    data = Path(name).read_bytes()
    found = 0
    pos = 0
    while True:
        pos = data.find(b"\x78", pos)
        if pos < 0 or pos + 2 > len(data):
            break
        if data[pos + 1] in (0x01, 0x5E, 0x9C, 0xDA):
            try:
                d = zlib.decompressobj()
                raw = d.decompress(data[pos:pos + 200000], 2000000)
            except zlib.error:
                raw = b""
            if raw[:1] == b"{" and b'"commands"' in raw:
                try:
                    j = json.loads(raw.decode("utf-8", "replace"))
                except ValueError:
                    j = None
                if j is not None:
                    found += 1
                    used = len(data[pos:pos + 200000]) - len(d.unused_data)
                    dest = out / f"{Path(name).name}.{pos:#x}.dict.json"
                    dest.write_text(json.dumps(j, indent=1, sort_keys=True), encoding="utf-8")
                    print(f"{Path(name).name} @ {pos:#x}: {used} bytes packed, "
                          f"{len(j.get('commands', {}))} commands, "
                          f"{len(j.get('responses', {}))} responses, "
                          f"version {j.get('version')!r}, "
                          f"mcu {j.get('config', {}).get('MCU')!r} -> {dest.name}")
        pos += 1
    if not found:
        print(f"{Path(name).name}: no chip dictionary found ({len(data)} bytes)")
