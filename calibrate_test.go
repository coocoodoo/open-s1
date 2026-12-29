package main

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const plaFile = "; nozzle_diameter = 0.6\n; filament_type = PLA\n; filament_flow_ratio = 0.98\nG9111 bedTemp=60 extruderTemp=220\nT0\nG1 X100 Y100 E1\nG1 X140 Y140 E1\n"

// newCalServer is a printer with automatic calibration on and vibration measured already.
func newCalServer(t *testing.T, slots ...[2]string) (*OpenS1Server, *fakeEngine, string) {
	t.Helper()
	prepPollInterval = 5 * time.Millisecond
	if len(slots) == 0 {
		slots = [][2]string{{"ready", "PLA"}}
	}
	st := aceStatus("0-0", slots...)
	st["extruder"].(map[string]any)["pressure_advance"] = 0.03
	srv, eng, ts := newTestServer(t, st)
	cfg := "[virtual_sdcard]\nwhite_lists:\n    SET_VELOCITY_LIMIT\n\n[flow_calibration]\nenable_dyna_PA: true # speed dependent\npa_min_nozzled_comp:0.01\n\n[input_shaper]\nshaper_freq_x: 48.2\nshaper_freq_y: 39.6\n"
	if err := os.WriteFile(srv.printerCfg, []byte(cfg), 0644); err != nil {
		t.Fatal(err)
	}
	eng.dynamic = true
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoCalibrate = true })
	return srv, eng, ts.URL
}

func startAndWait(t *testing.T, srv *OpenS1Server, eng *fakeEngine, name string, opt ...PrintOptions) string {
	t.Helper()
	eng.mu.Lock()
	eng.scripts = nil
	eng.mu.Unlock()
	if err := srv.startPrintFile(name, opt...); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "print start", func() bool { return srv.busyReason() == "" || strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") })
	waitFor(t, "preparation to end", func() bool { return srv.prep.snapshot()["active"] != true })
	if !strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") {
		t.Fatalf("not started: %v\n%s", srv.prep.snapshot(), eng.sent())
	}
	return eng.sent()
}

func notes(srv *OpenS1Server) string {
	b, _ := json.Marshal(srv.prep.snapshot()["notes"])
	return string(b)
}

func TestFlowIsMeasuredOnceAndRemembered(t *testing.T) {
	srv, eng, _ := newCalServer(t)
	eng.flowRuns = []float64{0.024, 0.026}
	writeGcode(t, eng, "a.gcode", plaFile)
	s := startAndWait(t, srv, eng, "a.gcode")

	order := []string{"M140 S60", "G28", `SDCARD_PRINT_FILE FILENAME="Open S1 calibration.gcode"`, "PA_AUTO_CALIBRATE USE_ACE=0 EXTRUDERTEMP=220 BEDTEMP=60", "CANCEL_PRINT", "BED_MESH_CALIBRATE", "M900 K0.02500", `SDCARD_PRINT_FILE FILENAME="a.gcode"`}
	at := -1
	for _, w := range order {
		i := strings.Index(s, w)
		if i <= at {
			t.Fatalf("%q is missing or too early in:\n%s", w, s)
		}
		at = i
	}
	if n := strings.Count(s, "PA_AUTO_CALIBRATE"); n != 2 {
		t.Errorf("%d measurements, want 2 that agree", n)
	}
	if b, _ := os.ReadFile(srv.printerCfg); !strings.Contains(string(b), "enable_dyna_PA: false # speed dependent") || eng.restarts != 1 {
		t.Errorf("the engine must be switched to the readable mode once: %d restarts\n%s", eng.restarts, b)
	}

	// The next print reuses the value, also after a restart of Open S1.
	srv.cal = NewCalMemory(filepath.Dir(srv.cal.path))
	eng.mu.Lock()
	eng.measured = 0 // the engine forgets when a print starts
	eng.mu.Unlock()
	s = startAndWait(t, srv, eng, "a.gcode")
	if strings.Contains(s, "PA_AUTO_CALIBRATE") || !strings.Contains(s, "M900 K0.02500") || eng.restarts != 1 {
		t.Errorf("the saved value was not reused:\n%s", s)
	}
	if !strings.Contains(s, "BED_MESH_CALIBRATE") {
		t.Error("the bed must be measured every time")
	}
}

