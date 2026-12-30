package project

import (
	"os"
	"path/filepath"
	"testing"
)

func TestS1NumberReadsNamedValuesInAnyCase(t *testing.T) {
	line := "G9111 bedTemp=60 extruderTemp=205 wipeTemp=140 ; extruderTemp=999"
	for name, want := range map[string]float64{"bedTemp": 60, "EXTRUDERTEMP": 205, "wipetemp": 140, "missing": -1} {
		if got := s1_number(line, name, -1); got != want {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	// "Temp=60" must not be found inside "bedTemp=60"
	if got := s1_number("G9111 bedTemp=60", "Temp", -1); got != -1 {
		t.Errorf("a name was found inside another name: %v", got)
	}
}

func TestS1LetterReadsMarlinStyleValues(t *testing.T) {
	cases := []struct {
		line, letter string
		want         float64
		ok           bool
	}{
		{"M900 K0.025", "K", 0.025, true},
		{"m900 k.03 ; K9", "K", 0.03, true},
		{"M900 K=0.04", "K", 0.04, true},
		{"M900", "K", 0, false},
		{"M1011 S0", "S", 0, true},
		{"M1011 S1", "S", 1, true},
		{"M1011", "S", 0, false},
	}
	for _, c := range cases {
		got, ok := s1_letter(c.line, c.letter)
		if got != c.want || ok != c.ok {
			t.Errorf("%q: got %v %v, want %v %v", c.line, got, ok, c.want, c.ok)
		}
	}
}

func TestPrintFileLinesAreFilteredLikeTheStockProgramDoes(t *testing.T) {
	sd := &VirtualSD{white_list: map[string]bool{"SET_VELOCITY_LIMIT": true, "EXCLUDE_OBJECT": true}}
	for line, want := range map[string]bool{
		"G1 X10 Y10 E1":                 true,
		"M104 S200":                     true,
		"T0":                            true,
		"G9111 bedTemp=60":              true,
		"":                              true,
		"; BED_MESH_CALIBRATE":          true, // a comment is passed on and does nothing
		"SET_VELOCITY_LIMIT ACCEL=3000": true,
		"set_velocity_limit accel=3000": true,
		"BED_MESH_CALIBRATE":            false,
		"SAVE_CONFIG":                   false,
		"SDCARD_PRINT_FILE FILENAME=x":  false,
		"EXCLUDE_OBJECT_DEFINE NAME=a":  false, // only whole words count
	} {
		if got := sd.line_allowed(line); got != want {
			t.Errorf("%q: passed on = %v, want %v", line, got, want)
		}
	}
	// without the option nothing is filtered
	if open := (&VirtualSD{}); !open.line_allowed("BED_MESH_CALIBRATE") {
		t.Error("a line was dropped although the config has no white_lists")
	}
}

func TestTheLightIsSwitchedThroughItsPinFiles(t *testing.T) {
	root := t.TempDir()
	pin := filepath.Join(root, "gpio117")
	if err := os.MkdirAll(pin, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(pin, "direction"), []byte("in\n"), 0644)
	_ = os.WriteFile(filepath.Join(pin, "value"), []byte("0\n"), 0644)
	led := &S1Led{gpio: 117, root: root}
	read := func(name string) string {
		raw, _ := os.ReadFile(filepath.Join(pin, name))
		return string(raw)
	}
	if err := led.set(1); err != nil {
		t.Fatal(err)
	}
	if read("direction") != "out" || read("value") != "1" || led.on != 1 {
		t.Fatalf("after on: direction %q value %q on %d", read("direction"), read("value"), led.on)
	}
	// an output is not made an output again: that would blink the light
	_ = os.WriteFile(filepath.Join(pin, "direction"), []byte("out\n"), 0644)
	if err := led.set(0); err != nil {
		t.Fatal(err)
	}
	if read("direction") != "out\n" || read("value") != "0" || led.on != 0 {
		t.Fatalf("after off: direction %q value %q on %d", read("direction"), read("value"), led.on)
	}
	// a pin that cannot be claimed is reported, not ignored
	missing := &S1Led{gpio: 5, root: filepath.Join(root, "nowhere")}
	if err := missing.set(1); err == nil {
		t.Fatal("no error for a pin that is not there")
	}
}
