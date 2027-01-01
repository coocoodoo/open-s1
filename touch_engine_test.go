package main

import (
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// press runs what a button of the page that is shown does.
func (a *TouchApp) press(t *testing.T, id string) {
	t.Helper()
	for _, b := range a.buttons {
		if b.ID == id {
			b.Action()
			return
		}
	}
	t.Fatalf("there is no button %q on %s", id, a.pageKey())
}

func (a *TouchApp) hasButton(id string) bool {
	for _, b := range a.buttons {
		if b.ID == id {
			return true
		}
	}
	return false
}

func TestTheLastPageOfThePrintOptionsSwitchesTheEngine(t *testing.T) {
	a, eng := touchFixture(t)
	setPrintState(a.srv, eng, map[string]any{"state": "standby"}, nil)
	stock := filepath.Dir(a.srv.printerCfg)
	sys := &fakeSystem{procs: []engineProc{{PID: 1, Dir: stock}}, startOK: true, stock: stock}
	sys.install(t, a.srv)
	fresh := func() {
		a.srv.engine.mu.Lock()
		a.srv.engine.seenAt = time.Time{}
		a.srv.engine.mu.Unlock()
	}
	shot := func(name string) {
		if dir := os.Getenv("OPENS1_SHOTS"); dir != "" {
			f, _ := os.Create(filepath.Join(dir, name+".png"))
			_ = png.Encode(f, a.canvas.Img)
			f.Close()
		}
	}

	a.show("settings/print")
	a.press(t, "po_pg-") // there is nothing before the first page
	if a.pageKey() != "settings/print" {
		t.Fatalf("the first page led to %s", a.pageKey())
	}
	a.press(t, "po_pg+")
	a.show(a.pageKey())
	if a.pageKey() != "settings/camera" {
		t.Fatalf("the second page is %s", a.pageKey())
	}
	a.press(t, "po_pg+")
	a.show(a.pageKey())
	if a.pageKey() != "settings/engine" {
		t.Fatalf("the third page is %s", a.pageKey())
	}
	if a.hasButton("en_open") {
		t.Fatal("the open engine is offered without its files")
	}
	shot("engine_no_files")

	_ = os.MkdirAll(a.srv.openEngineDir(), 0755)
	for _, name := range []string{"gklib", "libc_helper.so"} {
		if err := os.WriteFile(filepath.Join(a.srv.openEngineDir(), name), armProgram(), 0755); err != nil {
			t.Fatal(err)
		}
	}
	fresh()

	// Not during a print, and not without asking.
	setPrintState(a.srv, eng, map[string]any{"state": "printing", "filename": "Benchy 0.28mm.gcode"}, nil)
	a.show("settings/engine")
	a.press(t, "en_open")
	if a.modal != nil || !strings.HasPrefix(a.toastMsg, "Not now") {
		t.Fatalf("a print is running, and the page answered %q", a.toastMsg)
	}
	setPrintState(a.srv, eng, map[string]any{"state": "standby"}, nil)
	a.toastMsg = ""
	a.show("settings/engine")
	shot("engine_stock")
	a.press(t, "en_stock") // it runs already
	if a.modal != nil {
		t.Fatal("the engine that runs was offered again")
	}

	to := func(want string) {
		t.Helper()
		before := sys.order()
		a.show("settings/engine")
		a.press(t, "en_"+want)
		if a.modal == nil || sys.order() != before {
			t.Fatalf("the switch to %s did not ask first", want)
		}
		a.render()
		shot("engine_ask_" + want)
		yes := a.modal.OnYes
		a.modal = nil
		yes()
		waitFor(t, "the switch to "+want, func() bool {
			v := a.srv.engineNow()
			return v.Running == want && !v.Switching && sys.order() != before
		})
		waitFor(t, "the message about it", func() bool { return a.srv.notices.next(true) != nil })
		a.toastMsg = ""
		a.render()
		shot("engine_done_" + want)
		for a.srv.notices.next(true) != nil {
			a.srv.notices.confirm(a.srv.notices.next(true).ID)
		}
	}
	to("open")
	a.show("settings/engine")
	shot("engine_open")
	a.show("settings/print")
	shot("options_open")
	a.srv.engine.mu.Lock()
	a.srv.engine.switching = true
	a.srv.engine.mu.Unlock()
	a.show("settings/engine")
	shot("engine_switching")
	if a.hasButton("en_open") || a.hasButton("en_stock") {
		t.Fatal("a second switch was offered during the first")
	}
	a.srv.engine.mu.Lock()
	a.srv.engine.switching = false
	a.srv.engine.mu.Unlock()
	to("stock")
}

func TestTheTextAboutTheEnginesFits(t *testing.T) {
	a, _ := touchFixture(t)
	for _, e := range engineChoices {
		for _, l := range e.about {
			if w, _ := a.canvas.MeasureTTF(FontMD, l); w > pageW/2-6-40 {
				t.Errorf("%q is %d wide", l, w)
			}
		}
	}
}

// The first open engines had no flow test and no vibration test; later ones say that they have.
func TestAnEngineIsOnlyAskedForTheTestsItHas(t *testing.T) {
	srv, eng, _ := newTestServer(t, standingBy())
	stock := filepath.Dir(srv.printerCfg)
	sys := &fakeSystem{procs: []engineProc{{PID: 1, Dir: stock}}, startOK: true, stock: stock}
	sys.install(t, srv)
	srv.settings.Update(func(s *OpenS1Settings) {
		s.AutoLevel, s.AutoFlow, s.AutoVibration = true, true, true
		s.PrintAutoLevel, s.PrintFlowCal, s.PrintVibrationCal = true, true, true
	})
	spools := map[int]jobSpool{0: {spool: spool{"PLA", [3]int{0, 187, 49}, 0.6, 220, false}, Ratio: 1}}
	plan := func(mode string) string {
		var ids []string
		for _, st := range srv.calibrationPlan(&GcodeAnalysis{BedTemp: 60}, PrintFootprint{}, spools, mode) {
			ids = append(ids, st.ID)
		}
		return strings.Join(ids, " ")
	}
	if auto, manual := plan(calAuto), plan(calManual); auto != "vibration level flow" || manual != "vibration fullbed flow_engine" {
		t.Fatalf("with Anycubic's engine: %q and %q", auto, manual)
	}
	sys.mu.Lock()
	sys.procs = []engineProc{{PID: 2, Dir: srv.openEngineDir()}}
	sys.mu.Unlock()
	engine := func(tests ...any) (string, string) {
		eng.mu.Lock()
		eng.status = map[string]any{"print_stats": map[string]any{"state": "standby"}, enginePart: map[string]any{"stage": "", "tests": tests}}
		if tests == nil {
			delete(eng.status[enginePart].(map[string]any), "tests")
		}
		eng.mu.Unlock()
		srv.engine.mu.Lock()
		srv.engine.tests = nil // as after a switch
		srv.engine.mu.Unlock()
		return plan(calAuto), plan(calManual)
	}
	if auto, manual := engine(); auto != "level" || manual != "fullbed" {
		t.Fatalf("with the first open engine: %q and %q", auto, manual)
	}
	if v := srv.engineNow(); v.CanFlow || v.CanVibration {
		t.Fatalf("the screen says that the first open engine has the tests: %+v", v)
	}
	if auto, manual := engine("flow"); auto != "level flow" || manual != "fullbed flow_engine" {
		t.Fatalf("without a vibration sensor: %q and %q", auto, manual)
	}
	if auto, manual := engine("flow", "vibration"); auto != "vibration level flow" || manual != "vibration fullbed flow_engine" {
		t.Fatalf("with the open engine that has both: %q and %q", auto, manual)
	}
	if st := srv.settings.Get(); !st.AutoFlow || !st.AutoVibration {
		t.Fatal("the switches were changed")
	}
}

// What the open engine measured goes to Anycubic's engine too, and nothing else of its file changes.
func TestVibrationValuesAreKeptForBothEngines(t *testing.T) {
	srv, _, _ := newTestServer(t, standingBy())
	stock := filepath.Dir(srv.printerCfg)
	sys := &fakeSystem{procs: []engineProc{{PID: 1, Dir: stock}}, stock: stock}
	sys.install(t, srv)
	_ = os.MkdirAll(srv.openEngineDir(), 0755)
	mutable := filepath.Join(stock, "printer_mutable.cfg")
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(srv.openEngineDir(), "printer_mutable.cfg"),
		`{"input_shaper":{"shaper_freq_x":"44.8","shaper_type_x":"mzv","shaper_freq_y":"40.2","shaper_type_y":"ei"},"probe":{"z_offset":"9.9"}}`)
	write(mutable, `{"input_shaper":{"shaper_freq_x":"60.0","damping_ratio_x":"0.1"},"probe":{"z_offset":"0.05"},"bed_mesh default":{"points":"1, 2"}}`)

	if err := srv.shareShaper(); err != nil || srv.savedConfig("input_shaper")["shaper_freq_x"] != "60.0" {
		t.Fatalf("with Anycubic's engine running its file was touched: %v", err)
	}
	sys.mu.Lock()
	sys.procs = []engineProc{{PID: 2, Dir: srv.openEngineDir()}}
	sys.mu.Unlock()
	if err := srv.shareShaper(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(mutable)
	want := `{"bed_mesh default":{"points":"1, 2"},"input_shaper":{"damping_ratio_x":"0.1","shaper_freq_x":"44.8","shaper_freq_y":"40.2","shaper_type_x":"mzv","shaper_type_y":"ei"},"probe":{"z_offset":"0.05"}}`
	if string(raw) != want {
		t.Fatalf("the file is\n%s\nnot\n%s", raw, want)
	}
	write(mutable, "not what it was")
	if err := srv.shareShaper(); err == nil {
		t.Fatal("a file that cannot be read was written over")
	}
	if raw, _ := os.ReadFile(mutable); string(raw) != "not what it was" {
		t.Fatalf("a file that cannot be read was changed to %s", raw)
	}
}
