package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// atOnce has everything that runs in the background done before the call returns.
func atOnce(t *testing.T) {
	t.Helper()
	old := inBackground
	inBackground = func(fn func()) { fn() }
	t.Cleanup(func() { inBackground = old })
}

func lamp(t *testing.T, on bool) {
	t.Helper()
	old := lightIsOn
	lightIsOn = func() bool { return on }
	t.Cleanup(func() { lightIsOn = old })
}

func forget(eng *fakeEngine) {
	eng.mu.Lock()
	eng.scripts, eng.calls = nil, nil
	eng.mu.Unlock()
}

func TestTheAirFilterRunsAfterAPrintThatSmells(t *testing.T) {
	atOnce(t)
	lamp(t, false)
	srv, eng, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "ABS"}))
	const slow, full, off = "FAN=air_filter_fan SPEED=0.40", "FAN=air_filter_fan SPEED=1.00", "FAN=air_filter_fan SPEED=0.00"
	at := time.Date(2027, 3, 1, 12, 0, 0, 0, time.UTC)
	tick := func(d time.Duration) string {
		forget(eng)
		at = at.Add(d)
		srv.tickExtras(at)
		return eng.sent()
	}
	run := func(kind string) {
		srv.extrasForPrint(map[int]jobSpool{0: {spool: spool{Type: kind}}})
		setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "a.gcode", "filament_used": 5.0}, nil)
	}
	stop := func() {
		setPrintState(srv, eng, map[string]any{"state": "complete", "filename": "a.gcode"}, nil)
	}
	for _, c := range []struct {
		mode, kind    string
		during, after string
	}{
		{filterOff, "ABS", "", ""},
		{filterAfter, "ABS-GF", "", full},
		{filterDuring, "ASA", slow, full},
		{filterDuring, "PLA", "", ""},
		{filterAfter, "PETG", "", ""},
	} {
		srv.settings.Update(func(s *OpenS1Settings) { s.AirFilter = c.mode })
		tick(time.Hour)
		run(c.kind)
		if got := tick(time.Second); c.during == "" && got != "" || !strings.Contains(got, c.during) {
			t.Errorf("%s, %s, printing: %q", c.mode, c.kind, got)
		}
		if got := tick(time.Second); got != "" {
			t.Errorf("%s, %s: said twice: %q", c.mode, c.kind, got)
		}
		stop()
		if got := tick(time.Second); got != "" {
			t.Errorf("%s, %s: too early, the end of the file still switches the fans off: %q", c.mode, c.kind, got)
		}
		if got := tick(6 * time.Second); c.after == "" && got != "" || !strings.Contains(got, c.after) {
			t.Errorf("%s, %s, after: %q", c.mode, c.kind, got)
		}
		want := ""
		if c.after != "" {
			want = off
		}
		if got := tick(9 * time.Minute); got != "" {
			t.Errorf("%s, %s: ended early: %q", c.mode, c.kind, got)
		}
		if got := tick(2 * time.Minute); want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%s, %s: at the end %q", c.mode, c.kind, got)
		}
		if got := tick(time.Hour); got != "" {
			t.Errorf("%s, %s: an hour later %q", c.mode, c.kind, got)
		}
	}

	// A new print while the filter still runs: it goes off, and a filter the file runs is left alone.
	srv.settings.Update(func(s *OpenS1Settings) { s.AirFilter = filterAfter })
	run("ABS")
	tick(time.Second)
	stop()
	tick(time.Second)
	if got := tick(6 * time.Second); !strings.Contains(got, full) {
		t.Fatalf("%q", got)
	}
	run("PLA")
	if got := tick(time.Second); !strings.Contains(got, off) {
		t.Errorf("the filter runs on into a print that does not need it: %q", got)
	}
}

func TestTheFilterDoesNotRunForEverAfterARestart(t *testing.T) {
	atOnce(t)
	st := aceStatus("0-0", [2]string{"ready", "ABS"})
	st[filterFan] = map[string]any{"speed": 1.0}
	srv, eng, _ := newTestServer(t, st)
	waitFor(t, "the status", func() bool { return srv.filterSpeed(srv.klipper.GetStatusSnapshot()) == 1 })
	srv.settings.Update(func(s *OpenS1Settings) { s.AirFilter = filterAfter })
	at := time.Now()
	srv.tickExtras(at)
	srv.tickExtras(at.Add(11 * time.Minute))
	if !strings.Contains(eng.sent(), "SPEED=0.00") {
		t.Errorf("%q", eng.sent())
	}
}

