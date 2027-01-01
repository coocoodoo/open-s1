package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAPauseInTheFileIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "magnet.gcode")
	text := "M0 ; wait for a button\r\nG9111 bedTemp=60 extruderTemp=220\r\nT0\r\nG1 X10 Y10 E2 F600\r\nPAUSE\r\nG1 X20 Y10 E2\r\nM600 ; other colour\r\nG1 X30 Y10 E2\r\n"
	if err := os.WriteFile(path, []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
	a, err := AnalyzeGcode(path, defaultSDWhitelist)
	if err != nil {
		t.Fatal(err)
	}
	if a.Pauses != 2 || len(a.Ignored) != 0 {
		t.Fatalf("%d pauses, ignored %v", a.Pauses, a.Ignored)
	}
	notes, err := PrepareGcode(path, a, false)
	if err != nil || !strings.Contains(strings.Join(notes, " "), "twice") {
		t.Fatalf("%v %v", notes, err)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "PAUSE\r") || strings.Contains(string(b), "M600") || strings.Count(string(b), pauseMark) != 2 || !strings.Contains(string(b), "M0 ;") {
		t.Fatalf("%s", b)
	}
	again, err := AnalyzeGcode(path, defaultSDWhitelist)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.pauseMarks) != 2 || again.Pauses != 2 || len(again.pauseLines) != 0 {
		t.Fatalf("read again: %+v", again)
	}
	for _, at := range again.pauseMarks {
		if !strings.HasSuffix(strings.TrimSpace(string(b[:at])), pauseMark) || !strings.HasPrefix(string(b[at:]), "M400\n"+pauseWaitLine) {
			t.Errorf("the mark is not at %d", at)
		}
	}
	if notes, err := PrepareGcode(path, again, false); err != nil || len(notes) != 0 {
		t.Errorf("a prepared file is changed again: %v %v", notes, err)
	}
}

// layerNow has the engine report a layer.
func layerNow(srv *OpenS1Server, eng *fakeEngine, state string, layer int, pos int) {
	setPrintState(srv, eng, map[string]any{"state": state, "filename": "tower.gcode"},
		map[string]any{"current_layer": layer, "total_layer": 40, "file_position": pos, "file_size": 10000})
}

func TestThePauseBeforeALayer(t *testing.T) {
	old := closeLook
	closeLook = 10 * time.Millisecond
	defer func() { closeLook = old }()
	srv, eng, ts := newTestServer(t, standingBy())
	if code, _ := post(t, ts.URL+"/opens1/pause_at", `{"layers":[5]}`); code != 409 {
		t.Error("a pause without a print")
	}
	srv.pauses.begin("tower.gcode", []int{12, 5, 5, 1}, []int64{8000}, false)
	layerNow(srv, eng, "printing", 3, 100)
	for body, ok := range map[string]bool{`{"layers":[41]}`: false, `{"layers":[3]}`: false, `{"layers":[5,12,20]}`: true} {
		if code, m := post(t, ts.URL+"/opens1/pause_at", body); (code == 200) != ok {
			t.Errorf("%s: %d %v", body, code, m)
		}
	}
	if j := srv.jobStatus(); fmt.Sprint(j.PauseAt) != "[5 12 20]" {
		t.Errorf("the screens show %v", j.PauseAt)
	}
	srv.tickPauses()
	if strings.Contains(eng.sent(), "PAUSE") {
		t.Fatal("too early")
	}
	layerNow(srv, eng, "printing", 4, 200)
	srv.tickPauses() // looks closely from here on
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(eng.sent(), "PAUSE") {
		t.Fatal("one layer too early")
	}
	eng.mu.Lock()
	eng.setLocked("virtual_sdcard", "current_layer", 5)
	eng.mu.Unlock()
	waitFor(t, "the pause", func() bool { return strings.Contains(eng.sent(), "PAUSE") })
	layerNow(srv, eng, "paused", 5, 300)
	if j := srv.jobStatus(); !strings.Contains(j.Why, "layer 5") || fmt.Sprint(j.PauseAt) != "[12 20]" {
		t.Errorf("the screens show %q %v", j.Why, j.PauseAt)
	}
	waitFor(t, "the close look to end", func() bool { srv.pauses.mu.Lock(); defer srv.pauses.mu.Unlock(); return !srv.pauses.near })

	// Open S1 starts anew in the pause.
	srv.pauses = newPausePlan(filepath.Dir(srv.pauses.path))
	layerNow(srv, eng, "printing", 5, 400)
	srv.tickPauses()
	if n := strings.Count(eng.sent(), "PAUSE"); n != 1 {
		t.Errorf("paused %d times for one layer", n)
	}
	layerNow(srv, eng, "printing", 9, 8100) // the mark of the file
	srv.tickPauses()
	waitFor(t, "the pause of the file", func() bool { return strings.Count(eng.sent(), "PAUSE") == 2 })

	layerNow(srv, eng, "complete", 40, 10000)
	srv.tickPauses()
	if _, layers := srv.pauses.list(); len(layers) != 0 {
		t.Error("the next print inherits the pauses")
	}
}

func TestTheOpenEnginePausesByItself(t *testing.T) {
	srv, eng, _ := newTestServer(t, map[string]any{"print_stats": map[string]any{"state": "standby"},
		"filament_hub": map[string]any{"features": []any{"pause_at"}}, "virtual_sdcard": map[string]any{}})
	srv.pauses.begin("tower.gcode", []int{5, 12}, []int64{50}, false)
	layerNow(srv, eng, "printing", 2, 100)
	srv.tickPauses()
	asked := func() (n int, last string) {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, c := range eng.calls {
			if c.Method == "s1/pause_at" {
				n++
				last = fmt.Sprint(c.Params["layers"])
			}
		}
		return
	}
	waitFor(t, "the engine to be told", func() bool { n, last := asked(); return n == 1 && last == "[5 12]" })
	eng.mu.Lock()
	eng.setLocked("virtual_sdcard", "pause_layers", []any{5, 12})
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	srv.tickPauses()
	time.Sleep(30 * time.Millisecond)
	if n, _ := asked(); n != 1 {
		t.Error("told again although it knows")
	}
	setPrintState(srv, eng, map[string]any{"state": "paused", "filename": "tower.gcode"},
		map[string]any{"current_layer": 5, "total_layer": 40, "file_position": 300, "file_size": 10000, "pause_layers": []any{12}})
	srv.tickPauses()
	if j := srv.jobStatus(); !strings.Contains(j.Why, "before layer 5") || fmt.Sprint(j.PauseAt) != "[12]" {
		t.Errorf("the screens show %q %v", j.Why, j.PauseAt)
	}
	if strings.Contains(eng.sent(), "PAUSE") {
		t.Error("Open S1 paused what the engine pauses by itself")
	}
}
