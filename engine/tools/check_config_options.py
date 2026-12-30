"""List the settings in a printer config that the engine source never reads.

The engine refuses to start when a config holds a section it has no module
for, or an option that no module asks for.  This finds them all at once.
It is a text search, so it can miss a case; the dry run is the real test.

usage: python -I tools/check_config_options.py <printer.cfg> [<source dir>]
"""
import re
import sys
from pathlib import Path

cfg = Path(sys.argv[1])
src = Path(sys.argv[2]) if len(sys.argv) > 2 else Path(__file__).resolve().parent.parent / "project"

code = "\n".join(f.read_text(encoding="utf-8", errors="replace")
                 for f in sorted(src.rglob("*.go")) if not f.name.endswith("_test.go"))
literals = set(re.findall(r'"([A-Za-z0-9_ ]+)"', code))

sections = {}
name = None
for raw in cfg.read_text(encoding="utf-8", errors="replace").splitlines():
    line = raw.split("#", 1)[0].rstrip()
    if raw.lstrip().startswith("#*#"):
        break  # saved values written by the engine itself
    m = re.match(r"\[(.+?)\]", line.strip())
    if m:
        name = m.group(1).strip()
        sections.setdefault(name, [])
        continue
    if name is None or not line.strip() or raw[:1] in (" ", "\t"):
        continue  # blank, or a continuation line of a multi-line value
    m = re.match(r"([A-Za-z0-9_]+)\s*[:=]", line)
    if m:
        sections[name].append(m.group(1))

no_module, bad_opts = [], []
for sec, opts in sections.items():
    base = sec.split(" ", 1)[0]
    if base == "gcode_macro":
        continue
    if base not in literals and sec not in literals:
        no_module.append(sec)
        continue
    missing = [o for o in opts if o not in literals]
    if missing:
        bad_opts.append((sec, missing))

print(f"{cfg.name}: {len(sections)} sections")
print(f"\n--- sections with no module in the engine ({len(no_module)})")
for sec in no_module:
    print(f"  [{sec}]  ({len(sections[sec])} options)")
print(f"\n--- options the engine never reads ({sum(len(m) for _, m in bad_opts)})")
for sec, missing in bad_opts:
    print(f"  [{sec}]  {', '.join(missing)}")
