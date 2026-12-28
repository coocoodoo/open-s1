package main

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

// tilted is a bed like the user's: higher at the front left, 0 where the printer homes.
func tilted(x, y float64) float64 { return (125-x)*0.002 + (125-y)*0.001 }

// touches counts how often the plate was touched to check the map; pressing the nozzle clean is
// another touch.
func touches(sent string) int { return strings.Count(sent, "F18000\nPROBE SAMPLES=1") }

func bedServer(t *testing.T, slots ...[2]string) (*OpenS1Server, *fakeEngine) {
	t.Helper()
	srv, eng, _ := newCalServer(t, slots...)
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow = false })
	eng.mu.Lock()
	eng.bed = tilted
	eng.mu.Unlock()
	writeGcode(t, eng, "a.gcode", plaFile)
	return srv, eng
}

func plan(srv *OpenS1Server) string {
	b, _ := json.Marshal(srv.prep.snapshot()["plan"])
	return string(b)
}

func mapNote(srv *OpenS1Server) (n bedMapNote, ok bool) {
	srv.cal.read(func(d *calData) {
		if d.Map != nil {
			n, ok = *d.Map, true
		}
	})
	return n, ok
}

func TestCheckNodes(t *testing.T) {
	var pts [][]float64
	for j := 0; j < 7; j++ {
		row := make([]float64, 7)
		for i := range row {
			row[i] = float64(j*10 + i)
		}
		pts = append(pts, row)
	}
	whole := meshArea{5, 5, 245, 245}
	fp := func(x0, y0, x1, y1 float64) PrintFootprint {
		return PrintFootprint{HasBounds: true, MinX: x0, MinY: y0, MaxX: x1, MaxY: y1}
	}
	for name, c := range map[string]struct {
		fp     PrintFootprint
		area   meshArea
		want   int
		firstX float64
		firstY float64
	}{
		"a small part in the middle": {fp(115, 115, 135, 135), whole, 9 + 3, 125, 125}, // 85..165 both ways, and the purge line
		"a part inside one square":   {fp(140, 140, 150, 150), whole, 4 + 3, 125, 125},
		"with room for its brim":     {fp(130, 130, 160, 160), whole, 16 + 3, 125, 125}, // 10 mm around it reach past X165 and Y165
		"a large part":               {fp(60, 60, 190, 190), whole, 25 + 3, 125, 125},   // 45..205
		"a part at the back":         {fp(100, 200, 150, 240), whole, 9, 125, 165},      // its last row is the one under the purge line
		"the whole plate":            {fp(6, 6, 244, 244), whole, 49, 125, 125},
		"a part beyond the map":      {fp(1, 100, 30, 130), whole, 0, 0, 0},
		"a map of the front only":    {fp(115, 115, 135, 135), meshArea{5, 5, 245, 165}, 9, 125, 125}, // the purge line is not on it
		"no part known":              {PrintFootprint{}, whole, 0, 0, 0},
	} {
		use := pts
		if c.area.MaxY < 200 {
			use = pts[:5]
		}
		got := checkNodes(use, c.area, c.fp)
		if len(got) != c.want {
			t.Errorf("%s: %d points, want %d: %v", name, len(got), c.want, got)
			continue
		}
		seen := map[[2]float64]bool{}
		for k, n := range got {
			i, j := (n.X-5)/40, (n.Y-5)/40
			if i != math.Round(i) || j != math.Round(j) || n.Z != use[int(j)][int(i)] {
				t.Errorf("%s: %v is not a point of the map with its height", name, n)
			}
			if seen[[2]float64{n.X, n.Y}] {
				t.Errorf("%s: %v twice", name, n)
			}
			seen[[2]float64{n.X, n.Y}] = true
			if k == 0 && (n.X != c.firstX || n.Y != c.firstY) {
				t.Errorf("%s: starts at %v, want the point next to homing", name, n)
			}
		}
		// Every corner of the part has measured points around it.
		for _, p := range [][2]float64{{c.fp.MinX, c.fp.MinY}, {c.fp.MaxX, c.fp.MaxY}} {
			x0, y0 := 5+40*math.Floor((p[0]-5)/40), 5+40*math.Floor((p[1]-5)/40)
			if c.want > 0 && !seen[[2]float64{x0, y0}] && !seen[[2]float64{x0 + 40, y0 + 40}] {
				t.Errorf("%s: nothing is touched around X%.0f Y%.0f", name, p[0], p[1])
			}
		}
	}
	// A grid without a point where the printer homes: the nearest one is the first.
	var even [][]float64
	for j := 0; j < 8; j++ {
		even = append(even, make([]float64, 8))
	}
	if got := checkNodes(even, whole, fp(115, 115, 135, 135)); len(got) == 0 || math.Hypot(got[0].X-125, got[0].Y-125) > 25 {
		t.Errorf("8 x 8: %v", got)
	}
}

