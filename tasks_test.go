package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func setHub(srv *OpenS1Server, eng *fakeEngine, current string, present int) {
	eng.mu.Lock()
	eng.setLocked("filament_hub", "current_filament", current)
	eng.setLocked("filament_hub", "filament_present", present)
	eng.scripts = nil
	eng.mu.Unlock()
	srv.klipper.pollOnce()
}

func fourSlots(t *testing.T) (*OpenS1Server, *fakeEngine, string) {
	return newCalServer(t, [2]string{"ready", "PLA"}, [2]string{"ready", "PETG"}, [2]string{"ready", "TPU"}, [2]string{"empty", ""})
}

func runFlow(t *testing.T, url, body string) (int, string) {
	t.Helper()
	code, m := post(t, url+"/opens1/calibrate/run", body)
	b, _ := json.Marshal(m)
	return code, string(b)
}

// The user's case: four spools in the ACE, and after a restart nothing says what is in the nozzle.
func TestFlowCalibrationOfAChosenSlot(t *testing.T) {
	srv, eng, url := fourSlots(t)
	setHub(srv, eng, "", 1)
	eng.flowRuns = []float64{0.041, 0.043}

	if code, m := runFlow(t, url, `{"kind":"flow_pa"}`); code != 409 || !strings.Contains(m, "choose the filament") {
		t.Errorf("%d %s", code, m)
	}
	for slot, why := range map[int]string{2: "TPU", 3: "slot 4 is empty", 9: "no slot 10"} {
		if code, m := runFlow(t, url, fmt.Sprintf(`{"kind":"flow_pa","slot":%d}`, slot)); code != 409 || !strings.Contains(m, why) {
			t.Errorf("slot %d: %d %s", slot, code, m)
		}
	}
	if code, m := runFlow(t, url, `{"kind":"flow_pa","slot":1}`); code != 200 {
		t.Fatal(code, m)
	}
	n := waitTask(t, srv)
	if !n.OK || n.Title != "Flow calibration finished" || !strings.Contains(n.Text, "PETG from slot 2 has a pressure value of 0.042 at 240°C") {
		t.Errorf("%+v", n)
	}
	s := eng.sent()
	if !strings.Contains(s, "PA_AUTO_CALIBRATE USE_ACE=0 EXTRUDERTEMP=240 BEDTEMP=40") {
		t.Errorf("not measured at the temperature for PETG:\n%s", s)
	}
	eng.mu.Lock()
	for i, helped := range eng.assisted {
		if !helped {
			t.Errorf("measurement %d ran outside a job, so the ACE did not push the filament along", i+1)
		}
	}
	eng.mu.Unlock()
	if reToolLine.MatchString(s) {
		t.Errorf("T does nothing outside a print:\n%s", s)
	}
	if f, _ := srv.cal.filament(spool{"PETG", [3]int{255, 255, 255}, 0.6, 240, false}.key()); f.K != 0.042 {
		t.Errorf("saved %v", f.K)
	}
	st := srv.poll()
	ext, bed := st["extruder"].(map[string]any), st["heater_bed"].(map[string]any)
	if toFloat(ext["target"]) != 0 || toFloat(bed["target"]) != 0 || srv.currentSlot(st) != 1 {
		t.Errorf("heaters must be off and the filament stay in: %v %v slot %d", ext, bed, srv.currentSlot(st))
	}
	if left, _ := filepath.Glob(filepath.Join(eng.gcodeDir, "*")); len(left) != 0 {
		t.Errorf("files left behind: %v", left)
	}
	if j := srv.jobStatus(); j.Active || j.File != "" {
		t.Errorf("the small job must not look like a print: %+v", j)
	}
	if toFloat(st["gcode_move"].(map[string]any)["extrude_factor"]) != 1 {
		t.Error("the flow factor was not put back")
	}
}

