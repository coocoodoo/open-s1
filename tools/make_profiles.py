"""Writes the OrcaSlicer presets for a Kobra S1 with a 0.6 mm nozzle to profiles/0.6_nozzle.

OrcaSlicer has official Kobra S1 presets for the 0.4 mm nozzle only. These start from their
values and from the 0.6 mm ones of the Kobra S1 Max, with speeds a 0.6 mm nozzle can really melt.
Pressure advance is left off on purpose: Open S1 measures it for each filament, and a value in the
sliced file would take precedence.

The filament presets are complete ones with an id of their own (ID below, the same as in
filament_kinds.go). OrcaSlicer only takes such a preset when it synchronises its filaments with the
printer; for one that builds on a "Generic" preset it takes the generic one. The generic values come
from the OrcaSlicer version ORCA, over the internet.
"""
import json
import math
import pathlib
import urllib.parse
import urllib.request

OUT = pathlib.Path(__file__).resolve().parent.parent / "profiles" / "0.6_nozzle"
PRINTER = "Kobra S1 0.6 nozzle (OpenS1)"
PARENT = "MyKlipper 0.6 nozzle"  # comes with every OrcaSlicer
VERSION = "2.4.0.9"
WIDTH = 0.62
ORCA = "v2.5.5"
LIBRARY = "https://raw.githubusercontent.com/OrcaSlicer/OrcaSlicer/" + ORCA + "/resources/profiles/OrcaFilamentLibrary/filament/"
ID = {"PLA": "POS1PLA", "PLA High Speed": "POS1PLH", "PLA Silk": "POS1PLS", "PETG": "POS1PET", "ABS": "POS1ABS", "ASA": "POS1ASA", "TPU": "POS1TPU"}


# The same bed temperature for every plate type. Otherwise a wrong choice in OrcaSlicer prints on a cold bed.
PLATES = ["hot_plate_temp", "textured_plate_temp", "cool_plate_temp", "eng_plate_temp", "textured_cool_plate_temp", "supertack_plate_temp"]


def generic(name, seen={}):
    """All the values of a preset of OrcaSlicer's library, with those of the presets it builds on."""
    if name not in seen:
        folder = "" if name.startswith("Generic ") else "base/"
        with urllib.request.urlopen(LIBRARY + urllib.parse.quote(folder + name + ".json"), timeout=30) as r:
            own = json.load(r)
        seen[name] = {**(generic(own["inherits"]) if own.get("inherits") else {}), **own}
    return dict(seen[name])


def filament(name, parent, **values):
    base = generic(parent)
    for key in ("name", "inherits", "from", "type", "setting_id", "filament_id", "instantiation", "renamed_from", "version", "description"):
        base.pop(key, None)
    full = f"{name} @OpenS1 0.6"
    # One nozzle: the generic presets have a value for each kind of extruder there is.
    base = {k: v[:1] if isinstance(v, list) and len(v) == 6 else v for k, v in base.items()}
    base.update({k: [str(v)] for k, v in values.items()})
    base.update(type="filament", instantiation="true", version=VERSION, name=full, inherits="", filament_id=ID[name],
                filament_settings_id=[full], compatible_printers=[PRINTER, PARENT])
    base["from"] = "User"
    (OUT / f"{full}.json").write_text(json.dumps(dict(sorted(base.items())), indent=4) + "\n", encoding="utf-8")


def preset(kind, name, inherits, **values):
    head = {
        "type": kind, "from": "User", "instantiation": "true", "version": VERSION, "name": name,
        "inherits": inherits, "print_settings_id": name,
        "compatible_printers": [PRINTER, PARENT],
    }
    body = {k: str(v) for k, v in values.items()}
    (OUT / f"{name}.json").write_text(json.dumps({**head, **body}, indent=4) + "\n", encoding="utf-8")


def area(height):
    """Cross-section of a printed line in mm2: volume per second = area * speed."""
    return (WIDTH - height) * height + math.pi * height * height / 4


# name, layer height, outer wall and top surface speed, layers on top
QUALITIES = [("Fine", 0.20, 100, 5), ("Quality", 0.24, 80, 4), ("Standard", 0.30, 60, 4), ("Fast", 0.42, 50, 3),
             ("Fine with brim", 0.20, 100, 5), ("Standard with brim", 0.30, 60, 4)]  # for ABS and ASA

