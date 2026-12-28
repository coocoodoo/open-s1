package main

import (
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func inOrder(t *testing.T, s string, want ...string) {
	t.Helper()
	at := 0
	for _, w := range want {
		i := strings.Index(s[at:], w)
		if i < 0 {
			t.Fatalf("%q is missing or too early in:\n%s", w, s)
		}
		at += i + len(w)
	}
}

func TestTheNozzleIsCleanedBeforeLeveling(t *testing.T) {
	old := strokePause
	strokePause = 0
	defer func() { strokePause = old }()
	srv, eng, _ := newCalServer(t)
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow = false })
	eng.coolStep = 10
	writeGcode(t, eng, "a.gcode", plaFile)
	srv.cal.update(func(d *calData) { d.NozzleTemp = 255 }) // ABS before
	eng.mu.Lock()
	eng.setLocked("gcode_move", "homing_origin", []any{0.0, 0.0, 0.07, 0.0}) // left over from the last print
	eng.mu.Unlock()
	s := startAndWait(t, srv, eng, "a.gcode")
	inOrder(t, s, "M140 S60", "BED_MESH_CLEAR\nG28", "TO_THROW_POSITION", "M104 S210", "WIPE_NOZZLE", "PROBE SAMPLES=1", "M106 S255\nM104 S110",
		"SET_GCODE_OFFSET Z_ADJUST=-0.200 MOVE=1\nG1 X", "M106 S0", "G1 Z5", "SET_GCODE_OFFSET Z=0.070", "M104 S140", "G28\nBED_MESH_CALIBRATE", "SDCARD_PRINT_FILE")
	eng.mu.Lock()
	scripts, air, offset := eng.scripts, eng.cooledInTheAir, eng.offset
	eng.mu.Unlock()
	var press string
	rubs := 0
	for _, l := range scripts {
		if strings.Contains(l, "WIPE_NOZZLE") {
			press = l
		}
		if strings.HasPrefix(l, "G1 X") && strings.HasSuffix(l, "F480") {
			rubs++
		}
	}
	// From the brush to the plate without a break, and then no move that names a height: the engine
	// would lift the nozzle to zero.
	inOrder(t, press, "WIPE_ENTER\nWIPE_NOZZLE\nWIPE_EXIT\nG90\nG1 X", " Y252 F30000\nPROBE SAMPLES=1\n", "M104 S110\nSET_GCODE_OFFSET Z_ADJUST=-0.200 MOVE=1\nG1 X", "F480")
	if after := press[strings.Index(press, "PROBE"):]; regexp.MustCompile(`G1[^\n]*Z|G28|G91`).MatchString(after) {
		t.Errorf("the nozzle leaves the plate:\n%s", after)
	}
	if offset != 0.07 {
		t.Errorf("the offset stays at %v", offset)
	}
	if air || rubs < 3 {
		t.Errorf("cooled down in the air: %v, rubbed %d more times", air, rubs)
	}
	if n := strings.Count(s, "BED_MESH_CALIBRATE"); n != 1 {
		t.Errorf("measured %d times", n)
	}
	if got := srv.residueTemp(0); got != 220 {
		t.Errorf("the next cleaning starts from %v, want the temperature of this print", got)
	}

	srv.settings.Update(func(c *OpenS1Settings) { c.CleanNozzle = false })
	if s := startAndWait(t, srv, eng, "a.gcode"); strings.Contains(s, "WIPE_NOZZLE") || strings.Contains(s, "PROBE SAMPLES") || !strings.Contains(s, "BED_MESH_CALIBRATE") {
		t.Errorf("cleaning is switched off:\n%s", s)
	}
}