func TestTheLightGoesOnAndOff(t *testing.T) {
	atOnce(t)
	lamp(t, false)
	srv, eng, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	light := func() string { return fmt.Sprint(eng.lastParams("led/set_led")["S"]) }
	srv.extrasForPrint(nil)
	if eng.called("led/set_led") {
		t.Error("nobody asked for the light")
	}
	srv.settings.Update(func(s *OpenS1Settings) { s.LightOnPrint, s.LightOffMinutes = true, 15 })
	srv.extrasForPrint(nil)
	if light() != "1" {
		t.Errorf("light %s", light())
	}
	lamp(t, true)
	forget(eng)
	at := time.Now()
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "a.gcode"}, nil)
	srv.tickExtras(at)
	setPrintState(srv, eng, map[string]any{"state": "complete", "filename": "a.gcode"}, nil)
	srv.tickExtras(at.Add(time.Minute))
	srv.tickExtras(at.Add(15 * time.Minute))
	srv.extras.touched(at.Add(15 * time.Minute)) // somebody is there
	srv.tickExtras(at.Add(17 * time.Minute))
	if eng.called("led/set_led") {
		t.Error("the light went off while somebody was there")
	}
	srv.tickExtras(at.Add(31 * time.Minute))
	if light() != "0" {
		t.Errorf("light %s", light())
	}
	forget(eng)
	srv.tickExtras(at.Add(3 * time.Hour)) // somebody has switched it on again: it stays
	if eng.called("led/set_led") {
		t.Error("switched off twice")
	}
}

func TestHowWarmTheDryerMayGet(t *testing.T) {
	slots := []AceSlot{
		{Index: 0, Status: "ready", Type: "ABS"}, {Index: 1, Status: "ready", Type: "PETG"}, {Index: 2, Status: "empty", Type: "PLA"},
		{Index: 4, Status: "ready", Type: "PLA Silk"}, {Index: 5, Status: "ready", Type: "ASA"}, {Index: 8, Status: "ready", Type: ""},
	}
	for _, c := range []struct {
		used []int
		want string
	}{{[]int{0}, "map[0:55]"}, {[]int{5}, "map[1:45]"}, {[]int{0, 4}, "map[0:55 1:45]"}, {[]int{8}, "map[2:45]"}, {nil, "map[]"}, {[]int{12}, "map[]"}} {
		if got := fmt.Sprint(dryPlan(slots, c.used)); got != c.want {
			t.Errorf("%v: %s, want %s", c.used, got, c.want)
		}
	}
	if got := dryPlanText(map[int]int{1: 45, 0: 55}, 2); got != "ACE Pro 1 at 55°C, ACE Pro 2 at 45°C" {
		t.Error(got)
	}
}

// =============================================================================
// Two ACEs
// =============================================================================

func twoAces() map[string]any {
	st := aceStatus("1-1", [2]string{"ready", "PLA"}, [2]string{"empty", ""}, [2]string{"ready", "ABS"}, [2]string{"ready", "PETG"})
	fh := st["filament_hub"].(map[string]any)
	first := fh["filament_hubs"].([]any)[0].(map[string]any)
	first["dryer_status"], first["temp"] = map[string]any{"status": "stop"}, 24.0
	var slots []any
	for i, k := range []string{"TPU", "ASA", "", "PLA Silk"} {
		status := "ready"
		if k == "" {
			status = "empty"
		}
		slots = append(slots, map[string]any{"index": i, "status": status, "type": k, "color": []any{10 * i, 100, 200}})
	}
	fh["filament_hubs"] = []any{first, map[string]any{"id": 1, "temp": 31.0, "slots": slots,
		"dryer_status": map[string]any{"status": "drying", "target_temp": 45.0, "duration": 240.0, "remain_time": 200.0}}}
	return st
}

