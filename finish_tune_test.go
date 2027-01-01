package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEveryTuneCanBeReadAndLastsAboutHalfAMinute(t *testing.T) {
	for _, tune := range finishTunes {
		notes, err := tune.notes()
		if err != nil {
			t.Fatalf("%s: %v", tune.Key, err)
		}
		total := 0.0
		for _, n := range notes {
			total += n.seconds
		}
		if total < 18 || total > 34 {
			t.Errorf("%s lasts %.1f s, want about half a minute", tune.Key, total)
		}
	}
}

func TestANoteIsItsPitchAsASpeed(t *testing.T) {
	hz, err := notePitch("A4")
	if err != nil || math.Abs(hz-440) > 0.01 {
		t.Fatalf("A4 = %v, %v", hz, err)
	}
	if hz, _ := notePitch("D#5"); math.Abs(hz-622.25) > 0.1 {
		t.Errorf("D#5 = %v", hz)
	}
	if _, err := notePitch("H4"); err == nil {
		t.Error("H4 was taken for a note")
	}
	moves := tuneMoves([]tuneNote{{hz: 440, seconds: 0.5}}, 130, tuneFullStep)
	if len(moves) != 1 || moves[0] != "G1 X42.00 F10560" { // 176 mm/s for half a second, to the left
		t.Errorf("moves = %q", moves)
	}
}

func TestATuneStaysInItsStripAndNeverGoesDown(t *testing.T) {
	st := map[string]any{"toolhead": map[string]any{"homed_axes": "xyz", "position": []any{47.0, 276.0, 26.0, 0.0},
		"axis_maximum": []any{265.0, 277.0, 253.0, 0.0}, "max_accel": 2000.0}}
	for _, tune := range finishTunes {
		script, err := tuneScript(tune, st, tuneFullStep, 20)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(script, "\n")
		if lines[0] != "SAVE_GCODE_STATE NAME=opens1_tune" || lines[len(lines)-1] != "RESTORE_GCODE_STATE NAME=opens1_tune" || lines[len(lines)-2] != "M204 S2000" {
			t.Errorf("%s: begins %q, ends %q", tune.Key, lines[:2], lines[len(lines)-2:])
		}
		for _, l := range lines {
			if strings.Contains(l, "E") && strings.HasPrefix(l, "G1") {
				t.Errorf("%s: %q moves the filament", tune.Key, l)
			}
			var x, f, z float64
			if n, _ := fmt.Sscanf(l, "G1 X%f F%f", &x, &f); n == 2 && (x < tuneXMin-0.01 || x > tuneXMax+0.01 || f > tuneMaxSpeed*60) {
				t.Errorf("%s: %q leaves the strip or is too fast", tune.Key, l)
			}
			if n, _ := fmt.Sscanf(l, "G1 Z%f", &z); n == 1 && z != 30 {
				t.Errorf("%s: %q, want a lift to 30, 10 mm above the print", tune.Key, l)
			}
		}
	}
	st["toolhead"].(map[string]any)["homed_axes"] = ""
	if _, err := tuneScript(finishTunes[0], st, tuneFullStep, 20); err == nil {
		t.Error("a tune was written for a printer that is not homed")
	}
}