func TestNextToAHotBedTheNozzleStaysWarmer(t *testing.T) {
	srv, eng, _ := newCalServer(t, [2]string{"ready", "ABS"})
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow = false })
	eng.mu.Lock()
	eng.setLocked("heater_bed", "temperature", 100.0)
	eng.mu.Unlock()
	writeGcode(t, eng, "a.gcode", strings.NewReplacer("PLA", "ABS", "bedTemp=60", "bedTemp=100", "=220", "=255").Replace(plaFile))
	inOrder(t, startAndWait(t, srv, eng, "a.gcode"), "M104 S210", "PROBE SAMPLES=1", "M104 S125", "BED_MESH_CALIBRATE")
}

// The engine sets the height of the print in G9111. The nozzle must not get hot and dirty before that.
func TestTheNozzleStaysCleanUntilThePrintStarts(t *testing.T) {
	srv, eng, _ := newCalServer(t)
	eng.flowRuns = []float64{0.024, 0.024}
	writeGcode(t, eng, "a.gcode", plaFile)
	line := func() string {
		b, _ := os.ReadFile(filepath.Join(eng.gcodeDir, "a.gcode"))
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "G9111") {
				return l
			}
		}
		return ""
	}
	s := startAndWait(t, srv, eng, "a.gcode")
	inOrder(t, s, "PA_AUTO_CALIBRATE", "WIPE_NOZZLE", "BED_MESH_CALIBRATE", `FILENAME="a.gcode"`) // measuring flow comes first
	if got := line(); got != "G9111 bedTemp=60 extruderTemp=220 wipeTemp=140" {
		t.Errorf("%q", got)
	}
	// Nothing was cleaned this time, so the engine has to do it.
	startAndWait(t, srv, eng, "a.gcode", PrintOptions{Calibration: calSkip})
	if got := line(); got != "G9111 bedTemp=60 extruderTemp=220 wipeTemp=205" {
		t.Errorf("%q", got)
	}
	startAndWait(t, srv, eng, "a.gcode")
	if got := line(); got != "G9111 bedTemp=60 extruderTemp=220 wipeTemp=140" {
		t.Errorf("%q", got)
	}
}

func TestSetWipeTemp(t *testing.T) {
	head := "; x\r\n" + strings.Repeat("; thumbnail "+strings.Repeat("A", 90)+"\n", 2000)
	for name, c := range map[string][3]string{
		"added":           {"G9111 bedTemp=55 extruderTemp=220\nT0\nG1 X1\n", "140", "G9111 bedTemp=55 extruderTemp=220 wipeTemp=140\nT0\nG1 X1\n"},
		"windows lines":   {"G9111 bedTemp=55 extruderTemp=220 \r\nT0\r\n", "140", "G9111 bedTemp=55 extruderTemp=220 wipeTemp=140 \r\nT0\r\n"},
		"changed":         {"G9111 bedTemp=55 wipeTemp=140 extruderTemp=220\nT0\n", "205", "G9111 bedTemp=55 wipeTemp=205 extruderTemp=220\nT0\n"},
		"usual":           {"G9111 bedTemp=55 extruderTemp=220\nT0\n", "205", "G9111 bedTemp=55 extruderTemp=220\nT0\n"},
		"another start":   {"G28\nG1 X1\n", "140", "G28\nG1 X1\n"},
		"without newline": {"G9111 bedTemp=55 extruderTemp=220", "140", "G9111 bedTemp=55 extruderTemp=220 wipeTemp=140"},
	} {
		file := filepath.Join(t.TempDir(), "a.gcode")
		_ = os.WriteFile(file, []byte(head+c[0]), 0644)
		temp, _ := strconv.Atoi(c[1])
		changed, err := setWipeTemp(file, temp)
		b, _ := os.ReadFile(file)
		if err != nil || string(b) != head+c[2] || changed != (c[0] != c[2]) {
			t.Errorf("%s: %v %v %q", name, changed, err, strings.TrimPrefix(string(b), head))
		}
		if left, _ := filepath.Glob(file + ".*"); len(left) != 0 {
			t.Errorf("%s: %v is left", name, left)
		}
	}
}