func TestBadFlowMeasurementsAreNotUsed(t *testing.T) {
	key := spool{Type: "PLA", Color: [3]int{255, 255, 255}, Nozzle: 0.6, Temp: 220}.key()
	for _, c := range []struct {
		name  string
		runs  []float64
		want  float64
		count int
	}{
		{"one wrong", []float64{0.075, 0.024, 0.024}, 0.024, 3},
		{"one failed", []float64{0, 0.024, 0.025}, 0.0245, 3},
		{"all different", []float64{0.075, 0.015, 0.040, 0.025}, 0, 4},
		{"none", []float64{0, 0}, 0, 2},
		{"impossible", []float64{0.9, 0.9}, 0, 2},
		{"same as the value already set", []float64{0.030, 0.030}, 0.030, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, eng, _ := newCalServer(t)
			eng.flowRuns = c.runs
			writeGcode(t, eng, "a.gcode", plaFile)
			s := startAndWait(t, srv, eng, "a.gcode")
			f, _ := srv.cal.filament(key)
			if math.Abs(f.K-c.want) > 1e-9 || strings.Count(s, "PA_AUTO_CALIBRATE") != c.count {
				t.Errorf("saved %v after %d runs, want %v after %d", f.K, strings.Count(s, "PA_AUTO_CALIBRATE"), c.want, c.count)
			}
			if c.want == 0 && !strings.Contains(notes(srv), "was not measured") {
				t.Errorf("the user must be told: %s", notes(srv))
			}
			srv.klipper.pollOnce()
			if live := srv.livePressure(); math.Abs(live-flowMarker) < 1e-6 {
				t.Error("the marker value was left in the engine")
			}
		})
	}
}

func TestCalibrationCanBeSkippedAndTurnedOff(t *testing.T) {
	srv, eng, url := newCalServer(t)
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow = false })
	writeGcode(t, eng, "a.gcode", plaFile)
	eng.mu.Lock()
	eng.setLocked("heater_bed", "temperature", 25.0) // stays cold: leveling waits
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	if code, _ := post(t, url+"/opens1/calibration/skip", ""); code != 409 {
		t.Errorf("nothing to skip yet: %d", code)
	}
	if err := srv.startPrintFile("a.gcode"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "heating", func() bool { return strings.Contains(srv.jobStatus().Stage, "Heating the bed to") })
	if !srv.jobStatus().CanSkip {
		t.Error("the Skip button must be offered")
	}
	if code, _ := post(t, url+"/opens1/calibration/skip", ""); code != 200 {
		t.Fatal("skip refused")
	}
	waitFor(t, "print start", func() bool { return strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") })
	waitFor(t, "preparation to end", func() bool { return srv.prep.snapshot()["active"] != true })
	s := eng.sent()
	if strings.Contains(s, "BED_MESH_CALIBRATE") || strings.Contains(s, "PA_AUTO_CALIBRATE") || strings.Contains(s, "M140 S0") {
		t.Errorf("skip must leave out the rest and keep heating:\n%s", s)
	}
	if !strings.Contains(notes(srv), "Calibration skipped") {
		t.Error(notes(srv))
	}

	quiet := func(what string, opt ...PrintOptions) {
		t.Helper()
		if s := startAndWait(t, srv, eng, "a.gcode", opt...); strings.Contains(s, "CALIBRATE") {
			t.Errorf("%s: calibrated anyway:\n%s", what, s)
		}
	}
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow = true })
	quiet("left out for this print", PrintOptions{Calibration: calSkip})
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoCalibrate = false })
	quiet("turned off")
	srv.settings.Update(func(c *OpenS1Settings) {
		c.AutoCalibrate, c.AutoLevel, c.AutoFlow, c.AutoVibration = true, false, false, false
	})
	quiet("every step off")
}