func TestASavedBedMapIsCheckedInsteadOfMeasured(t *testing.T) {
	old := strokePause
	strokePause = 0
	defer func() { strokePause = old }()
	srv, eng := bedServer(t)

	// Nothing is saved yet: the whole bed, as ever.
	s := startAndWait(t, srv, eng, "a.gcode")
	if touches(s) != 0 || strings.Count(s, "BED_MESH_CALIBRATE") != 1 || strings.Contains(plan(srv), "Bed check") {
		t.Fatalf("the first print:\n%s\n%s", plan(srv), s)
	}
	first, ok := mapNote(srv)
	if !ok || first.Bed != 60 {
		t.Fatalf("the measured map is not remembered: %+v %v", first, ok)
	}

	// The same bed at the same temperature: a few touches after the nozzle is clean, and the saved
	// map is in use again.
	s = startAndWait(t, srv, eng, "a.gcode")
	inOrder(t, s, "WIPE_NOZZLE", "SET_GCODE_OFFSET Z_ADJUST=-0.200", "G1 Z5 F300", "G28 Z", "G90\nG1 Z3 F900\nG1 X125.0 Y125.0 F18000\nPROBE SAMPLES=1",
		"G90\nG1 Z3 F900\nBED_MESH_PROFILE LOAD=default", "SDCARD_PRINT_FILE")
	if n := touches(s); n != 12 || strings.Contains(s, "BED_MESH_CALIBRATE") {
		t.Errorf("%d touches, want 12 and no measuring:\n%s", n, s)
	}
	if !strings.Contains(plan(srv), `"title":"Bed check"`) || !strings.Contains(notes(srv), "Bed map checked at 12 points: it still fits") {
		t.Errorf("the user is not told:\n%s\n%s", plan(srv), notes(srv))
	}
	eng.mu.Lock()
	inUse := eng.status["bed_mesh"].(map[string]any)["profile_name"]
	eng.mu.Unlock()
	if inUse != "default" {
		t.Errorf("the saved map is not in use: %v", inUse)
	}
	if n, _ := mapNote(srv); n != first {
		t.Errorf("the note changed without measuring: %+v", n)
	}
	// No touch may start from the plate: the nozzle is lifted before each move.
	for _, l := range eng.scriptsWith("F18000\nPROBE SAMPLES=1") {
		if !strings.HasPrefix(l, "G90\nG1 Z3 F900\nG1 X") {
			t.Errorf("moves over the plate without lifting: %q", l)
		}
	}

	// Something lies under the plate now, 0.05 mm high, at one of the points: the check stops
	// there and the whole bed is measured.
	eng.mu.Lock()
	eng.bed = func(x, y float64) float64 {
		if x == 165 && y == 125 {
			return tilted(x, y) + 0.05
		}
		return tilted(x, y)
	}
	eng.mu.Unlock()
	s = startAndWait(t, srv, eng, "a.gcode")
	if n := touches(s); n < 2 || n >= 12 || strings.Count(s, "BED_MESH_CALIBRATE") != 1 || strings.Contains(s, "BED_MESH_PROFILE LOAD") {
		t.Errorf("a changed bed: %d touches\n%s", n, s)
	}
	inOrder(t, s, "F18000\nPROBE SAMPLES=1", "G90\nG1 Z3 F900", "G28\nBED_MESH_CALIBRATE", "SDCARD_PRINT_FILE")
	if !strings.Contains(notes(srv), "The bed has changed by 0.05 mm") {
		t.Error(notes(srv))
	}
	changed, _ := mapNote(srv)
	if changed.Sum == first.Sum {
		t.Error("the new map is not remembered")
	}
	// 0.02 mm is within what a touch can tell.
	eng.mu.Lock()
	eng.bed = func(x, y float64) float64 {
		if x == 165 && y == 125 {
			return tilted(x, y) + 0.07
		}
		return tilted(x, y)
	}
	eng.mu.Unlock()
	if s = startAndWait(t, srv, eng, "a.gcode"); touches(s) != 12 || strings.Contains(s, "BED_MESH_CALIBRATE") {
		t.Errorf("0.02 mm more:\n%s", s)
	}

	// Switched off: every print measures everything.
	srv.settings.Update(func(c *OpenS1Settings) { c.QuickBedCheck = false })
	if s = startAndWait(t, srv, eng, "a.gcode"); touches(s) != 0 || !strings.Contains(s, "BED_MESH_CALIBRATE") || strings.Contains(plan(srv), "Bed check") {
		t.Errorf("switched off:\n%s", s)
	}
	srv.settings.Update(func(c *OpenS1Settings) { c.QuickBedCheck = true })

	// A map that somebody else measured, here by hand in the console, is not trusted.
	if s = startAndWait(t, srv, eng, "a.gcode"); touches(s) != 12 {
		t.Fatalf("switched on again:\n%s", s)
	}
	eng.mu.Lock()
	eng.maps = []float64{0.02}
	eng.mu.Unlock()
	if err := srv.klipper.RunGcode("G28\nBED_MESH_CALIBRATE"); err != nil {
		t.Fatal(err)
	}
	srv.klipper.pollOnce()
	if s = startAndWait(t, srv, eng, "a.gcode"); touches(s) != 0 || !strings.Contains(s, "BED_MESH_CALIBRATE") {
		t.Errorf("a map from somewhere else:\n%s", s)
	}

	// Without cleaning nothing is homed yet: everything is homed, then checked.
	srv.settings.Update(func(c *OpenS1Settings) { c.CleanNozzle = false })
	eng.mu.Lock()
	eng.setLocked("toolhead", "homed_axes", "")
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	s = startAndWait(t, srv, eng, "a.gcode")
	if touches(s) != 12 || strings.Contains(s, "G28 Z") || strings.Contains(s, "WIPE_NOZZLE") {
		t.Errorf("without cleaning:\n%s", s)
	}
	inOrder(t, s, "G28", "F18000\nPROBE SAMPLES=1", "BED_MESH_PROFILE LOAD=default", "SDCARD_PRINT_FILE")
}