// The first print with 1.1.1 on the real printer: the map was 0.19 mm too low where it has to be 0.
func TestAWrongBedMapIsMeasuredAgainAndNeverUsed(t *testing.T) {
	srv, eng, _ := newCalServer(t)
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow, c.CleanNozzle = false, false })
	writeGcode(t, eng, "a.gcode", plaFile)
	eng.maps = []float64{-0.191, 0.009}
	s := startAndWait(t, srv, eng, "a.gcode")
	inOrder(t, s, "BED_MESH_CALIBRATE", "WIPE_NOZZLE", "PROBE SAMPLES", "BED_MESH_CALIBRATE", "SDCARD_PRINT_FILE")

	eng.mu.Lock()
	eng.maps, eng.scripts = []float64{-0.191, -0.35}, nil
	eng.mu.Unlock()
	if err := srv.startPrintFile("a.gcode"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the end", func() bool { return srv.prep.snapshot()["active"] != true })
	s = eng.sent()
	if strings.Contains(s, "SDCARD_PRINT_FILE") || !strings.Contains(s, "M104 S0\nM140 S0") {
		t.Errorf("a print with a wrong map was started, or the heaters stayed on:\n%s", s)
	}
	if e := toString(srv.prep.snapshot()["error"]); !strings.Contains(e, "0.35 mm too low twice") {
		t.Errorf("%q", e)
	}
	// Without leveling the wrong map would be used: say so.
	startAndWait(t, srv, eng, "a.gcode", PrintOptions{Calibration: calSkip})
	if !strings.Contains(notes(srv), "bed map is 0.35 mm off") {
		t.Error(notes(srv))
	}
}

func TestThePressedNozzleAlwaysComesUp(t *testing.T) {
	srv, eng, _ := newCalServer(t)
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow = false })
	writeGcode(t, eng, "a.gcode", plaFile)
	eng.refuse = "PROBE SAMPLES=1" // the sensor does not answer: go on with the wiped nozzle
	s := startAndWait(t, srv, eng, "a.gcode")
	inOrder(t, s, "WIPE_NOZZLE", "PROBE SAMPLES", "G1 Z5 F300", "BED_MESH_CALIBRATE", "SDCARD_PRINT_FILE")

	prep := &srv.prep
	if !prep.begin("x") {
		t.Fatal("busy")
	}
	eng.mu.Lock()
	eng.refuse, eng.scripts = "", nil
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	prep.mu.Lock()
	prep.cancelled = true
	prep.mu.Unlock()
	if err := srv.nozzleUntil("x", nozzleHeatTimeout, func(float64) bool { return true }); err == nil {
		t.Error("cancel is ignored")
	}
	prep.finish(nil)
}

// After cleaning the map of the real printer was still 0.06 mm too low.
func TestEveryPrintTakesOutTheErrorOfTheBedMap(t *testing.T) {
	bed := func(z float64) map[string]any {
		return map[string]any{"bed_mesh": map[string]any{"mesh_min": []any{5.0, 5.0}, "mesh_max": []any{245.0, 245.0},
			"probed_matrix": []any{[]any{0.2 + z, z, z - 0.3}, []any{0.2 + z, z, z - 0.3}, []any{0.2 + z, z, z - 0.3}}}}
	}
	for off, want := range map[float64]float64{-0.0604: 0.06, 0.02: -0.02, 0: 0, -0.191: 0.191, -0.5: 0} {
		if got := mapFix(bed(off)); math.Abs(got-want) > 1e-9 {
			t.Errorf("map off by %v: %v, want %v", off, got, want)
		}
	}
	if mapFix(map[string]any{}) != 0 {
		t.Error("no map")
	}
	srv, eng, _ := newCalServer(t)
	srv.settings.Update(func(c *OpenS1Settings) { c.FirstLayerTrim = -0.02 })
	srv.tickZTrim() // idle
	eng.mu.Lock()
	for k, v := range bed(-0.06)["bed_mesh"].(map[string]any) {
		eng.setLocked("bed_mesh", k, v)
	}
	eng.mu.Unlock()
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "x.gcode", "filament_used": 5.0}, map[string]any{"current_layer": 1.0, "file_position": 1e9})
	srv.tickZTrim()
	srv.tickZTrim()
	if n := strings.Count(eng.sent(), "SET_GCODE_OFFSET"); n != 1 || !strings.Contains(eng.sent(), "SET_GCODE_OFFSET Z_ADJUST=0.040 MOVE=1") {
		t.Errorf("%d times:\n%s", n, eng.sent())
	}
}