func TestSavedValuesFollowTheFilament(t *testing.T) {
	srv, eng, _ := newCalServer(t, [2]string{"ready", "PLA"}, [2]string{"ready", "PETG"})
	white := [3]int{255, 255, 255}
	pla, petg := spool{"PLA", white, 0.6, 220, false}, spool{"PETG", white, 0.6, 220, false}
	srv.cal.setK(pla, 0.025, nil)
	srv.cal.setK(petg, 0.045, nil)
	srv.cal.setFlow(pla, 0.931)
	writeGcode(t, eng, "two.gcode", "; nozzle_diameter = 0.6\n; filament_type = PLA;PETG\n; filament_flow_ratio = 0.98,0.95\nG9111 bedTemp=60 extruderTemp=220\nT0\nG1 X100 Y100 E1\nT1\nG1 X140 Y140 E1\n")
	s := startAndWait(t, srv, eng, "two.gcode")
	if !strings.Contains(s, "M221 S95.0\nM900 K0.02500") { // 0.931 / 0.98
		t.Fatalf("values of the first filament are missing:\n%s", s)
	}
	set := func(object, key string, v any) {
		eng.mu.Lock()
		eng.setLocked(object, key, v)
		eng.mu.Unlock()
	}
	tick := func() string {
		eng.mu.Lock()
		eng.scripts = nil
		eng.mu.Unlock()
		srv.klipper.pollOnce()
		srv.tickCalibration()
		time.Sleep(60 * time.Millisecond)
		srv.klipper.pollOnce()
		return eng.sent()
	}
	// The start sequence resets both values.
	set("print_stats", "state", "printing")
	set("extruder", "pressure_advance", 0.03)
	set("gcode_move", "extrude_factor", 1.0)
	if got := tick(); got != "" {
		t.Errorf("too early, nothing is printed yet: %q", got)
	}
	set("print_stats", "filament_used", 12.0)
	set("virtual_sdcard", "current_layer", 1)
	if got := tick(); got != "M900 K0.02500\nM221 S95.0" {
		t.Errorf("first layer: %q", got)
	}
	// Open S1 restarts in the middle of the print, as after a power cut.
	srv.cal, srv.job = NewCalMemory(filepath.Dir(srv.cal.path)), jobCal{}
	set("print_stats", "filename", "two.gcode")
	set("extruder", "pressure_advance", 0.03)
	set("gcode_move", "extrude_factor", 1.0)
	if got := tick(); got != "M900 K0.02500\nM221 S95.0" {
		t.Errorf("after a restart: %q", got)
	}
	// The user turns a knob: leave it alone.
	set("extruder", "pressure_advance", 0.04)
	if got := tick(); got != "" {
		t.Errorf("the user's own value was overwritten: %q", got)
	}
	set("filament_hub", "current_filament", "0-1")
	if got := tick(); got != "M900 K0.04500\nM221 S100.0" {
		t.Errorf("second filament: %q", got)
	}
}

func TestVibrationIsMeasuredWhenDue(t *testing.T) {
	srv, eng, _ := newCalServer(t)
	if due, _ := srv.shaperDue(); due {
		t.Fatal("printer.cfg already has measured values")
	}
	srv.cal.update(func(d *calData) { d.Shaper = ShaperCal{} })
	b, _ := os.ReadFile(srv.printerCfg)
	factory := strings.NewReplacer("48.2", "60.0", "39.6", "60.0").Replace(string(b))
	_ = os.WriteFile(srv.printerCfg, []byte(factory), 0644)
	writeGcode(t, eng, "a.gcode", plaFile)
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow = false })

	result := func(x, y string) {
		srv.klipper.appendGcodeLog("// Recommended shaper_type_x = mzv, shaper_freq_x = "+x+" Hz", "response")
		srv.klipper.appendGcodeLog("// Recommended shaper_type_y = ei, shaper_freq_y = "+y+" Hz", "response")
	}
	result("4.0", "50.0")
	s := startAndWait(t, srv, eng, "a.gcode")
	if !strings.Contains(s, "SHAPER_CALIBRATE AXIS=x") || strings.Contains(s, "SAVE_CONFIG") || !strings.Contains(s, "SET_INPUT_SHAPER SHAPER_FREQ_X=60.0") {
		t.Errorf("an impossible result must be dropped:\n%s", s)
	}
	srv.klipper.logMu.Lock()
	srv.klipper.gcodeLog = nil
	srv.klipper.logMu.Unlock()
	result("47.6", "38.2")
	if s := startAndWait(t, srv, eng, "a.gcode"); !strings.Contains(s, "AXIS=y\n---\nSAVE_CONFIG") {
		t.Errorf("not measured again or not saved:\n%s", s)
	}
	if s := startAndWait(t, srv, eng, "a.gcode"); strings.Contains(s, "SHAPER_CALIBRATE") {
		t.Error("measured again although it was just done")
	}
	srv.hms.mu.Lock()
	srv.hms.stats.TotalPrintHours += shaperHours + 1
	srv.hms.mu.Unlock()
	if s := startAndWait(t, srv, eng, "a.gcode"); !strings.Contains(s, "SHAPER_CALIBRATE") {
		t.Error("due again after many print hours")
	}
}