# name, parent, nozzle, bed, flow ratio, mm3/s, min fan, max fan, slow layer s, fan layer s, layers without fan, side fan
FILAMENTS = [
    ("PLA", "Generic PLA @System", 220, 60, 0.98, 15, 100, 100, 8, 100, 1, 60),
    ("PLA High Speed", "Generic PLA High Speed @System", 220, 60, 0.98, 18, 100, 100, 6, 100, 1, 60),
    ("PLA Silk", "Generic PLA Silk @System", 230, 60, 0.98, 12, 100, 100, 8, 100, 1, 60),
    ("PETG", "Generic PETG @System", 240, 70, 0.97, 12, 30, 90, 12, 30, 3, 0),
    # Anycubic asks for a bed of 100 to 110 C. A strong fan makes these shrink and come off the plate.
    ("ABS", "Generic ABS @System", 255, 105, 0.96, 16, 0, 20, 10, 30, 15, 0),
    ("ASA", "Generic ASA @System", 260, 105, 0.97, 14, 0, 20, 10, 35, 15, 0),
    ("TPU", "Generic TPU @System", 215, 55, 1.0, 4, 100, 100, 8, 100, 1, 60),
]


def main():
    OUT.mkdir(parents=True, exist_ok=True)
    for label, height, visible, top in QUALITIES:
        brim = {"brim_type": "outer_only", "brim_width": 8, "brim_object_gap": 0, "elefant_foot_compensation": 0, "initial_layer_speed": 20, "initial_layer_infill_speed": 25} if "brim" in label else {"brim_type": "auto_brim", "elefant_foot_compensation": 0.1, "initial_layer_speed": 40, "initial_layer_infill_speed": 60}
        preset(
            "process", f"{height:.2f}mm {label} @OpenS1 0.6", "0.20mm Standard @MyKlipper",
            layer_height=height, initial_layer_print_height=0.3,
            line_width=WIDTH, outer_wall_line_width=WIDTH, inner_wall_line_width=WIDTH, top_surface_line_width=WIDTH,
            sparse_infill_line_width=WIDTH, internal_solid_infill_line_width=WIDTH, initial_layer_line_width=WIDTH,
            support_line_width=WIDTH,
            outer_wall_speed=visible, top_surface_speed=visible, inner_wall_speed=150, sparse_infill_speed=150,
            internal_solid_infill_speed=150, gap_infill_speed=50, support_speed=100, bridge_speed=30,
            travel_speed=300,
            enable_overhang_speed=1, overhang_1_4_speed=0, overhang_2_4_speed=40, overhang_3_4_speed=15, overhang_4_4_speed=10,
            default_acceleration=5000, outer_wall_acceleration=2000, inner_wall_acceleration=5000,
            top_surface_acceleration=2000, initial_layer_acceleration=500, travel_acceleration=10000,
            wall_loops=2, wall_sequence="inner wall/outer wall", precise_outer_wall=1, only_one_wall_top=1, detect_thin_wall=1,
            top_shell_layers=top, top_shell_thickness=0.8, bottom_shell_layers=3,
            # Bridges as thick as the nozzle put 70% too much plastic under the top of a 0.2 mm print.
            thick_internal_bridges=0,
            top_surface_pattern="monotonicline", internal_solid_infill_pattern="monotonic",
            sparse_infill_pattern="crosshatch", sparse_infill_density="15%",
            seam_position="aligned", **brim, skirt_loops=0,
            exclude_object=1, gcode_label_objects=1, resolution=0.012,
        )
    for name, parent, nozzle, bed, ratio, volume, fan_min, fan_max, slow, fan_time, no_fan, side in FILAMENTS:
        filament(
            name, parent,
            nozzle_temperature_initial_layer=nozzle + (5 if name in ("ABS", "ASA") else 0), nozzle_temperature=nozzle,
            **{plate + end: bed for plate in PLATES for end in ("", "_initial_layer")},
            filament_flow_ratio=ratio, filament_max_volumetric_speed=volume, enable_pressure_advance=0,
            fan_min_speed=fan_min, fan_max_speed=fan_max, slow_down_layer_time=slow, fan_cooling_layer_time=fan_time,
            close_fan_the_first_x_layers=no_fan, full_fan_speed_layer=60 if name in ("ABS", "ASA") else 0, additional_cooling_fan_speed=side,
        )
    for label, height, visible, _ in QUALITIES:
        # The visible walls must not be slowed down by the flow limit, or their look would change with the filament.
        assert area(height) * visible < 12, (label, area(height) * visible)
    print(len(list(OUT.glob("*.json"))), "presets in", OUT)


if __name__ == "__main__":
    main()