// Beside the waste chute at the back stand the brush and the lever that clears the filament away.
// The head must go out of the chute and back into it straight, and play at the front.
func TestATuneKeepsAwayFromTheLeverAtTheBack(t *testing.T) {
	for _, from := range [][2]float64{{47, 276}, {81, 273}, {125, 125}, {250, 10}} {
		st := map[string]any{"toolhead": map[string]any{"homed_axes": "xyz", "position": []any{from[0], from[1], 26.0, 0.0},
			"axis_maximum": []any{265.0, 277.0, 253.0, 0.0}, "max_accel": 2000.0}}
		for _, tune := range finishTunes {
			script, err := tuneScript(tune, st, tuneFullStep, 20)
			if err != nil {
				t.Fatal(err)
			}
			x, y, notes := from[0], from[1], 0
			fast := false
			for i, l := range strings.Split(script, "\n") {
				if strings.HasPrefix(l, "M204") {
					fast = l == fmt.Sprintf("M204 S%d", tuneAccel)
				}
				if !strings.HasPrefix(l, "G1 ") {
					continue
				}
				nx, ny := x, y
				for _, w := range strings.Fields(l)[1:] {
					switch w[0] {
					case 'X':
						fmt.Sscanf(w[1:], "%f", &nx)
					case 'Y':
						fmt.Sscanf(w[1:], "%f", &ny)
					case 'Z':
						if i > 3 {
							t.Errorf("%s: line %d, %q: the lift comes too late", tune.Key, i, l)
						}
					}
				}
				if nx != x && (y > tuneOutOfWay || ny > tuneOutOfWay) {
					t.Errorf("%s from %v: %q goes sideways at the back, from X%.0f Y%.0f", tune.Key, from, l, x, y)
				}
				if fast {
					notes++
					if ny != tuneFront {
						t.Errorf("%s: a note is played at Y%.0f", tune.Key, ny)
					}
				}
				x, y = nx, ny
			}
			if notes < 20 || x != from[0] || y != from[1] {
				t.Errorf("%s from %v: %d notes, and the head ends at X%.1f Y%.1f", tune.Key, from, notes, x, y)
			}
		}
	}
}

func TestATuneNeverGoesDownAndIsSkippedWithoutRoomAboveThePrint(t *testing.T) {
	at := func(z float64) map[string]any {
		return map[string]any{"toolhead": map[string]any{"homed_axes": "xyz", "position": []any{130.0, 276.0, z, 0.0},
			"axis_maximum": []any{265.0, 277.0, 253.0, 0.0}, "max_accel": 2000.0}}
	}
	// The head already stands higher than needed: no Z move at all.
	script, err := tuneScript(finishTunes[0], at(80), tuneFullStep, 20)
	if err != nil || strings.Contains(script, " Z") {
		t.Errorf("head at 80 over a print of 20: err %v, Z move %v", err, strings.Contains(script, " Z"))
	}
	// A print of 240 mm: the printer ends at 253, the head may go to 248, 8 mm above. Enough.
	script, err = tuneScript(finishTunes[0], at(241), tuneFullStep, 240)
	if err != nil || !strings.Contains(script, "G1 Z248.00 F900") {
		t.Errorf("print of 240: err %v", err)
	}
	// A print of 246 mm: only 2 mm of room. No tune.
	if _, err := tuneScript(finishTunes[0], at(247), tuneFullStep, 246); err != errTuneNoRoom {
		t.Errorf("print of 246: err %v, want no room", err)
	}
	// The head stands below the top of the print (it should never, but then it must go up first).
	script, _ = tuneScript(finishTunes[0], at(10), tuneFullStep, 50)
	lines := strings.Split(script, "\n")
	zAt, xAt := -1, -1
	for i, l := range lines {
		if strings.HasPrefix(l, "G1 Z60.00") && zAt < 0 {
			zAt = i
		}
		if (strings.HasPrefix(l, "G1 X") || strings.HasPrefix(l, "G1 Y")) && xAt < 0 {
			xAt = i
		}
	}
	if zAt < 0 || xAt < zAt {
		t.Errorf("the head moves sideways (line %d) before it is above the print (line %d)", xAt, zAt)
	}
}

func TestEveryNoteFitsTheStripAndTheSpeedLimit(t *testing.T) {
	for _, tune := range finishTunes { // the highest note still fits the strip and the speed limit
		notes, _ := tune.notes()
		for _, n := range notes {
			if v := n.hz * tuneFullStep; n.hz > 0 && (v > tuneMaxSpeed || v*n.seconds > tuneXMax-tuneXMin) {
				t.Errorf("%s: a note of %.0f Hz for %.2f s needs %.0f mm/s over %.0f mm", tune.Key, n.hz, n.seconds, v, v*n.seconds)
			}
		}
	}
}