func TestMeasuredAreaReachesThePurgeLine(t *testing.T) {
	a := areaFor(PrintFootprint{HasBounds: true, MinX: 20, MaxX: 40, MinY: 60, MaxY: 80})
	if a.MinX > 13 || a.MaxX < purgeMaxX || a.MinY > 53 || a.MaxY < probeSafeHi {
		t.Errorf("area %+v leaves out the part or the purge line", a)
	}
	full, points := meshPlan(areaFor(PrintFootprint{}), 9)
	if points != 81 || !strings.Contains(full, "PROBE_COUNT=9,9 ALGORITHM=bicubic") {
		t.Errorf("unknown size: %s", full)
	}
	for x := 20.0; x < 200; x += 15 {
		for y := 20.0; y < 200; y += 15 {
			cmd, n := meshPlan(areaFor(PrintFootprint{HasBounds: true, MinX: x, MaxX: x + 30, MinY: y, MaxY: y + 30}), 9)
			var nx, ny int
			i := strings.Index(cmd, "PROBE_COUNT=")
			if c, err := parsePair(cmd[i+12:]); err != nil {
				t.Fatal(err)
			} else {
				nx, ny = c[0], c[1]
			}
			lagrange := strings.HasSuffix(cmd, "lagrange")
			if nx < 3 || ny < 3 || nx > 9 || ny > 9 || lagrange && max(nx, ny) > 6 || !lagrange && min(nx, ny) < 4 || n != nx*ny {
				t.Fatalf("the engine refuses %s", cmd)
			}
			if strings.Contains(cmd, "ADAPTIVE") {
				t.Fatal("the engine would use an area from an earlier print")
			}
		}
	}
}

func TestFlowTestPrintAndChoice(t *testing.T) {
	srv, eng, url := newCalServer(t)
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoCalibrate = false })
	srv.preview = NewPreviewService(srv, t.TempDir())
	if code, m := post(t, url+"/opens1/flowtest", `{"slot":3}`); code != 409 {
		t.Errorf("empty slot accepted: %v", m)
	}
	code, m := post(t, url+"/opens1/flowtest", `{"slot":0}`)
	if code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	test := srv.flowTest()
	b, err := os.ReadFile(eng.gcodeDir + "/" + test.File)
	if err != nil {
		t.Fatal(err)
	}
	checkFlowGcode(t, string(b), *test)
	a, err := AnalyzeGcode(eng.gcodeDir+"/"+test.File, []string{"SET_VELOCITY_LIMIT"})
	if err != nil || len(a.Ignored) > 0 || !a.FlowTest || a.NozzleTemp != 220 || a.BedTemp != 60 || len(a.Tools) != 1 {
		t.Errorf("%+v %v", a, err)
	}
	if s := eng.sent(); !strings.Contains(s, "SDCARD_PRINT_FILE") {
		t.Errorf("not started:\n%s", s)
	}

	code, m = post(t, url+"/opens1/flowtest/result", `{"pad":2}`)
	if code != 200 || toFloat(m["flow"]) != 0.94 || m["repeat"] != false || srv.flowTest() != nil {
		t.Errorf("%d %v", code, m)
	}
	writeGcode(t, eng, "a.gcode", plaFile)
	if s := startAndWait(t, srv, eng, "a.gcode"); !strings.Contains(s, "M221 S95.9") { // 0.94 / 0.98
		t.Errorf("the choice is not used:\n%s", s)
	}
	// A finer test goes around the saved value and is itself printed without correction.
	if code, m = post(t, url+"/opens1/flowtest", `{"slot":0,"fine":true}`); code != 200 {
		t.Fatal(m)
	}
	if f := srv.flowTest().Flows; f[0] != 0.91 || f[3] != 0.94 || f[6] != 0.97 {
		t.Errorf("fine steps %v", f)
	}
	if s := eng.sent(); !strings.HasSuffix(strings.Split(s[strings.LastIndex(s, "M221"):], "\n")[0], "S100.0") {
		t.Errorf("the test must print exactly its own amounts:\n%s", s)
	}
}