func TestTwoAces(t *testing.T) {
	srv, eng, _ := newTestServer(t, twoAces())
	waitFor(t, "the status", func() bool { return len(aceBoxes(srv.klipper.GetStatusSnapshot())) == 2 })
	st := srv.klipper.GetStatusSnapshot()
	slots, ok := aceSlots(st)
	if !ok || len(slots) != 8 || slots[5].Index != 5 || !slots[5].Loaded || slots[7].Type != "PLA Silk" {
		t.Fatalf("%+v", slots)
	}
	a := &GcodeAnalysis{Tools: []int{0, 1}, FilamentTypes: []string{"ASA", "ABS"}, FilamentColors: [][3]int{{10, 100, 200}, {255, 255, 255}}}
	if m, err := MapToolsToSlots(a, slots, nil); err != nil || m[0] != 5 || m[1] != 2 {
		t.Errorf("%v %v", m, err)
	}
	if _, err := srv.setHubConfig(map[string]any{"auto_refill": 1}); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	ids := ""
	for _, c := range eng.calls {
		if c.Method == "filament_hub/set_config" {
			ids += fmt.Sprint(c.Params["id"], " ")
		}
	}
	eng.mu.Unlock()
	if ids != "0 1 " {
		t.Errorf("told the ACEs %q", ids)
	}
	// The dryer of the second one ends: the message says which.
	srv.tickNotices()
	eng.mu.Lock()
	hub := eng.status["filament_hub"].(map[string]any)["filament_hubs"].([]any)[1].(map[string]any)
	hub["dryer_status"] = map[string]any{"status": "drying", "target_temp": 45.0, "duration": 240.0, "remain_time": 1.0}
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	srv.tickNotices()
	eng.mu.Lock()
	hub["dryer_status"] = map[string]any{"status": "stop"}
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	srv.tickNotices()
	if n := srv.notices.next(false); n == nil || !strings.Contains(n.Text, "ACE Pro 2 was dried at 45°C") {
		t.Errorf("%+v", n)
	}
}

func TestTheScreenShowsBothAces(t *testing.T) {
	a, eng := touchFixture(t)
	eng.mu.Lock()
	eng.status["filament_hub"] = twoAces()["filament_hub"]
	eng.mu.Unlock()
	a.srv.klipper.pollOnce()
	press := func(id string) {
		t.Helper()
		for _, b := range a.buttons {
			if b.ID == id {
				b.Action()
				a.render()
				return
			}
		}
		t.Fatalf("no button %q on %s", id, a.pageKey())
	}
	a.show("filament")
	press("a_b1")
	press("a_3")
	press("a_load")
	waitFor(t, "the command", func() bool { return strings.Contains(eng.sent(), "FEED_FILAMENT ID=1 INDEX=3") })
	_ = a.srv.cancelPrint()
	waitFor(t, "the end", func() bool { return a.srv.prep.snapshot()["active"] != true })
	a.cacheMu.Lock()
	a.goHome = false
	a.cacheMu.Unlock()
	a.srv.notices.remove(func(Notice) bool { return true })
	a.show("filament/dryer")
	press("d_stop")
	waitFor(t, "the dryer", func() bool { return eng.called("filament_hub/stop_drying") })
	if id := eng.lastParams("filament_hub/stop_drying")["id"]; toFloat(id) != 1 {
		t.Errorf("stopped the dryer of ACE %v", id)
	}
	a.show("filament/slot")
	if a.edit == nil || a.edit.slot != 7 {
		t.Errorf("%+v", a.edit)
	}
	for _, p := range []string{"filament", "filament/dryer", "settings/flowcal", "settings/flowtest", "settings/layertest", "settings/ghosttest"} {
		a.show(p)
		for i, b := range a.buttons {
			for _, o := range a.buttons[i+1:] {
				if o.ID != b.ID && o.Rect.Contains(b.Rect.X+b.Rect.W/2, b.Rect.Y+b.Rect.H/2) {
					t.Errorf("%s: %q covers %q", p, o.ID, b.ID)
				}
			}
		}
	}
}

// =============================================================================
// The screen rests
// =============================================================================