// A tune that is cut short leaves the acceleration of the tune behind unless its last lines run.
func TestATuneThatIsCutShortIsCleanedUp(t *testing.T) {
	st := map[string]any{"toolhead": map[string]any{"homed_axes": "xyz", "position": []any{125.0, 125.0, 30.0, 0.0},
		"axis_maximum": []any{265.0, 277.0, 253.0, 0.0}, "max_accel": 2000.0}}
	script, err := tuneScript(finishTunes[0], st, tuneFullStep, 20)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := tuneCleanUp(script), "M204 S2000\nRESTORE_GCODE_STATE NAME=opens1_tune"; got != want {
		t.Fatalf("clean-up = %q, want %q", got, want)
	}
}

// Homing Z inside a print claims a height above the printer's top: not the height of the print.
func TestTheHeightOfAPrintIgnoresHoming(t *testing.T) {
	at := func(z float64) map[string]any {
		return map[string]any{"position": []any{125.0, 125.0, z, 0.0}, "axis_maximum": []any{265.0, 277.0, 253.0, 0.0}}
	}
	top := 0.0
	for _, z := range []float64{10, 379.5, 3, 0.2, 20.2, 25.9} {
		top = tuneTop(top, at(z))
	}
	if top != 25.9 {
		t.Fatalf("top = %v, want 25.9", top)
	}
	if got := tuneTop(7, map[string]any{}); got != 7 {
		t.Fatalf("no position: top = %v, want 7", got)
	}
}

// The touchscreen steps through the tunes by their short titles.
func TestTheTouchscreenStepsThroughTheTunes(t *testing.T) {
	key, seen := "ode", []string{}
	for range finishTunes {
		seen = append(seen, tuneShortTitle(key))
		key = nextTuneKey(key)
	}
	if got, want := strings.Join(seen, ", "), "Ode to Joy, Für Elise, Jingle Bells"; got != want {
		t.Errorf("titles = %q, want %q", got, want)
	}
	if key != "ode" {
		t.Errorf("after the last tune comes %q, want the first", key)
	}
	if nextTuneKey("no such tune") != "ode" || tuneShortTitle("no such tune") != "Ode to Joy" {
		t.Error("an unknown name must give the first tune")
	}
}