func TestFilamentRoutes(t *testing.T) {
	srv, _, url := newCalServer(t)
	sp := spool{"PLA", [3]int{1, 2, 3}, 0.6, 220, false}
	srv.cal.setK(sp, 0.025, []float64{0.025, 0.025})
	srv.cal.setFlow(sp, 0.95)
	key := sp.key()
	if code, _ := post(t, url+"/opens1/filaments", `{"key":"`+key+`","flow":3}`); code != 400 {
		t.Error("three times the plastic accepted")
	}
	if _, _ = post(t, url+"/opens1/filaments", `{"key":"`+key+`","measure_again":true}`); true {
		if f, _ := srv.cal.filament(key); f.K != 0 || f.Flow != 0.95 {
			t.Errorf("only the pressure value should go: %+v", f)
		}
	}
	req, _ := http.NewRequest(http.MethodDelete, url+"/opens1/filaments?key="+strings.ReplaceAll(key, "|", "%7C"), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, ok := srv.cal.filament(key); ok {
		t.Error("not deleted")
	}
	// A filament at another temperature keeps the tested amount, but needs its own pressure value.
	srv.cal.setFlow(sp, 0.95)
	sp.Temp = 240
	if srv.cal.flowFor(sp) != 0.95 {
		t.Error("the amount hardly depends on temperature")
	}
	if len(srv.unknownFlow(map[int]jobSpool{0: {spool: sp}})) != 1 {
		t.Error("pressure depends on temperature")
	}
}

// A printer whose only bed map was measured under one part: a print somewhere else that is started
// without leveling runs on it, because the engine has no other.
func TestLastMeasuredAreaIsKnown(t *testing.T) {
	old := strokePause
	strokePause = 0
	defer func() { strokePause = old }()
	srv, eng := bedServer(t)
	eng.mu.Lock()
	eng.setLocked("filament_hub", "filament_present", 0) // as Open S1 leaves it after a print
	eng.mu.Unlock()
	writeGcode(t, eng, "left.gcode", "; nozzle_diameter = 0.6\nG9111 bedTemp=60 extruderTemp=220\nT0\nG1 X20 Y120 E1\nG1 X60 Y160 E1\n")
	writeGcode(t, eng, "front.gcode", "; nozzle_diameter = 0.6\nG9111 bedTemp=60 extruderTemp=220\nT0\nG1 X180 Y20 E1\nG1 X220 Y60 E1\n")
	if s := startAndWait(t, srv, eng, "left.gcode"); strings.Count(s, areaCommand) != 1 {
		t.Fatalf("not measured under the part:\n%s", s)
	}
	printOver(srv, eng)
	startAndWait(t, srv, eng, "left.gcode", PrintOptions{Calibration: calSkip})
	if name, _, _, _ := mapNow(srv); name != mapArea || strings.Contains(notes(srv), "another part of the plate") {
		t.Errorf("this part was just measured: on %q, %s", name, notes(srv))
	}
	printOver(srv, eng)
	startAndWait(t, srv, eng, "front.gcode", PrintOptions{Calibration: calSkip})
	if !strings.Contains(notes(srv), "another part of the plate") {
		t.Error("the user must know that the old measurement does not fit")
	}
	printOver(srv, eng)
	if err := srv.klipper.RunGcode("G28\nBED_MESH_CALIBRATE ROUND_PROBE_COUNT=9"); err != nil { // by hand, whole bed
		t.Fatal(err)
	}
	startAndWait(t, srv, eng, "front.gcode", PrintOptions{Calibration: calSkip})
	if strings.Contains(notes(srv), "another part of the plate") {
		t.Error("the whole bed was measured")
	}
}

func TestFootprintCoversTheWholeFirstLayer(t *testing.T) {
	srv, eng, _ := newCalServer(t)
	_ = srv
	var b strings.Builder
	b.WriteString("G28\n;LAYER_CHANGE\n")
	for i := 0; i < 9000; i++ { // a detailed first layer
		fmt.Fprintf(&b, "G1 X%.2f Y%.2f E0.1\n", 30+float64(i)*0.02, 50+float64(i%40))
	}
	b.WriteString(";LAYER_CHANGE\nG1 X100 Y60 E1\n;LAYER_CHANGE\nG1 X240 Y240 E1\n")
	writeGcode(t, eng, "big.gcode", b.String())
	fp := ParseGcodeFootprint(eng.gcodeDir+"/big.gcode", "big.gcode")
	if fp.MaxX < 209 || fp.MaxX > 211 || fp.MaxY > 91 {
		t.Errorf("got %+v", fp)
	}
}

func TestLoadsTheRightSpoolBeforeMeasuring(t *testing.T) {
	two := "; nozzle_diameter = 0.6\n; filament_type = PLA;PETG\nG9111 bedTemp=60 extruderTemp=220\nT0\nG1 X100 Y100 E1\nT1\nG1 X140 Y140 E1\n"
	srv, eng, _ := newCalServer(t, [2]string{"ready", "PLA"}, [2]string{"ready", "PETG"})
	eng.flowRuns = []float64{0.040, 0.041, 0.024, 0.025}
	writeGcode(t, eng, "two.gcode", two)
	s := startAndWait(t, srv, eng, "two.gcode")
	// The filament that is printed first is measured last and stays in the nozzle.
	if fmt.Sprint(eng.jobSlots) != "[1 0]" || strings.Count(s, "PA_AUTO_CALIBRATE") != 4 {
		t.Errorf("order %v:\n%s", eng.jobSlots, s)
	}
	for kind, want := range map[string]float64{"PLA": 0.0245, "PETG": 0.0405} {
		if f, _ := srv.cal.filament(spool{kind, [3]int{255, 255, 255}, 0.6, 220, false}.key()); f.K != want {
			t.Errorf("%s: %v, want %v", kind, f.K, want)
		}
	}

	srv, eng, _ = newCalServer(t, [2]string{"ready", "ABS"}, [2]string{"ready", "PLA"})
	eng.stuck = true
	writeGcode(t, eng, "a.gcode", plaFile)
	s = startAndWait(t, srv, eng, "a.gcode")
	if strings.Contains(s, "PA_AUTO_CALIBRATE") || !strings.Contains(notes(srv), "slot 2 could not be loaded") {
		t.Errorf("the print must start without the measurement: %s\n%s", notes(srv), s)
	}
}

func TestUnevenBedMessage(t *testing.T) {
	srv, eng, url := newCalServer(t)
	// The user's own bed, front row first.
	bed := [][]float64{
		{0.52, 0.20, 0.03, -0.10, -0.24, -0.32, -0.31}, {0.46, 0.16, 0.02, -0.08, -0.22, -0.34, -0.32},
		{0.41, 0.20, 0.09, -0.03, -0.19, -0.31, -0.32}, {0.30, 0.20, 0.08, 0, -0.14, -0.26, -0.37},
		{0.13, 0.09, 0.03, -0.05, -0.18, -0.33, -0.44}, {0, 0, -0.01, -0.07, -0.21, -0.36, -0.49},
		{-0.17, -0.07, -0.05, -0.09, -0.24, -0.39, -0.52}}
	measure := func(scale float64) string {
		var m []any
		for _, r := range bed {
			var row []any
			for _, v := range r {
				row = append(row, v*scale)
			}
			m = append(m, row)
		}
		eng.mu.Lock()
		eng.setLocked("bed_mesh", "probed_matrix", m)
		eng.mu.Unlock()
		srv.klipper.pollOnce()
		b, _ := json.Marshal(srv.hms.Evaluate())
		return string(b)
	}
	if s := measure(1); !strings.Contains(s, "Bed is not level (1.04 mm)") || !strings.Contains(s, "left side is 0.6 mm higher") || strings.Contains(s, "level_7x7") {
		t.Errorf("message: %s", s)
	}
	if code, _ := post(t, url+"/opens1/hms/fix", `{"action":"accept_bed"}`); code != 200 {
		t.Fatal("not accepted")
	}
	if s := measure(1.1); strings.Contains(s, "HMS-0402") {
		t.Error("back again although it was confirmed")
	}
	if s := measure(1.5); !strings.Contains(s, "Bed is not level (1.56 mm)") {
		t.Error("clearly worse must be reported again")
	}
	if s := measure(2.5); !strings.Contains(s, "sits flat") || !strings.Contains(s, "level_7x7") {
		t.Error("something is under the plate")
	}
	if s := measure(0.5); strings.Contains(s, "HMS-0402") {
		t.Error("half a millimetre is normal")
	}
	// A map that was measured under one print, as the printer has in use from 1.1.16 on.
	eng.mu.Lock()
	eng.setLocked("bed_mesh", "mesh_min", []any{81.0, 92.0})
	eng.setLocked("bed_mesh", "mesh_max", []any{167.0, 240.0})
	eng.mu.Unlock()
	if s := measure(1.5); strings.Contains(s, "HMS-0402") {
		t.Error("the area of one print says nothing about the whole bed")
	}
	eng.mu.Lock()
	eng.setLocked("bed_mesh", "mesh_min", []any{5.0, 5.0})
	eng.setLocked("bed_mesh", "mesh_max", []any{245.0, 245.0})
	eng.mu.Unlock()
	if s := measure(1.5); !strings.Contains(s, "HMS-0402") {
		t.Error("the whole bed again")
	}
}