func TestTheScreenRestsAndWakes(t *testing.T) {
	a, _ := touchFixture(t)
	dir := filepath.Join(t.TempDir(), "backlight")
	old := backlightDir
	backlightDir = dir
	t.Cleanup(func() { backlightDir = old })
	if err := os.MkdirAll(filepath.Join(dir, "lcd"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string]string{"max_brightness": "255\n", "brightness": "255\n"} {
		if err := os.WriteFile(filepath.Join(dir, "lcd", name), []byte(v), 0644); err != nil {
			t.Fatal(err)
		}
	}
	bright := func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "lcd", "brightness"))
		return strings.TrimSpace(string(b))
	}
	a.srv.settings.Update(func(s *OpenS1Settings) { s.ScreenMinutes, s.ScreenBright = 5, 80 })
	at := time.Now()
	a.show("home/files")
	a.checkRest(at)
	if bright() != "204" {
		t.Errorf("brightness %s", bright())
	}
	a.checkRest(at.Add(4 * time.Minute))
	if a.rest.resting {
		t.Error("too early")
	}
	a.checkRest(at.Add(6 * time.Minute))
	if !a.rest.resting || bright() != "25" {
		t.Errorf("resting %v, brightness %s", a.rest.resting, bright())
	}
	// The first touch only wakes it, whatever lies under the finger.
	if !a.restTouch(TouchEvent{X: 400, Y: 200, Down: true}, at.Add(7*time.Minute)) || !a.restTouch(TouchEvent{X: 400, Y: 200}, at.Add(7*time.Minute)) {
		t.Error("the touch that woke the screen pressed a button")
	}
	if a.rest.resting || bright() != "204" || a.restTouch(TouchEvent{X: 1, Y: 1, Down: true}, at.Add(7*time.Minute)) {
		t.Errorf("it does not wake up: %+v, %s", a.rest, bright())
	}
	a.srv.settings.Update(func(s *OpenS1Settings) { s.ScreenRest = screenOff })
	a.checkRest(at.Add(20 * time.Minute))
	if bright() != "0" {
		t.Errorf("not off: %s", bright())
	}
	out := &countingScreen{}
	a.flush(out)
	if out.n != 0 || !a.stale {
		t.Error("a picture nobody sees was drawn")
	}
	a.srv.notices.add(Notice{Title: "Something", Text: "to read"})
	a.checkRest(at.Add(21 * time.Minute))
	if a.rest.resting || bright() != "204" {
		t.Error("a message does not wake the screen")
	}
	a.flush(out)
	if out.n != 1 {
		t.Error("no picture after waking up")
	}
	a.srv.settings.Update(func(s *OpenS1Settings) { s.ScreenMinutes = 0 })
	a.checkRest(at.Add(48 * time.Hour))
	if a.rest.resting {
		t.Error("it rests although it never should")
	}
}

type countingScreen struct{ n int }

func (c *countingScreen) Show(*Canvas, int, int) { c.n++ }

func TestADarkPictureWithoutALampThatCanBeSet(t *testing.T) {
	a, _ := touchFixture(t)
	old := backlightDir
	backlightDir = filepath.Join(t.TempDir(), "none")
	t.Cleanup(func() { backlightDir = old })
	sum := func() (n int) {
		for _, v := range a.canvas.Img.Pix {
			n += int(v)
		}
		return n
	}
	a.srv.settings.Update(func(s *OpenS1Settings) { s.ScreenMinutes = 5 })
	at := time.Now()
	a.checkRest(at)
	a.show("settings")
	before := sum()
	a.checkRest(at.Add(6 * time.Minute))
	a.render()
	if after := sum(); after*2 > before+4*255*800*480/8 && after >= before {
		t.Errorf("the picture is as bright as before: %d, %d", before, after)
	}
}