// Seen on the printer on 2026-12-31: no tune after a real print. The motors were off before the filament
// was pulled back, and between "printing" and "complete" the engine says "standby" for some seconds.
func TestTheTunePlaysWhileThePrintWaitsAtItsEnd(t *testing.T) {
	old := motorsWait
	motorsWait = 10 * time.Millisecond
	defer func() { motorsWait = old }()
	for _, tighten := range []bool{true, false} {
		srv, eng, _ := fourSlots(t)
		srv.settings.Update(func(c *OpenS1Settings) { c.FinishTune, c.TightenSpool = true, tighten })
		name := "part.gcode"
		_ = os.WriteFile(filepath.Join(srv.gcodeDir, name), []byte("G1 X1 Y1\nM104 S0\nM84\n"), 0644)
		srv.waitAtEnd(name)
		b, _ := os.ReadFile(filepath.Join(srv.gcodeDir, name))
		at := strings.Index(string(b), endWaitMark)
		if at < 0 {
			t.Fatal("the print does not wait")
		}
		setHub(srv, eng, "0-0", 1)
		step := func(state, file string, z, flow float64, pos int) {
			eng.mu.Lock()
			eng.setLocked("extruder", "temperature", 200.0)
			eng.setLocked("print_stats", "state", state)
			eng.setLocked("print_stats", "filename", file)
			eng.setLocked("gcode_move", "extrude_factor", flow)
			eng.setLocked("virtual_sdcard", "file_position", pos)
			eng.setLocked("toolhead", "homed_axes", "xyz")
			eng.setLocked("toolhead", "position", []any{47.0, 276.0, z, 0.0})
			eng.setLocked("toolhead", "axis_maximum", []any{265.0, 277.0, 253.0, 0.0})
			eng.mu.Unlock()
			srv.klipper.pollOnce()
			srv.tickJobClock()
			srv.tickSlack()
			srv.tickTune(time.Now())
			time.Sleep(10 * time.Millisecond)
		}
		tunes := func() int { return strings.Count(eng.sent(), "SAVE_GCODE_STATE NAME=opens1_tune\n") }
		step("standby", "", 0, 1, 0)
		step("printing", name, 0.2, 1, 5)
		step("printing", name, 22.1, 1, 10)
		if tunes() != 0 {
			t.Fatal("played during the print")
		}
		step("printing", name, 22.1, endWaitFlow, at+60)
		waitFor(t, "the tune", func() bool { return tunes() == 1 })
		waitFor(t, "the end of it", func() bool { return strings.HasSuffix(eng.sent(), "M104 S0") && !srv.tuneRuns() })
		if tighten {
			sentInOrder(t, eng.sent(), "CUT_FILAMENT", "NAME=opens1_tune\n", strokeGcode(0, parkStrokes))
		} else {
			sentInOrder(t, eng.sent(), "G1 E-4 ", "NAME=opens1_tune\n", "G1 E4 ")
		}
		// The engine heats for a moment, and goes on waiting: no second tune.
		step("heating", name, 22.1, endWaitFlow, at+70)
		step("printing", name, 22.1, endWaitFlow, at+80)
		for i := 0; i < 3; i++ {
			step("standby", "", 4, 1, 0)
			if j := srv.jobStatus(); !j.Active || j.File != name || j.Stage != "Print is done" || j.Progress != 1 || j.CanStop {
				t.Errorf("before the engine says how it ended: %+v", j)
			}
		}
		step("complete", name, 4, 1, 0)
		if j := srv.jobStatus(); j.Active || j.Stage != "Finished" {
			t.Errorf("after the end: %+v", j)
		}
		// The file no longer switches the motors off: homing again would surprise a hand at the part.
		waitFor(t, "the motors", func() bool { return strings.HasSuffix(strings.TrimRight(eng.sent(), "\n-"), "M84") })
		srv.tickTune(time.Now().Add(time.Minute))
		time.Sleep(50 * time.Millisecond)
		if n := tunes(); n != 1 {
			t.Errorf("played %d times (unloading: %v)", n, tighten)
		}
	}
}

// A print whose file does not wait gets its tune afterwards, if the engine still knows where it is.
func TestTheTuneAfterStandby(t *testing.T) {
	srv, eng, _ := fourSlots(t)
	srv.settings.Update(func(c *OpenS1Settings) { c.FinishTune = true })
	now := time.Now()
	step := func(state string, z float64) {
		eng.mu.Lock()
		eng.setLocked("print_stats", "state", state)
		eng.setLocked("print_stats", "filename", "part.gcode")
		eng.setLocked("toolhead", "homed_axes", "xyz")
		eng.setLocked("toolhead", "position", []any{47.0, 276.0, z, 0.0})
		eng.setLocked("toolhead", "axis_maximum", []any{265.0, 277.0, 253.0, 0.0})
		eng.mu.Unlock()
		srv.klipper.pollOnce()
		now = now.Add(time.Second)
		srv.tickTune(now)
	}
	for _, s := range []string{"standby", "printing", "printing", "standby", "standby", "complete", "complete", "complete", "complete", "complete"} {
		step(s, 20)
	}
	waitFor(t, "the tune", func() bool { return strings.Contains(eng.sent(), "SAVE_GCODE_STATE NAME=opens1_tune\n") })
}