// The engine may not show the flow factor the way we expect. Its place in the file will do, too.
func TestReadyWithoutTheFlowFactor(t *testing.T) {
	srv, eng, url := fourSlots(t)
	eng.flowRuns = []float64{0.03, 0.03}
	eng.mute = true
	runFlow(t, url, `{"kind":"flow_pa","slot":0}`)
	waitFor(t, "the job", func() bool { return srv.activePrintState() == "printing" })
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(eng.sent(), "PA_AUTO_CALIBRATE") {
		t.Fatal("measured before the filament was ready")
	}
	body := ownJobGcode(spool{"PLA", [3]int{255, 255, 255}, 0.6, 220, false}, flowCalBed)
	eng.mu.Lock()
	eng.setLocked("virtual_sdcard", "file_position", strings.Index(body, "G4 P1000")+100)
	eng.mu.Unlock()
	if n := waitTask(t, srv); !n.OK {
		t.Errorf("%+v", n)
	}
}

func TestFlowChoicesForBothScreens(t *testing.T) {
	srv, _, _ := fourSlots(t)
	srv.cal.setK(spool{"PETG", [3]int{255, 255, 255}, 0.6, 250, false}, 0.044, nil)
	slots, external := srv.flowChoices(srv.klipper.GetStatusSnapshot())
	if len(slots) != 4 || slots[0].Temp != 220 || !slots[0].Loaded || slots[2].Why != "Not possible" || slots[3].Why != "Empty" {
		t.Errorf("%+v", slots)
	}
	if slots[1].Temp != 250 || slots[1].K != 0.044 {
		t.Errorf("a filament keeps the temperature it was measured at: %+v", slots[1])
	}
	if len(external) != 4 || external[2].Type != "ABS" || external[2].Temp != 255 || external[2].Slot != -1 {
		t.Errorf("%+v", external)
	}
	if got := firstFlowChoice(slots); got != 0 {
		t.Errorf("the filament in the nozzle comes first, got %d", got)
	}
	slots[0].Loaded, slots[0].Why = false, "Empty"
	if got := firstFlowChoice(append(slots, external[0])); got != 1 {
		t.Errorf("then the first one that works, got %d", got)
	}
}

func TestFlowCalibrationOfTheExternalSpool(t *testing.T) {
	srv, eng, url := fourSlots(t)
	setHub(srv, eng, "0-0", 1)
	eng.flowRuns = []float64{0.030, 0.030}
	if code, m := runFlow(t, url, `{"kind":"flow_pa","slot":-1}`); code != 409 || !strings.Contains(m, "which material") {
		t.Errorf("%d %s", code, m)
	}
	if code, m := runFlow(t, url, `{"kind":"flow_pa","slot":-1,"material":"ABS"}`); code != 200 {
		t.Fatal(code, m)
	}
	waitFor(t, "the request to push the filament in", func() bool { return strings.Contains(srv.jobStatus().Stage, "Push the ABS in") })
	if s := eng.sent(); !strings.Contains(s, "UNWIND_FILAMENT ID=0 INDEX=0") || strings.Contains(s, "PA_AUTO_CALIBRATE") || !strings.Contains(s, "M104 S255") {
		t.Errorf("the ACE's filament has to come out first, with a hot nozzle:\n%s", s)
	}
	eng.mu.Lock()
	eng.setLocked("filament_hub", "filament_present", 1)
	eng.mu.Unlock()
	if n := waitTask(t, srv); !n.OK || !strings.Contains(n.Text, "ABS from the external spool has a pressure value of 0.030 at 255°C") {
		t.Errorf("%+v", n)
	}
	if s := eng.sent(); !strings.Contains(s, "G1 E40 F300") || strings.Contains(s, "SDCARD_PRINT_FILE") {
		t.Errorf("%s", s)
	}

	// What is in the toolhead and does not come from the ACE is taken as it is.
	setHub(srv, eng, "", 1)
	eng.mu.Lock()
	eng.flowRuns = []float64{0.022, 0.022}
	eng.mu.Unlock()
	if code, m := runFlow(t, url, `{"kind":"flow_pa","slot":-1,"material":"PLA","target_temp":215}`); code != 200 {
		t.Fatal(code, m)
	}
	waitTask(t, srv)
	if s := eng.sent(); strings.Contains(s, "UNWIND") || strings.Contains(s, "G1 E40") || !strings.Contains(s, "EXTRUDERTEMP=215") {
		t.Errorf("%s", s)
	}

	// A print without the ACE finds the value, whatever colour the slicer was set to.
	eng.mu.Lock()
	eng.setLocked("filament_hub", "ext_spool", 1)
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	writeGcode(t, eng, "ext.gcode", "; nozzle_diameter = 0.6\n; filament_type = PLA\n; filament_colour = #12AB34\nG9111 bedTemp=60 extruderTemp=220\nT0\nG1 X100 Y100 E1\n")
	if s := startAndWait(t, srv, eng, "ext.gcode"); strings.Contains(s, "PA_AUTO_CALIBRATE") || !strings.Contains(s, "M900 K0.02200") {
		t.Errorf("the saved value is not used:\n%s", s)
	}
}