func (e *fakeEngine) scriptsWith(part string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, s := range e.scripts {
		if strings.Contains(s, part) {
			out = append(out, s)
		}
	}
	return out
}

// A map that was measured with a little plastic on the nozzle is too high or too low everywhere by
// the same amount. Every print takes that out by itself, so it is no reason to measure again: only
// the shape of the bed is compared.
func TestOnlyTheShapeOfTheBedIsCompared(t *testing.T) {
	old := strokePause
	strokePause = 0
	defer func() { strokePause = old }()
	srv, eng := bedServer(t)
	eng.mu.Lock()
	eng.maps = []float64{0.06}
	eng.mu.Unlock()
	startAndWait(t, srv, eng, "a.gcode")
	if off, ok := meshAt(srv.poll(), homeX, homeY); !ok || math.Abs(off-0.06) > 1e-6 {
		t.Fatalf("the map is %v at the homing point", off)
	}
	if s := startAndWait(t, srv, eng, "a.gcode"); touches(s) != 12 || strings.Contains(s, "BED_MESH_CALIBRATE") {
		t.Errorf("a map that is 0.06 mm off everywhere:\n%s", s)
	}
}

// The outline of the bed changes with its temperature, so a map from PLA is not used for ABS.
func TestAnotherBedTemperatureIsMeasuredAnew(t *testing.T) {
	old := strokePause
	strokePause = 0
	defer func() { strokePause = old }()
	srv, eng := bedServer(t, [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"})
	startAndWait(t, srv, eng, "a.gcode")
	if s := startAndWait(t, srv, eng, "a.gcode"); touches(s) != 12 {
		t.Fatalf("the second PLA print:\n%s", s)
	}
	writeGcode(t, eng, "abs.gcode", strings.NewReplacer("PLA", "ABS", "bedTemp=60", "bedTemp=100", "=220", "=255").Replace(plaFile))
	eng.mu.Lock()
	eng.setLocked("heater_bed", "temperature", 100.0)
	eng.mu.Unlock()
	if strings.Contains(plan(srv), `"title":"Bed leveling"`) {
		t.Errorf("the plan of the last print: %s", plan(srv))
	}
	s := startAndWait(t, srv, eng, "abs.gcode")
	if touches(s) != 0 || strings.Count(s, "BED_MESH_CALIBRATE") != 1 || !strings.Contains(plan(srv), `"title":"Bed leveling"`) {
		t.Errorf("ABS after PLA:\n%s\n%s", plan(srv), s)
	}
	if n, _ := mapNote(srv); n.Bed != 100 {
		t.Errorf("%+v", n)
	}
	if s = startAndWait(t, srv, eng, "abs.gcode"); touches(s) != 12 {
		t.Errorf("the second ABS print:\n%s", s)
	}
}

// The height of a touch is read from the engine afterwards. If that still says where the head was
// before, it is not a measurement, and nothing may be concluded from it.
func TestAReadingThatIsNotFromTheTouchIsNotTrusted(t *testing.T) {
	old := strokePause
	strokePause = 0
	defer func() { strokePause = old }()
	srv, eng := bedServer(t)
	startAndWait(t, srv, eng, "a.gcode")
	eng.mu.Lock()
	eng.deaf = true
	eng.mu.Unlock()
	if s := startAndWait(t, srv, eng, "a.gcode"); touches(s) != 1 || !strings.Contains(s, "BED_MESH_CALIBRATE") {
		t.Errorf("%d touches without a height:\n%s", touches(s), s)
	}
}

// Leveling that the user starts measures everything, whatever is saved.
func TestLevelingByHandMeasuresTheWholeBed(t *testing.T) {
	old := strokePause
	strokePause = 0
	defer func() { strokePause = old }()
	srv, eng := bedServer(t)
	startAndWait(t, srv, eng, "a.gcode")
	eng.mu.Lock()
	eng.setLocked("print_stats", "state", "complete")
	eng.scripts = nil
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	if err := srv.startLeveling(7); err != nil {
		t.Fatal(err)
	}
	if n := waitTask(t, srv); !n.OK {
		t.Fatalf("%+v", n)
	}
	if s := eng.sent(); touches(s) != 0 || !strings.Contains(s, "BED_MESH_CALIBRATE") {
		t.Errorf("leveling by hand:\n%s", s)
	}
}

// When the engine refuses a step of the check, the bed is measured as before and the print starts.
func TestACheckThatFailsEndsInAFullMeasurement(t *testing.T) {
	old := strokePause
	strokePause = 0
	defer func() { strokePause = old }()
	srv, eng := bedServer(t)
	startAndWait(t, srv, eng, "a.gcode")
	eng.mu.Lock()
	eng.refuse = "BED_MESH_PROFILE LOAD=default"
	eng.mu.Unlock()
	s := startAndWait(t, srv, eng, "a.gcode")
	if touches(s) != 12 || strings.Count(s, "BED_MESH_CALIBRATE") != 1 {
		t.Errorf("the saved map could not be loaded:\n%s", s)
	}
	inOrder(t, s, "BED_MESH_PROFILE LOAD=default", "G28\nBED_MESH_CALIBRATE", "SDCARD_PRINT_FILE")
}

// Seen on 2026-12-27: the printer homed with a thread of plastic under the nozzle, the plate was
// then deeper than a touch may go, and the nozzle was not pressed clean.
func TestThePlateIsFoundAfterHomingOnPlastic(t *testing.T) {
	old := strokePause
	strokePause = 0
	defer func() { strokePause = old }()
	srv, eng := bedServer(t)
	eng.mu.Lock()
	eng.blob, eng.coolStep = 5, 10
	eng.mu.Unlock()
	s := startAndWait(t, srv, eng, "a.gcode")
	inOrder(t, s, "WIPE_NOZZLE\nWIPE_EXIT\nG90\nG1 X", "PROBE SAMPLES=1\nM106 S255", // not found, so nothing after it ran
		"SET_KINEMATIC_POSITION Z=3\nPROBE SAMPLES=1\nM106 S255\nM104 S110\nSET_GCODE_OFFSET Z_ADJUST=-0.200 MOVE=1\nG1 X",
		"G1 Z5 F300", "M104 S140\nG28 Z", "G28\nBED_MESH_CALIBRATE", "SDCARD_PRINT_FILE")
	eng.mu.Lock()
	air, shift, presses := eng.cooledInTheAir, eng.shift, eng.presses
	eng.mu.Unlock()
	if air || shift != 0 || presses != 1 {
		t.Errorf("cooled down in the air: %v; the height is %v mm off afterwards; pressed %d times", air, shift, presses)
	}
	if n := strings.Count(s, "BED_MESH_CALIBRATE"); n != 1 {
		t.Errorf("measured %d times", n)
	}
	if n := strings.Count(s, "WIPE_NOZZLE"); n != 1 {
		t.Errorf("wiped %d times: between the brush and the plate there must be no second round", n)
	}

	// Too deep even then: as before, wiped only. The claimed height must not stay.
	eng.mu.Lock()
	eng.blob = 12
	eng.mu.Unlock()
	s = startAndWait(t, srv, eng, "a.gcode")
	inOrder(t, s, "SET_KINEMATIC_POSITION Z=3\nPROBE SAMPLES=1", "G1 Z5 F300", "M104 S140\nG28 Z", "SDCARD_PRINT_FILE")
	eng.mu.Lock()
	shift, presses = eng.shift, eng.presses
	eng.mu.Unlock()
	if shift != 0 || presses != 1 {
		t.Errorf("the height is %v mm off afterwards; pressed %d times, without a plate", shift, presses)
	}

	// The usual case has none of that.
	s = startAndWait(t, srv, eng, "a.gcode")
	eng.mu.Lock()
	presses = eng.presses
	eng.mu.Unlock()
	if strings.Contains(s, "SET_KINEMATIC_POSITION") || strings.Contains(s, "G28 Z\nG28") || presses != 2 {
		t.Errorf("a normal start, pressed %d times:\n%s", presses, s)
	}
}

// Seen on 2026-12-27: 2 finished and 9 cancelled prints were shown after 9 finished and 4 cancelled.
func TestFinishedPrintsAreCountedAsFinished(t *testing.T) {
	srv, eng, _ := newCalServer(t)
	h := srv.hms
	look := func(state string) {
		setPrintState(srv, eng, map[string]any{"state": state, "filename": "a.gcode"}, map[string]any{})
		h.tick(5)
	}
	counts := func() [2]int {
		h.mu.Lock()
		defer h.mu.Unlock()
		return [2]int{h.stats.PrintsCompleted, h.stats.PrintsCanceled}
	}
	look("printing")
	look("standby") // for a moment, before the engine says how it ended
	look("standby")
	look("complete")
	look("complete")
	if got := counts(); got != [2]int{1, 0} {
		t.Errorf("a finished print: %v", got)
	}
	look("printing")
	look("cancelled")
	if got := counts(); got != [2]int{1, 1} {
		t.Errorf("a cancelled print: %v", got)
	}
	look("printing")
	for i := 0; i < hmsEndingTicks+1; i++ {
		look("standby") // it never says
	}
	if got := counts(); got != [2]int{1, 2} {
		t.Errorf("a print that just stopped: %v", got)
	}
	look("printing")
	look("standby")
	look("printing") // went on
	look("complete")
	if got := counts(); got != [2]int{2, 2} {
		t.Errorf("standby in between: %v", got)
	}

	// The numbers of before are set right once, from the list of prints.
	hist := &HistoryService{srv: srv}
	for _, st := range []string{"completed", "completed", "completed", "cancelled", "error", "in_progress", "completed"} {
		hist.jobs = append(hist.jobs, HistoryJob{Status: st})
	}
	h.mu.Lock()
	h.stats.PrintsCompleted, h.stats.PrintsCanceled = 1, 7
	h.mu.Unlock()
	h.fixCounts(hist)
	if got := counts(); got != [2]int{4, 2} {
		t.Errorf("set right from the list: %v", got)
	}
	hist.jobs = hist.jobs[:1]
	h.mu.Lock()
	h.stats.PrintsCompleted = 9
	h.mu.Unlock()
	h.fixCounts(hist)
	if got := counts(); got != [2]int{9, 2} {
		t.Errorf("set right twice: %v", got)
	}
}

func TestBedSwitchesOnTheWebPage(t *testing.T) {
	srv, _, ts := newCalServer(t)
	for _, key := range []string{"clean_nozzle", "quick_bed_check"} {
		get := func() bool {
			c := srv.settings.Get()
			return map[string]bool{"clean_nozzle": c.CleanNozzle, "quick_bed_check": c.QuickBedCheck}[key]
		}
		if !get() {
			t.Errorf("%s is off in a new installation", key)
		}
		if code, _ := post(t, ts+"/opens1/settings", `{"`+key+`":false}`); code != 200 || get() {
			t.Errorf("%s was not switched off: %d", key, code)
		}
		if post(t, ts+"/opens1/settings", `{"`+key+`":true}`); !get() {
			t.Errorf("%s was not switched on again", key)
		}
	}
	// The switches for "automatic" and for "by hand" are shown one group at a time.
	if css, _ := webFS.ReadFile("web/app.css"); !strings.Contains(string(css), ".btn-row[hidden] { display: none; }") {
		t.Error("a hidden row of switches is shown all the same")
	}
	for _, f := range []string{"web/index.html", "web/calibrate.js"} {
		b, err := webFS.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "optQuickBed") {
			t.Errorf("%s has no switch for the quick bed check", f)
		}
	}
}
