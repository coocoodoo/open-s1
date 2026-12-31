package main

import "testing"

func TestTheExactMaterialWinsOverColorAndLoadedSlot(t *testing.T) {
	slot := func(i int, kind string, color [3]int, loaded bool) AceSlot {
		return AceSlot{Index: i, Status: "ready", Type: kind, Color: color, Loaded: loaded}
	}
	green, red, dark, white := [3]int{0, 187, 49}, [3]int{244, 0, 49}, [3]int{33, 39, 33}, [3]int{255, 255, 255}
	for _, c := range []struct {
		name  string
		kind  string
		color [3]int
		slots []AceSlot
		want  int
	}{
		{"color closer to ABS-GF", "ABS", [3]int{38, 166, 154}, []AceSlot{slot(0, "PLA", green, false), slot(1, "ABS", red, false), slot(2, "ABS-GF", dark, false)}, 1},
		{"ABS-GF is loaded", "ABS", dark, []AceSlot{slot(1, "ABS", white, false), slot(2, "ABS-GF", dark, true)}, 1},
		{"ABS-GF is asked for", "ABS-GF", red, []AceSlot{slot(1, "ABS", red, true), slot(2, "ABS-GF", dark, false)}, 2},
		{"only a similar one", "ABS", red, []AceSlot{slot(0, "PLA", red, false), slot(2, "ABS-GF", dark, false)}, 2},
		{"a similar one before an unknown one", "ABS", red, []AceSlot{slot(0, "", red, false), slot(2, "ABS-GF", dark, false)}, 2},
		{"exact before an unknown loaded one", "ABS", dark, []AceSlot{slot(0, "?", dark, true), slot(1, "abs", white, false)}, 1},
		{"PLA+ is as good as PLA", "PLA", red, []AceSlot{slot(0, "PLA", dark, false), slot(1, "PLA+", red, false)}, 1},
		{"PLA-CF is not", "PLA", dark, []AceSlot{slot(0, "PLA", white, false), slot(1, "PLA-CF", dark, true)}, 0},
		{"two of the same: the loaded one", "PLA", [3]int{200, 40, 60}, []AceSlot{slot(0, "PLA", red, false), slot(3, "PLA", dark, true)}, 3},
		{"the very colour of a slot before the loaded one", "PLA", red, []AceSlot{slot(0, "PLA", red, false), slot(3, "PLA", dark, true)}, 0},
		{"two of the same: the color", "PLA", red, []AceSlot{slot(0, "PLA", dark, false), slot(3, "PLA", red, false)}, 3},
	} {
		m, err := MapToolsToSlots(&GcodeAnalysis{FilamentTypes: []string{c.kind}, FilamentColors: [][3]int{c.color}}, c.slots, nil)
		if err != nil || m[0] != c.want {
			t.Errorf("%s: slot %d, want %d (%v)", c.name, m[0]+1, c.want+1, err)
		}
	}
}