// No print can get there: the area for prints ends at Y250, and the purge line is at Y255.
func TestPressSpot(t *testing.T) {
	seen := map[float64]bool{}
	for i := 0; i < 20; i++ {
		x, y := pressSpot(i)
		seen[x] = true
		if x-6 < 100 || x+6 > 150 || y-1 < 250.5 || y+1 > 254 {
			t.Errorf("X%v Y%v", x, y)
		}
	}
	if len(seen) != 8 {
		t.Errorf("only %d places", len(seen))
	}
}

func TestMeshAt(t *testing.T) {
	st := map[string]any{"bed_mesh": map[string]any{"probed_matrix": []any{}, "profiles": map[string]any{"default": map[string]any{
		"points":      []any{[]any{0.0, 0.2}, []any{0.4, 0.6}},
		"mesh_params": map[string]any{"min_x": 5.0, "max_x": 245.0, "min_y": 5.0, "max_y": 245.0}}}}}
	if z, ok := meshAt(st, 125, 125); !ok || math.Abs(z-0.3) > 1e-9 {
		t.Errorf("%v %v", z, ok)
	}
	if z, ok := meshAt(st, 245, 5); !ok || math.Abs(z-0.2) > 1e-9 {
		t.Errorf("%v %v", z, ok)
	}
	if _, ok := meshAt(st, 2, 125); ok {
		t.Error("outside of the map")
	}
	if _, ok := meshAt(map[string]any{}, 125, 125); ok {
		t.Error("no map")
	}
}

func TestLayerSteps(t *testing.T) {
	for _, c := range []struct {
		now  float64
		fine bool
	}{{0, false}, {0.03, true}, {-0.2, false}, {0.2, false}, {0.2, true}, {-0.13, true}} {
		s := layerSteps(c.now, 0.2, c.fine)
		for i, v := range s {
			if v < -0.1401 || v > maxZTrim+1e-9 || i > 0 && v <= s[i-1] {
				t.Errorf("%+v: %v", c, s)
			}
		}
		if math.Abs(c.now) < 0.05 && s[3] != c.now {
			t.Errorf("%+v is not in the middle: %v", c, s)
		}
	}
}

var reMove = regexp.MustCompile(`([XYZE])(-?[\d.]+)`)