func TestFlowCalibrationThatFailsOrIsStopped(t *testing.T) {
	srv, eng, url := fourSlots(t)
	setHub(srv, eng, "", 0)
	off := func(what string) {
		t.Helper()
		ext, _ := srv.poll()["extruder"].(map[string]any)
		if toFloat(ext["target"]) != 0 || srv.activePrintState() != "" {
			t.Errorf("%s: heater %v, engine %q", what, ext["target"], srv.activePrintState())
		}
		if left, _ := filepath.Glob(filepath.Join(eng.gcodeDir, "*")); len(left) != 0 {
			t.Errorf("%s: files left behind: %v", what, left)
		}
	}
	eng.stuck = true
	runFlow(t, url, `{"kind":"flow_pa","slot":0}`)
	waitFor(t, "the job", func() bool { return strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") })
	srv.klipper.appendGcodeLog("!! error: typ = WebRequestError, code = 10011715, message = Extruder must heat up first", "response")
	if n := waitTask(t, srv); n.OK || !strings.Contains(n.Text, "Slot 1 could not be loaded") {
		t.Errorf("%+v", n)
	}
	off("stuck")

	eng.mu.Lock()
	eng.stuck, eng.flowRuns = false, []float64{0, 0}
	eng.mu.Unlock()
	runFlow(t, url, `{"kind":"flow_pa","slot":0}`)
	if n := waitTask(t, srv); n.OK || !strings.Contains(n.Text, "nothing was saved") {
		t.Errorf("%+v", n)
	}
	off("no result")
	if len(srv.cal.list()) != 0 {
		t.Error("a failed measurement was saved")
	}

	setHub(srv, eng, "", 0)
	runFlow(t, url, `{"kind":"flow_pa","slot":-1,"material":"PLA"}`)
	waitFor(t, "the wait for filament", func() bool { return strings.Contains(srv.jobStatus().Stage, "Push the") })
	if j := srv.jobStatus(); !j.Task || !j.CanStop {
		t.Errorf("%+v", j)
	}
	if code, m := runFlow(t, url, `{"kind":"flow_pa","slot":0}`); code != 409 || !strings.Contains(m, "busy (Flow calibration)") {
		t.Errorf("%d %s", code, m)
	}
	post(t, url+"/printer/print/cancel", "")
	waitFor(t, "the stop", func() bool { return srv.prep.snapshot()["active"] != true })
	off("stopped")
	if n := srv.notices.next(false); n != nil {
		t.Errorf("whoever stops it needs no message: %+v", n)
	}
}

// Version 1.1 sent T from standby, which the engine ignores, so a filament that was not in the
// nozzle yet was never measured before a print.
func TestFlowBeforeAPrintLoadsTheSlot(t *testing.T) {
	srv, eng, _ := newCalServer(t)
	setHub(srv, eng, "", 0)
	eng.flowRuns = []float64{0.024, 0.024}
	writeGcode(t, eng, "a.gcode", plaFile)
	s := startAndWait(t, srv, eng, "a.gcode")
	if f, _ := srv.cal.filament(spool{"PLA", [3]int{255, 255, 255}, 0.6, 220, false}.key()); f.K != 0.024 {
		t.Errorf("not measured: %s\n%s", notes(srv), s)
	}
	after := s[strings.LastIndex(s, "PA_AUTO_CALIBRATE"):]
	if !strings.Contains(after, "M140 S60") || !strings.Contains(after, `FILENAME="a.gcode"`) {
		t.Errorf("the bed must stay warm for the print:\n%s", after)
	}
	if n := srv.notices.next(false); n != nil {
		t.Errorf("a print shows its own progress: %+v", n)
	}
}

func TestLoadingHeatsAndEmptiesTheToolhead(t *testing.T) {
	srv, eng, url := fourSlots(t)
	setHub(srv, eng, "", 1)
	if code, m := post(t, url+"/opens1/ace/slot", `{"action":"switch","id":0,"index":1}`); code != 200 {
		t.Fatal(code, m)
	}
	n := waitTask(t, srv)
	if !n.OK || !strings.Contains(n.Text, "PETG from slot 2 is in the nozzle") || srv.currentSlot(srv.poll()) != 1 {
		t.Errorf("%+v", n)
	}
	s := eng.sent()
	hot, out, in := strings.Index(s, "M104 S250"), strings.Index(s, "UNWIND_ALL_FILAMENT"), strings.Index(s, "FEED_FILAMENT ID=0 INDEX=1")
	if hot < 0 || out < hot || in < out || !strings.HasSuffix(s, "M104 S0") {
		t.Errorf("heat, empty, load, cool:\n%s", s)
	}
	post(t, url+"/opens1/ace/action", `{"action":"unwind","slot":1}`)
	if n := waitTask(t, srv); !n.OK || !strings.Contains(n.Text, "back in slot 2") {
		t.Errorf("%+v", n)
	}
	setHub(srv, eng, "0-0", 1)
	eng.stuck = true
	post(t, url+"/opens1/ace/action", `{"action":"feed","slot":1}`)
	if n := waitTask(t, srv); n.OK || !strings.Contains(n.Text, "by hand") {
		t.Errorf("%+v", n)
	}
	if code, _ := post(t, url+"/opens1/ace/action", `{"action":"feed","slot":3}`); code != 409 {
		t.Error("an empty slot was accepted")
	}
}

func TestEveryLongJobEndsWithAMessage(t *testing.T) {
	srv, eng, url := fourSlots(t)
	eng.mu.Lock()
	eng.setLocked("bed_mesh", "probed_matrix", []any{[]any{0.1, 0.2}, []any{0.3, 0.5}})
	eng.mu.Unlock()
	for _, c := range []struct{ path, body, title, text string }{
		{"/opens1/mesh/grid", `{"size":7,"run_now":true}`, "Bed leveling finished", "49 points measured and saved. The highest and the lowest point are 0.40 mm apart. That is good."},
		{"/opens1/mesh/grid", `{"size":9,"run_now":true}`, "Bed leveling finished", "81 points"},
		{"/opens1/mesh/adaptive", `{"home_first":true}`, "Bed leveling finished", "area of the last file"},
		{"/opens1/hms/fix", `{"action":"level_7x7"}`, "Bed leveling finished", "81 points"},
		{"/opens1/hms/fix", `{"action":"firmware_restart"}`, "Motion system restarted", "ready again"},
		{"/opens1/calibrate/run", `{"kind":"pid_nozzle"}`, "Nozzle heater tuning finished", "220°C"},
		{"/opens1/calibrate/run", `{"kind":"pid_bed","target_temp":90}`, "Bed heater tuning finished", "90°C"},
		{"/opens1/calibrate/run", `{"kind":"input_shaper"}`, "Vibration calibration finished", "X 48.2 Hz"},
		{"/opens1/calibrate/run", `{"kind":"auto_zoffset"}`, "Nozzle height measurement finished", "height"},
		{"/opens1/nozzle", `{"diameter":0.6}`, "Nozzle change finished", "0.6 mm nozzle"},
		{"/opens1/ace/action", `{"action":"unwind_all"}`, "Unloading all slots finished", "back on its spool"},
	} {
		if code, m := post(t, url+c.path, c.body); code != 200 {
			t.Fatalf("%s %s: %d %v", c.path, c.body, code, m)
		}
		if n := waitTask(t, srv); !n.OK || n.Title != c.title || !strings.Contains(n.Text, c.text) {
			t.Errorf("%s %s: %+v", c.path, c.body, n)
		}
	}
	eng.mu.Lock()
	eng.refuse = "SAVE_CONFIG"
	eng.mu.Unlock()
	post(t, url+"/opens1/mesh/grid", `{"size":7,"run_now":true}`)
	if n := waitTask(t, srv); n.OK || n.Title != "Bed leveling did not work" || !strings.Contains(strings.ToLower(n.Text), "stuck") {
		t.Errorf("%+v", n)
	}
}

func TestMessagesAboutThingsThatEndOnTheirOwn(t *testing.T) {
	srv, eng, url := fourSlots(t)
	set := func(object, key string, v any) {
		eng.mu.Lock()
		eng.setLocked(object, key, v)
		eng.mu.Unlock()
	}
	look := func() *Notice {
		srv.klipper.pollOnce()
		srv.tickJobClock()
		srv.tickNotices()
		return srv.notices.next(false)
	}
	dryer := func(status string, left float64) {
		hub := map[string]any{"id": 0, "slots": []any{}, "dryer_status": map[string]any{"status": status, "target_temp": 45.0, "remain_time": left}}
		set("filament_hub", "filament_hubs", []any{hub})
	}
	dryer("drying", 90)
	look()
	dryer("stop", 0)
	if n := look(); n != nil {
		t.Errorf("stopped by hand: %+v", n)
	}
	dryer("drying", 1)
	look()
	dryer("stop", 0)
	n := look()
	if n == nil || n.Title != "Drying finished" || !strings.Contains(n.Text, "45°C") {
		t.Fatalf("%+v", n)
	}
	// Both screens see it, and confirming in the browser removes it.
	if m := getJSON(t, url+"/opens1/state"); m["notice"] == nil {
		t.Error("the browser does not get the message")
	}
	if _, m := post(t, url+"/opens1/notice", fmt.Sprintf(`{"confirm":%d}`, n.ID)); m["notice"] != nil || srv.notices.next(true) != nil {
		t.Errorf("still there: %v", m)
	}

	if err := srv.preheat("PLA", 210, 60); err != nil {
		t.Fatal(err)
	}
	if n := look(); n == nil || n.Title != "Preheated for PLA" { // the bed of the test engine is at 60
		t.Errorf("%+v", n)
	} else {
		srv.notices.confirm(n.ID)
	}

	run := func(file, end string) *Notice {
		set("print_stats", "filename", file)
		set("print_stats", "state", "printing")
		set("print_stats", "print_duration", 11760.0)
		look()
		set("print_stats", "state", end)
		return look()
	}
	n = run("feet.gcode", "complete")
	if n == nil || n.Title != "Print finished" || n.Text != "feet is done after 3h 16m." || srv.notices.next(true) != nil {
		t.Fatalf("%+v", n)
	}
	srv.notices.confirm(n.ID)
	// As on the printer: "standby" for some seconds between the last line and "complete".
	set("print_stats", "filename", "feet.gcode")
	set("print_stats", "state", "printing")
	look()
	set("print_stats", "state", "standby")
	set("print_stats", "filename", "")
	for i := 0; i < 5; i++ {
		if n := look(); n != nil {
			t.Fatalf("too early: %+v", n)
		}
	}
	set("print_stats", "state", "complete")
	if n := look(); n == nil || n.Title != "Print finished" || !strings.HasPrefix(n.Text, "feet is done after 3h 16m") {
		t.Fatalf("%+v", n)
	} else {
		srv.notices.confirm(n.ID)
	}
	if n := look(); n != nil {
		t.Errorf("said twice: %+v", n)
	}
	if n := run("feet.gcode", "cancelled"); n != nil {
		t.Errorf("%+v", n)
	}
	if n := run(ownJobFile, "complete"); n != nil {
		t.Errorf("%+v", n)
	}
	srv.cal.update(func(d *calData) { d.Test = &FlowTest{Type: "PLA", File: "Flow test PLA.gcode"} })
	if n := run("Flow test PLA.gcode", "complete"); n == nil || n.Page != "flowtest" || srv.notices.next(true) == nil {
		t.Errorf("%+v", n)
	}
}

func TestAForgottenCalibrationJobIsEnded(t *testing.T) {
	srv, eng, _ := fourSlots(t)
	eng.mu.Lock()
	eng.setLocked("print_stats", "filename", ownJobFile)
	eng.setLocked("print_stats", "state", "printing")
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	for i := 0; i < 15; i++ {
		srv.tickNotices()
	}
	waitFor(t, "the end of the job", func() bool { srv.klipper.pollOnce(); return srv.activePrintState() == "" })
	if s := eng.sent(); strings.Index(s, "M104 S0") > strings.Index(s, "CANCEL_PRINT") {
		t.Errorf("the heater goes off first:\n%s", s)
	}
}

func TestUpdateIsAnnouncedOnce(t *testing.T) {
	srv, _, _ := fourSlots(t)
	dir := t.TempDir()
	srv.noteUpdate(dir)
	if n := srv.notices.next(true); n == nil || !strings.Contains(n.Text, OpenS1Version) {
		t.Fatalf("%+v", n)
	} else {
		srv.notices.confirm(n.ID)
	}
	srv.noteUpdate(dir)
	if n := srv.notices.next(true); n != nil {
		t.Errorf("announced again: %+v", n)
	}
}

// A value is saved for one temperature, so the calibration has to use the one the presets print with.
func TestCalibrationTemperaturesMatchThePresets(t *testing.T) {
	for _, name := range []string{"PLA", "PLA Silk", "PETG", "ABS", "ASA", "TPU"} {
		b, err := os.ReadFile(filepath.Join("profiles", "0.6_nozzle", name+" @OpenS1 0.6.json"))
		if err != nil {
			t.Fatal(err)
		}
		var p struct {
			Nozzle []string `json:"nozzle_temperature"`
			Bed    []string `json:"hot_plate_temp"`
		}
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatal(err)
		}
		nozzle, bed := usualTemps(name)
		if len(p.Nozzle) == 0 || firstFloat(p.Nozzle[0]) != nozzle || firstFloat(p.Bed[0]) != bed {
			t.Errorf("%s: preset %v/%v, calibration %v/%v", name, p.Nozzle, p.Bed, nozzle, bed)
		}
	}
	if n, b := usualTemps("ABS-GF"); n != 255 || b != 105 {
		t.Errorf("ABS-GF %v/%v", n, b)
	}
}

func TestTouchMessageWaitsForOK(t *testing.T) {
	a, _ := touchFixture(t)
	a.srv.notices.add(Notice{Title: "Bed leveling finished", Text: "49 points measured and saved.", OK: true})
	a.show("control")
	if len(a.buttons) != 2 || a.buttons[0].ID != "estop" || a.buttons[1].ID != "n_ok" {
		t.Fatalf("only OK and the emergency stop may be tapped: %+v", a.buttons)
	}
	a.toastUntil = time.Time{}
	r := a.buttons[1].Rect
	a.handleTouch(TouchEvent{X: r.X + 5, Y: r.Y + 5, Down: true})
	a.handleTouch(TouchEvent{X: r.X + 5, Y: r.Y + 5})
	a.render()
	if a.srv.notices.next(true) != nil || len(a.buttons) < 5 {
		t.Error("the message is still there")
	}
	a.srv.notices.add(Notice{Title: "Flow test finished", Text: "x", OK: true, Page: "flowtest"})
	a.render()
	for _, b := range a.buttons {
		if b.ID == "n_go" {
			b.Action()
		}
	}
	if a.tab+"/"+a.sub != "settings/flowtest" {
		t.Errorf("went to %s/%s", a.tab, a.sub)
	}
}