func TestThePINOfTheScreen(t *testing.T) {
	a, eng := touchFixture(t)
	oldUSB := usbUnlocks
	usbUnlocks = func() bool { return false }
	t.Cleanup(func() { usbUnlocks = oldUSB })
	for _, bad := range []string{"123", "12a4", "123456789"} {
		if a.srv.lock.set(bad) == nil {
			t.Errorf("%q is taken for a PIN", bad)
		}
	}
	if err := a.srv.lock.set("2580"); err != nil {
		t.Fatal(err)
	}
	if again := newScreenLock(filepath.Dir(a.srv.lock.path)); !again.on() {
		t.Error("the PIN is not kept")
	}
	raw, _ := os.ReadFile(a.srv.lock.path)
	if strings.Contains(string(raw), "2580") {
		t.Error("the PIN can be read in the file")
	}
	at := time.Now()
	printing(a, eng)
	a.show("home")
	a.checkRest(at) // the program has just started: locked at once
	a.render()
	ids := func() string {
		var out []string
		for _, b := range a.buttons {
			out = append(out, b.ID)
		}
		return strings.Join(out, " ")
	}
	if got := ids(); !a.rest.locked || !strings.Contains(got, "estop") || strings.Contains(got, "nav_") || strings.Contains(got, "j_stop") {
		t.Fatalf("locked %v, buttons %s", a.rest.locked, got)
	}
	enter := func(pin string, when time.Time) {
		for _, d := range pin {
			a.pinKey(string(d), when)
		}
		a.pinKey("OK", when)
	}
	enter("1111", at)
	if !a.rest.locked || a.rest.pinErr == "" {
		t.Error("a wrong PIN opens it")
	}
	for i := 0; i < pinTries; i++ {
		enter("1111", at)
	}
	enter("2580", at)
	if !a.rest.locked || !strings.Contains(a.rest.pinErr, "Wait") && !strings.Contains(a.rest.pinErr, "wait") {
		t.Errorf("guessing goes on without a pause: %q", a.rest.pinErr)
	}
	enter("2580", at.Add(2*time.Minute))
	a.render()
	if a.rest.locked || !strings.Contains(ids(), "nav_home") {
		t.Errorf("the right PIN does not open it: %q", a.rest.pinErr)
	}
	a.ask("Start print", "part", "", "Start", false, func() {})
	a.srv.lock.lockNow()
	a.checkRest(at.Add(2 * time.Minute))
	if !a.rest.locked || a.modal != nil {
		t.Error("lock now")
	}
	usbUnlocks = func() bool { return true }
	enter("9", at.Add(3*time.Minute))
	if a.rest.locked || a.srv.lock.on() {
		t.Error("the file on the USB drive does not take the PIN away")
	}
}

// Seen on the printer: "Open S1 is updated" lay over Pause and Stop during a whole print.
func TestGoodNewsDoesNotCoverStop(t *testing.T) {
	a, eng := touchFixture(t)
	state := func(s string) {
		eng.mu.Lock()
		eng.setLocked("print_stats", "state", s)
		eng.setLocked("print_stats", "filename", "part.gcode")
		eng.mu.Unlock()
		a.srv.klipper.pollOnce()
	}
	a.srv.notices.remove(func(Notice) bool { return true })
	state("printing")
	a.srv.notices.add(Notice{Title: "Open S1 is updated", OK: true})
	if n := a.noticeNow(); n != nil {
		t.Errorf("shown during a print: %+v", n)
	}
	a.srv.notices.add(Notice{Title: "The motion system did not restart"})
	if n := a.noticeNow(); n == nil || n.OK {
		t.Errorf("a problem has to be shown at once: %+v", n)
	} else {
		a.srv.notices.confirm(n.ID)
	}
	a.srv.tickJobClock()
	state("standby")
	a.srv.tickJobClock()
	if n := a.noticeNow(); n != nil {
		t.Errorf("shown before the engine says how the print ended: %+v", n)
	}
	state("complete")
	a.srv.tickJobClock()
	a.srv.notices.remove(func(n Notice) bool { return n.Print })
	state("standby")
	if !a.srv.prep.begin("cube.gcode") {
		t.Fatal("the preparation does not begin")
	}
	if n := a.noticeNow(); n != nil {
		t.Errorf("shown while a print is prepared: %+v", n)
	}
	a.srv.prep.finish(nil)
	if n := a.noticeNow(); n == nil || n.Title != "Open S1 is updated" {
		t.Errorf("lost after the print: %+v", n)
	}
}