func TestLayerTestGcode(t *testing.T) {
	for _, nozzle := range []float64{0.2, 0.4, 0.6, 0.8} {
		for _, base := range []float64{0, 0.1, -0.12} {
			h := firstLayerFor(nozzle)
			test := LayerTest{Type: "PLA", Nozzle: nozzle, Temp: 220, Heights: layerSteps(base, h, false), Base: base}
			code := LayerTestGcode(test, 60)
			full := filepath.Join(t.TempDir(), "x.gcode")
			_ = os.WriteFile(full, []byte(code), 0644)
			a, err := AnalyzeGcode(full, []string{"SET_VELOCITY_LIMIT"})
			if err != nil || len(a.Ignored) > 0 || a.NozzleTemp != 220 || a.BedTemp != 60 || len(a.Tools) != 1 || a.FlowTest {
				t.Fatalf("%v %+v", err, a)
			}
			var x, y, z, plastic float64
			width := math.Round(nozzle*1.2*100) / 100
			heights := map[int]float64{}
			body := code[strings.Index(code, "G4 P3000"):strings.LastIndex(code, "G92 E0")]
			for _, l := range strings.Split(body, "\n") {
				if !strings.HasPrefix(l, "G1 ") {
					continue
				}
				nx, ny, e := x, y, 0.0
				for _, m := range reMove.FindAllStringSubmatch(l, -1) {
					v, _ := strconv.ParseFloat(m[2], 64)
					switch m[1] {
					case "X":
						nx = v
					case "Y":
						ny = v
					case "Z":
						z = v
					case "E":
						e = v
					}
				}
				if d := math.Hypot(nx-x, ny-y); e > 0 && d > 0 {
					plastic += e
					if per := e / d * filamentArea; per > width*h || per < width*h*0.8 {
						t.Fatalf("%.3f mm2 in a line of %.2f x %.2f", per, width, h)
					}
					if z < layerGapMin-1e-9 || z+base < layerGapMin-1e-9 {
						t.Fatalf("too close to the plate: Z %.3f with %.2f saved", z, base)
					}
					for i := range test.Heights {
						if px, py := padOrigin(i); nx > px && nx < px+padSize && ny > py && ny < py+padSize {
							heights[i] = z
						}
					}
				}
				x, y = nx, ny
			}
			for i, want := range test.Heights {
				if got := heights[i] + base - h; math.Abs(got-want) > 0.0051 && heights[i] > layerGapMin && z > layerGapMin && want > layerGapMin-h+math.Max(base, 0) {
					t.Errorf("nozzle %v, saved %v: pad %d is printed at %+.3f, but choosing it saves %+.3f", nozzle, base, i+1, got, want)
				}
			}
			if len(heights) != 7 || plastic < 100 {
				t.Errorf("%d pads, %.0f mm of filament", len(heights), plastic)
			}
		}
	}
}

func TestLayerTestPrintAndChoice(t *testing.T) {
	srv, eng, url := newCalServer(t)
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow, c.FirstLayerTrim = false, 0.02 })
	if code, m := post(t, url+"/opens1/layertest", `{"slot":3}`); code != 409 {
		t.Errorf("an empty slot was accepted: %d %v", code, m)
	}
	if code, m := post(t, url+"/opens1/layertest", `{"slot":0}`); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	waitFor(t, "print start", func() bool {
		return strings.Contains(eng.sent(), `SDCARD_PRINT_FILE FILENAME="First layer test PLA.gcode"`)
	})
	waitFor(t, "preparation to end", func() bool { return srv.prep.snapshot()["active"] != true })
	inOrder(t, eng.sent(), "WIPE_NOZZLE", "BED_MESH_CALIBRATE", "SDCARD_PRINT_FILE")

	srv.printEnded("complete", "First layer test PLA.gcode", "", 300)
	if n := srv.notices.next(true); n == nil || n.Page != "layertest" {
		t.Fatalf("%+v", n)
	}
	srv.trim.live = 0.05 // the user tried something during the test
	if code, m := post(t, url+"/opens1/layertest/result", `{"pad":3}`); code != 200 || m["height"] != -0.02 || m["repeat"] != false {
		t.Fatalf("%d %v", code, m)
	}
	if got := NewSettingsStore(filepath.Dir(srv.settings.path)).Get().FirstLayerTrim; got != -0.02 {
		t.Errorf("after a restart the height is %v", got)
	}
	if srv.liveTrim() != 0 || srv.layerTest() != nil {
		t.Error("something is left of the test")
	}
	srv.cal.update(func(d *calData) { d.Layer = &LayerTest{File: "First layer test PLA.gcode"} })
	if srv.printEnded("cancelled", "First layer test PLA.gcode", "", 3); srv.layerTest() != nil {
		t.Error("a cancelled test asks for the best pad")
	}
	if code, _ := post(t, url+"/opens1/layertest/result", `{"pad":3}`); code != 409 {
		t.Error("there is nothing to choose any more")
	}
}
