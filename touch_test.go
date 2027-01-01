package main

import (
	"context"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// touchFixture is a printer with an ACE, a mesh and three files, as the real one reports them.
func touchFixture(t *testing.T) (*TouchApp, *fakeEngine) {
	st := aceStatus("0-0", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"}, [2]string{"ready", "ABS-GF"}, [2]string{"empty", ""})
	hub := st["filament_hub"].(map[string]any)["filament_hubs"].([]any)[0].(map[string]any)
	hub["temp"], hub["dryer_status"] = 27.0, map[string]any{"status": "stop"}
	for i, col := range [][]any{{0, 187, 49}, {244, 0, 49}, {33, 39, 33}, {0, 0, 0}} {
		hub["slots"].([]any)[i].(map[string]any)["color"] = col
	}
	st["extruder"] = map[string]any{"temperature": 219.6, "target": 220.0, "Nozzle_diameter": 0.6}
	st["heater_bed"] = map[string]any{"temperature": 55.1, "target": 55.0}
	st["fan"] = map[string]any{"speed": 0.5}
	st["toolhead"] = map[string]any{"position": []any{120.5, 98.0, 6.4, 0.0}}
	st["gcode_move"] = map[string]any{"speed_factor": 1.0, "homing_origin": []any{0.0, 0.0, 0.07, 0.0}}
	var mesh []any
	for r := 0; r < 5; r++ {
		var row []any
		for q := 0; q < 5; q++ {
			row = append(row, 0.35-0.17*float64(q)+0.03*float64(r))
		}
		mesh = append(mesh, row)
	}
	st["bed_mesh"] = map[string]any{"probed_matrix": mesh}
	srv, eng, _ := newPreviewServer(t, st)

	src := os.Getenv("OPENS1_SAMPLE") // optional real file, for looking at the pictures
	for i, name := range []string{"Twisted-vase_0.2mm_PLA_3h16m.gcode", "Benchy 0.28mm.gcode", "Bracket_v3_final.gcode"} {
		body := boxGcode(12 + 14*i)
		if src != "" && i == 0 {
			b, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			body = string(b)
		}
		body = "; model printing time: 3h 16m 0s\n" + body
		full := writeGcode(t, eng, name, body)
		at := time.Now().Add(-time.Duration(i) * time.Hour)
		_ = os.Chtimes(full, at, at)
	}
	for srv.preview.bakeNext(context.Background()) {
	}
	srv.cal.setK(spool{"PLA", [3]int{255, 255, 255}, 0.6, 220, false}, 0.025, nil)
	srv.cal.setFlow(spool{"PLA", [3]int{255, 255, 255}, 0.6, 220, false}, 0.96)
	srv.cal.setK(spool{"PETG", [3]int{0, 120, 220}, 0.6, 240, false}, 0.041, nil)
	a := NewTouchApp(srv, 800, 480)
	a.cacheMu.Lock()
	a.cachedIP, a.cachedLED, a.cachedFiles = "192.168.1.50", true, srv.listGcodeFiles()
	a.cacheMu.Unlock()
	t.Cleanup(func() { SetThemeMode("dark") })
	themeFile = filepath.Join(t.TempDir(), "theme.txt")
	return a, eng
}

func printing(a *TouchApp, eng *fakeEngine) {
	name := "Twisted-vase_0.2mm_PLA_3h16m.gcode"
	key := a.srv.preview.KeyFor(name)
	in, _ := a.srv.preview.Info(key)
	// The mapping written at print start says which spool colour is really used.
	full, _, _ := a.srv.safeGcodePath(name)
	_ = os.WriteFile(acmPath(full), []byte(`{"use_ams":true,"ams_box_mapping":[{"paint_index":0,"ams_index":0,"ams_color":[0,187,49]}]}`), 0644)
	setPrintState(a.srv, eng,
		map[string]any{"state": "printing", "filename": name, "print_duration": 4980.0, "filament_used": 900.0},
		map[string]any{"current_layer": float64(in.Layers) * 0.45, "file_position": 42.0, "file_size": 100.0, "remain_time": 6700.0})
}

var touchPages = []string{"home", "home/files", "home/file", "home/parts", "home/pauses", "home/queue", "home/later", "control", "control/fans", "control/speed", "control/motion",
	"control/nozzle", "control/bed", "control/preheat", "control/height", "filament", "filament/dryer", "filament/options", "filament/slot", "filament/spool", "settings",
	"settings/calibration", "settings/flowcal", "settings/flowtest", "settings/layertest", "settings/ghosttest", "settings/filaments", "settings/level", "settings/print", "settings/camera", "settings/engine", "settings/network", "settings/wifi", "settings/wifikey", "settings/wifigo", "settings/webkey", "settings/device", "settings/update", "settings/extras", "settings/screen", "settings/pin", "settings/phone", "settings/unclog", "health"}

func (a *TouchApp) show(page string) {
	a.tab, a.sub, _ = strings.Cut(page, "/")
	if (page == "home/file" || page == "home/later") && a.selected == nil {
		files, _ := a.files()
		a.selected = &files[0]
	}
	a.render()
}

func pendingTest(a *TouchApp) {
	a.srv.cal.update(func(d *calData) {
		d.Test = &FlowTest{Type: "PLA", Color: [3]int{0, 187, 49}, Nozzle: 0.6, Temp: 220, Flows: flowSteps(0, false), File: "Flow test PLA.gcode"}
		d.Layer = &LayerTest{Type: "PLA", Color: [3]int{0, 187, 49}, Nozzle: 0.6, Temp: 220, Heights: layerSteps(0, 0.2, false), File: "First layer test PLA.gcode"}
		d.Ghost = &GhostTest{Type: "PLA", Color: [3]int{0, 187, 49}, Nozzle: 0.6, Temp: 220, Accels: ghostAccels, File: "Ghosting test PLA.gcode"}
	})
}

// Every function of the previous touchscreen must still be reachable by tapping.
func TestEveryTouchFunctionIsStillThere(t *testing.T) {
	a, eng := touchFixture(t)
	var system []string
	oldSys, oldShell := systemCommand, shellCommand
	systemCommand = func(name string, args ...string) { system = append(system, name+" "+strings.Join(args, " ")) }
	shellDone := make(chan string, 8)
	shellCommand = func(s string) error { shellDone <- s; return nil }
	defer func() { systemCommand, shellCommand = oldSys, oldShell }()

	idle := func() { setPrintState(a.srv, eng, map[string]any{"state": "standby"}, nil) }
	seen := map[string]bool{}
	files := a.cachedFiles
	oldPoll := prepPollInterval
	prepPollInterval = 5 * time.Millisecond
	defer func() { prepPollInterval = oldPoll }()
	fresh := func(page string) {
		// One long job at a time, and its message covers the page until it is confirmed.
		waitFor(t, "the last job, "+a.srv.jobStatus().File+": "+a.srv.jobStatus().Stage, func() bool { return a.srv.prep.snapshot()["active"] != true })
		a.srv.notices.remove(func(Notice) bool { return true })
		if a.srv.activePrintState() == "" { // the steps count from the target
			eng.mu.Lock()
			eng.setLocked("extruder", "temperature", 219.6)
			eng.setLocked("extruder", "target", 220.0)
			eng.setLocked("heater_bed", "target", 55.0)
			eng.mu.Unlock()
			a.srv.klipper.pollOnce()
		}
		a.cacheMu.Lock()
		a.goHome = false
		a.cacheMu.Unlock()
		a.flowPick = -1
		a.cacheMu.Lock()
		a.cachedFiles = files
		a.cacheMu.Unlock()
		a.fileSource, a.selected, a.modal, a.dismissed, a.slot = "internal", &files[0], nil, "", 0
		if page == "home/queue" && len(a.srv.queue.items()) == 0 {
			if err := a.srv.queueAdd(queuedPrint{File: files[0].Path}); err != nil {
				t.Fatal(err)
			}
		}
		a.show(page)
	}
	tapAll := func(page string) {
		fresh(page)
		var ids []string
		for _, b := range a.buttons {
			ids = append(ids, b.ID)
		}
		for _, id := range ids {
			if strings.HasPrefix(id, "nav_") || id == "p_go" || id == "j_again" || id == "p_del" || id == "q_go" || id == "un_go" {
				continue
			}
			fresh(page)
			for _, b := range a.buttons {
				if b.ID != id {
					continue
				}
				seen[page+" "+id] = true
				x, y := b.Rect.X+b.Rect.W/2, b.Rect.Y+b.Rect.H/2
				a.handleTouch(TouchEvent{X: x, Y: y, Down: true})
				a.render()
				a.handleTouch(TouchEvent{X: x, Y: y})
				a.render()
				if a.modal != nil && a.modal.OnYes != nil {
					a.modal.OnYes()
					a.modal = nil
				}
				time.Sleep(10 * time.Millisecond) // let it begin
				if id == "dv_fw" {
					waitFor(t, "the restart", func() bool { return a.srv.notices.next(true) != nil })
				}
				break
			}
		}
	}
	idle()
	for _, p := range touchPages {
		tapAll(p)
	}
	fresh("home")
	idle()
	printing(a, eng)
	tapAll("home")
	setPrintState(a.srv, eng, map[string]any{"state": "paused", "filename": "Twisted-vase_0.2mm_PLA_3h16m.gcode"}, nil)
	tapAll("home")

	want := []string{
		"PAUSE", "RESUME", "M104 S210\nM140 S60", "M104 S240\nM140 S80", "TURN_OFF_HEATERS",
		"SET_GCODE_OFFSET Z_ADJUST=-0.050", "SET_GCODE_OFFSET Z_ADJUST=-0.010", "SET_GCODE_OFFSET Z_ADJUST=0.010", "SET_GCODE_OFFSET Z_ADJUST=0.050",
		"G28", "G28 X Y", "G28 Z", "M84", "SAVE_CONFIG", "BED_MESH_CALIBRATE",
		"G1 X10.00", "G1 X-10.00", "G1 Y10.00", "G1 Y-10.00", "G1 Z10.00", "G1 Z-10.00", "G1 X0.10", "G1 X1.00", "G1 X50.00",
		"FEED_FILAMENT ID=0 INDEX=0", "UNWIND_FILAMENT ID=0 INDEX=0", "UNWIND_ALL_FILAMENT", "G1 E25 F300", "G1 E-25 F300",
		"M104 S0", "M104 S210", "M104 S220", "M104 S230", "M104 S225", "M104 S215", "M104 S240", "M104 S260",
		"M140 S0", "M140 S60", "M140 S80", "M140 S100", "M140 S65", "M140 S50", "M140 S45",
		"M106 S0", "M106 S63", "M106 S127", "M106 S191", "M106 S255", "FAN=box_fan SPEED=0.50", "FAN=air_filter_fan SPEED=1.00",
		"SHAPER_CALIBRATE", "PA_AUTO_CALIBRATE", "PID_CALIBRATE HEATER=extruder", "PID_CALIBRATE HEATER=heater_bed",
	}
	// Jog steps are tapped in order, so each needs its own pass with the step selected.
	idle()
	for _, s := range []float64{0.1, 1, 10, 50} {
		a.jogStep = s
		a.show("control/motion")
		for _, b := range a.buttons {
			if strings.HasPrefix(b.ID, "m_x") || strings.HasPrefix(b.ID, "m_y") || strings.HasPrefix(b.ID, "m_z+") || strings.HasPrefix(b.ID, "m_z-") {
				b.Action()
			}
		}
	}
	a.pushLen = 25
	a.show("control/nozzle")
	for _, b := range a.buttons {
		if b.ID == "n_in" || b.ID == "n_out" {
			b.Action()
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	missing := func() (out []string) {
		sent := "\n---\n" + eng.sent() + "\n---\n"
		// These also occur inside longer scripts, so a button must send them on their own.
		for _, w := range []string{"PAUSE", "RESUME", "G28", "G28 X Y", "G28 Z", "M84", "SAVE_CONFIG", "TURN_OFF_HEATERS", "M104 S0", "M104 S210", "M104 S240", "M140 S0", "M140 S60", "M140 S80", "M106 S0"} {
			if !strings.Contains(sent, "\n---\n"+w+"\n---\n") {
				out = append(out, w+" (alone)")
			}
		}
		for _, w := range want {
			if !strings.Contains(sent, w) {
				out = append(out, w)
			}
		}
		return out
	}
	for len(missing()) > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if m := missing(); len(m) > 0 {
		t.Errorf("no button sends: %q", m)
	}
	for _, method := range []string{"emergency_stop", "gcode/firmware_restart", "filament_hub/set_config"} {
		if eng.lastParams(method) == nil && !eng.called(method) {
			t.Errorf("no button calls %s", method)
		}
	}
	for _, w := range []string{"reboot", "restore_stock.sh"} {
		if !strings.Contains(strings.Join(system, "\n"), w) {
			t.Errorf("no button runs %s", w)
		}
	}
	select {
	case s := <-shellDone:
		if !strings.Contains(s, "wpa_supplicant") {
			t.Errorf("Wi-Fi script %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Error("no button reconnects the Wi-Fi")
	}
	for _, id := range []string{"home/files f_usb", "home/files f_int", "home/files f_ref", "home/files f_next", "control c_light", "settings st_4", "settings st_5",
		"filament/dryer d_t0", "filament/dryer d_t2", "filament/options o_ref", "filament/options o_pg+", "settings/level l_ad", "settings/level l_qc", "settings/level l_n+",
		"settings/print po_3", "settings/print po_a", "settings/camera pc_0", "settings/camera pc_1", "settings/camera pc_2", "settings/network w_pw", "settings/screen sc_t1", "settings/screen sc_b-", "settings/screen sc_m+", "settings/screen sc_r1", "settings/screen sc_pin", "settings/pin kb_new1", "settings/extras x_on", "settings/extras x_off+", "settings/extras x_f1", "settings/phone ph_on", "settings/unclog un_k1", "settings st_8", "settings st_9", "settings st_10", "settings st_11", "home/later l_add", "home/later l_go", "home/later l_d1", "home/queue q_x0", "home/file p_later", "filament/spool l_0", "filament a_ext", "filament/spool l_s0", "filament/slot s_left", "home/file p_c0", "home/file p_c1", "home/file p_c2", "home/file p_0", "settings/flowtest ft_go", "settings/layertest ft_go", "settings/ghosttest ft_go", "settings/calibration cal_7", "settings/level l_cl", "settings/calibration cal_1", "settings/flowcal fc_go", "settings/flowcal fc_0", "settings/flowcal fc_t+", "settings/filaments fl_a0", "settings/filaments fl_d0", "home/parts o_mesh", "home estop", "home j_parts", "home s_gauge", "control/speed sp_ludicrous"} {
		if !seen[id] {
			t.Errorf("button %q is gone", id)
		}
	}
}

func (e *fakeEngine) called(method string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, c := range e.calls {
		if c.Method == method {
			return true
		}
	}
	return false
}

// Buttons must be large enough for a finger, inside the screen and not on top of each other.
func TestTouchTargets(t *testing.T) {
	a, eng := touchFixture(t)
	check := func(page string) {
		a.show(page)
		for i, b := range a.buttons {
			r := b.Rect
			if r.W < 40 || r.H < 40 {
				t.Errorf("%s: %q is only %d x %d", page, b.ID, r.W, r.H)
			}
			if r.X+r.W > 800 || r.Y+r.H > 480+10 || r.X < 0 {
				t.Errorf("%s: %q leaves the screen: %+v", page, b.ID, r)
			}
			for _, o := range a.buttons[i+1:] {
				cx, cy := r.X+r.W/2, r.Y+r.H/2
				if o.ID != b.ID && o.Rect.Contains(cx, cy) && !strings.HasPrefix(b.ID, "o_m") {
					t.Errorf("%s: %q covers the middle of %q", page, o.ID, b.ID)
				}
			}
		}
	}
	for _, p := range touchPages {
		check(p)
	}
	pendingTest(a)
	check("settings/flowtest")
	check("settings/layertest")
	check("settings/ghosttest")
	a.srv.prep.begin("Benchy 0.28mm.gcode")
	a.srv.prep.allowSkip(true)
	check("home")
	if !strings.Contains(fmt.Sprint(a.buttons), "j_skip") {
		t.Error("no Skip button while calibrating")
	}
	a.srv.prep.finish(nil)
	printing(a, eng)
	for _, p := range touchPages {
		check(p)
	}
}

// OPENS1_SHOTS=<folder> writes a picture of every page.
func TestTouchScreenshots(t *testing.T) {
	dir := os.Getenv("OPENS1_SHOTS")
	if dir == "" {
		t.Skip("set OPENS1_SHOTS to write pictures")
	}
	a, eng := touchFixture(t)
	n := 0
	shot := func(name string) {
		f, err := os.Create(filepath.Join(dir, fmt.Sprintf("%02d_%s.png", n, strings.ReplaceAll(name, "/", "_"))))
		if err != nil {
			t.Fatal(err)
		}
		n++
		_ = png.Encode(f, a.canvas.Img)
		f.Close()
	}
	for _, p := range touchPages {
		a.show(p)
		if p == "home/file" {
			time.Sleep(50 * time.Millisecond)
			a.show(p)
		}
		shot(p)
	}
	a.skipCal, a.calFile = true, a.selected.Path
	a.show("home/file")
	shot("file skip")
	a.srv.settings.Update(func(c *OpenS1Settings) { c.AutoCalibrate = true })
	a.skipCal = false
	a.show("home/file")
	shot("file auto")
	a.show("settings/print")
	shot("options auto")
	pendingTest(a)
	a.show("settings/flowtest")
	shot("flowtest pads")
	a.show("settings/layertest")
	shot("layertest pads")
	a.show("settings/ghosttest")
	shot("ghosttest sections")
	a.srv.prep.begin("Benchy 0.28mm.gcode")
	a.srv.prep.allowSkip(true)
	_ = a.srv.prep.setStage("Measuring flow of PLA, 2")
	a.show("home")
	shot("calibrating")
	a.srv.prep.finish(nil)
	printing(a, eng)
	a.show("home")
	shot("printing")
	a.srv.trim.live = -0.04
	a.show("control/height")
	shot("height_live")
	a.show("home")
	a.buttons[len(a.buttons)-1].Action()
	for _, b := range a.buttons {
		if b.ID == "j_stop" {
			b.Action()
		}
	}
	a.show("home")
	shot("modal")
	a.modal = nil
	setPrintState(a.srv, eng, map[string]any{"state": "complete", "filename": "Twisted-vase_0.2mm_PLA_3h16m.gcode", "print_duration": 11800.0}, nil)
	a.show("home")
	shot("finished")
	SetThemeMode("light")
	printing(a, eng)
	a.show("home")
	shot("light_printing")
	a.show("control")
	shot("light_control")
}

func TestTouchOffersToContinueAfterAPowerCut(t *testing.T) {
	a, eng := touchFixture(t)
	setPrintState(a.srv, eng, map[string]any{"state": "standby"}, nil)
	for id, want := range map[string]string{"h_resume": "SDCARD_RESUME_PRINT enable=1", "h_forget": "SDCARD_RESUME_PRINT enable=0"} {
		a.srv.resume.mu.Lock()
		a.srv.resume.settled = false
		a.srv.resume.info = &ResumeInfo{File: "Twisted-vase_0.2mm_PLA_3h16m.gcode", Progress: 0.51, Layer: 82, Layers: 160}
		a.srv.resume.mu.Unlock()
		a.modal = nil
		a.show("home")
		if dir := os.Getenv("OPENS1_SHOTS"); dir != "" {
			f, _ := os.Create(filepath.Join(dir, "resume.png"))
			_ = png.Encode(f, a.canvas.Img)
			f.Close()
		}
		for _, b := range a.buttons {
			if b.ID == id {
				b.Action()
			}
		}
		if a.modal == nil {
			t.Fatalf("%s must ask first", id)
		}
		if strings.Contains(eng.sent(), want) {
			t.Fatalf("%s acted without asking", id)
		}
		a.modal.OnYes()
		waitFor(t, want, func() bool { return strings.Contains(eng.sent(), want) && a.srv.resumeInfo() == nil })
	}
}

// The engine goes on counting the print time after the end, which used to bring the screen back.
func TestDonePutsAFinishedPrintAway(t *testing.T) {
	a, eng := touchFixture(t)
	const file = "Benchy 0.28mm.gcode"
	at := func(state string, seconds float64) {
		setPrintState(a.srv, eng, map[string]any{"state": state, "filename": file, "print_duration": seconds}, nil)
		a.srv.tickJobClock()
		a.show("home")
	}
	done := func() func() {
		for _, b := range a.buttons {
			if b.ID == "j_done" {
				return b.Action
			}
		}
		return nil
	}
	at("printing", 100)
	at("complete", 101)
	if done() == nil {
		t.Fatal("a finished print is not shown")
	}
	at("complete", 150)
	if e := a.srv.jobStatus().Elapsed; e != 101 {
		t.Errorf("print time runs on: %d", e)
	}
	done()()
	for sec := 151.0; sec < 160; sec++ {
		if at("complete", sec); done() != nil {
			t.Fatalf("back again after %.0f s", sec-150)
		}
	}
	at("printing", 5) // the same file once more
	if at("complete", 101); done() == nil {
		t.Error("the next print of the same file must be shown when it is finished")
	}
}
