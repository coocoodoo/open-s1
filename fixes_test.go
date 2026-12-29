package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func uploadFile(t *testing.T, url, name, content string) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", name)
	_, _ = fw.Write([]byte(content))
	mw.Close()
	res, err := http.Post(url+"/server/files/upload", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func deleteFile(t *testing.T, url, name string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodDelete, url+"/server/files/gcodes/"+name, nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// "Stop" in the last moment before the file starts was confirmed, and the print ran anyway.
func TestAStopInTheLastMomentStopsThePrint(t *testing.T) {
	srv, eng, _ := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoCalibrate = false })
	writeGcode(t, eng, "part.gcode", boxGcode(4))
	beforeFileStart = func() {
		if err := srv.cancelPrint(); err != nil {
			t.Error(err)
		}
	}
	defer func() { beforeFileStart = nil }()
	err := srv.startPrintFile("part.gcode")
	if !errors.Is(err, errPrepCancelled) {
		t.Fatalf("the start answered: %v", err)
	}
	if strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") {
		t.Errorf("the print was started:\n%s", eng.sent())
	}
	if srv.prep.snapshot()["active"] == true {
		t.Error("the printer still counts as busy")
	}

	// "Stop" while the engine takes the file: the print that has just begun is cancelled.
	beforeFileStart = nil
	eng.mu.Lock()
	eng.onScript = func(script string) {
		if strings.HasPrefix(script, "SDCARD_PRINT_FILE") {
			srv.prep.requestCancel()
		}
	}
	eng.mu.Unlock()
	err = srv.startPrintFile("part.gcode")
	eng.mu.Lock()
	eng.onScript = nil
	eng.mu.Unlock()
	if !errors.Is(err, errPrepCancelled) {
		t.Fatalf("a stop while the file was taken: the start answered %v", err)
	}
	if sent := eng.sent(); !strings.Contains(sent, "SDCARD_PRINT_FILE") || !strings.HasSuffix(strings.TrimSpace(sent), "CANCEL_PRINT") {
		t.Errorf("a stop while the file was taken: the print was not cancelled:\n%s", sent)
	}
	if srv.prep.snapshot()["active"] == true {
		t.Error("the printer still counts as busy")
	}
	waitFor(t, "the end of the cancelled print", func() bool {
		srv.klipper.RefreshPrintState()
		return srv.activePrintState() == ""
	})

	// Without a stop the same file starts.
	eng.mu.Lock()
	eng.scripts = nil
	eng.mu.Unlock()
	if err := srv.startPrintFile("part.gcode"); err != nil || !strings.Contains(eng.sent(), `SDCARD_PRINT_FILE FILENAME="part.gcode"`) {
		t.Fatalf("%v\n%s", err, eng.sent())
	}
}

// A file that is being prepared or printed stays as it is.
func TestTheFileOfARunningPrintIsNotReplacedOrDeleted(t *testing.T) {
	srv, eng, url := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	path := writeGcode(t, eng, "part.gcode", "; the first\n")
	writeGcode(t, eng, "other.gcode", "; other\n")
	content := func() string { b, _ := os.ReadFile(path); return string(b) }

	for _, c := range []struct {
		what  string
		begin func()
		end   func()
	}{
		{"being prepared", func() { srv.prep.begin("part.gcode") }, func() { srv.prep.finish(nil) }},
		{"being printed", func() { setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "part.gcode"}, nil) },
			func() { setPrintState(srv, eng, map[string]any{"state": "complete", "filename": "part.gcode"}, nil) }},
	} {
		c.begin()
		if code, body := uploadFile(t, url, "part.gcode", "; the second\n"); code != http.StatusConflict || !strings.Contains(body, c.what) || content() != "; the first\n" {
			t.Errorf("%s: upload answered %d %s, the file says %q", c.what, code, body, content())
		}
		if code := deleteFile(t, url, "part.gcode"); code != http.StatusConflict || content() == "" {
			t.Errorf("%s: delete answered %d", c.what, code)
		}
		// Other files are free.
		if code, body := uploadFile(t, url, "new.gcode", "; new\n"); code != 200 && code != 201 {
			t.Errorf("%s: another file was refused: %d %s", c.what, code, body)
		}
		if code := deleteFile(t, url, "new.gcode"); code != 200 {
			t.Errorf("%s: another file could not be deleted: %d", c.what, code)
		}
		c.end()
	}
	left, _ := filepath.Glob(filepath.Join(eng.gcodeDir, ".upload_*"))
	if len(left) != 0 {
		t.Errorf("refused uploads stay behind: %v", left)
	}
	if code, body := uploadFile(t, url, "part.gcode", "; the second\n"); (code != 200 && code != 201) || content() != "; the second\n" {
		t.Errorf("after the print: %d %s", code, body)
	}
	if code := deleteFile(t, url, "part.gcode"); code != 200 {
		t.Errorf("after the print: delete answered %d", code)
	}
}

// A quote ends the name in the command for the engine, a semicolon starts a comment.
func TestFileNamesThatTheEngineCannotTake(t *testing.T) {
	srv, eng, url := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	if code, body := uploadFile(t, url, `5" bracket;v2.gcode`, boxGcode(2)); code != 200 && code != 201 {
		t.Fatalf("%d %s", code, body)
	}
	if _, err := os.Stat(filepath.Join(eng.gcodeDir, "5_ bracket_v2.gcode")); err != nil {
		names, _ := os.ReadDir(eng.gcodeDir)
		t.Fatalf("saved as %v", names)
	}
	// One that got in by another way, a stick for example, is not started.
	writeGcode(t, eng, "a;b.gcode", boxGcode(2))
	if err := srv.startPrintFile("a;b.gcode"); err == nil || !strings.Contains(err.Error(), "Rename") {
		t.Errorf("started: %v", err)
	}
	if strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") {
		t.Errorf("sent:\n%s", eng.sent())
	}
	if srv.prep.snapshot()["active"] == true {
		t.Error("busy after a refused start")
	}

	// And nothing starts while an interrupted print is being continued.
	writeGcode(t, eng, "part.gcode", boxGcode(2))
	srv.resume.mu.Lock()
	srv.resume.running = true
	srv.resume.mu.Unlock()
	if err := srv.startPrintFile("part.gcode"); err == nil || !strings.Contains(err.Error(), "continued") {
		t.Errorf("started during a resume: %v", err)
	}
}

// A test print that did not start leaves nothing to judge.
func TestATestPrintThatDoesNotStartIsForgotten(t *testing.T) {
	srv, eng, _ := newCalServer(t)
	srv.preview = NewPreviewService(srv, t.TempDir())
	srv.cal.update(func(d *calData) {
		d.Test = &FlowTest{Type: "PLA", File: "Flow test PLA.gcode"}
		d.Layer = &LayerTest{Type: "PLA", File: "First layer test PLA.gcode"}
		d.Ghost = &GhostTest{Type: "PLA", File: "Ghosting test PLA.gcode"}
	})
	for _, f := range []string{"Flow test PLA.gcode", "First layer test PLA.gcode", "Ghosting test PLA.gcode"} {
		writeGcode(t, eng, f, boxGcode(2))
	}
	srv.resume.mu.Lock()
	srv.resume.running = true // nothing starts now
	srv.resume.mu.Unlock()
	if err := srv.startTestPrint("Flow test PLA.gcode", PrintOptions{}); err == nil {
		t.Fatal("started")
	}
	if srv.flowTest() != nil || srv.layerTest() == nil || srv.ghostTest() == nil {
		t.Errorf("after the flow test did not start: %v %v %v", srv.flowTest(), srv.layerTest(), srv.ghostTest())
	}
	_ = srv.startTestPrint("First layer test PLA.gcode", PrintOptions{})
	_ = srv.startTestPrint("Ghosting test PLA.gcode", PrintOptions{})
	if srv.layerTest() != nil || srv.ghostTest() != nil {
		t.Errorf("after the others did not start: %v %v", srv.layerTest(), srv.ghostTest())
	}
}

// Cleaning the nozzle puts the bed map aside. After a skip or a stop it comes back.
func TestTheBedMapComesBackAfterASkip(t *testing.T) {
	srv, eng, _ := newTestServer(t, map[string]any{"print_stats": map[string]any{"state": "standby"},
		"bed_mesh": map[string]any{"probed_matrix": []any{}, "profiles": map[string]any{}}})
	waitFor(t, "the engine", func() bool { return srv.klipper.IsConnected() })
	load := func() int { return strings.Count(eng.sent(), "BED_MESH_PROFILE LOAD=default") }

	srv.restoreBedMap()
	if load() != 0 {
		t.Fatal("loaded a map that is not saved")
	}
	eng.mu.Lock()
	eng.setLocked("bed_mesh", "profiles", map[string]any{"default": map[string]any{"points": []any{}}})
	eng.mu.Unlock()
	srv.restoreBedMap()
	if load() != 1 {
		t.Fatalf("the saved map was loaded %d times", load())
	}
	eng.mu.Lock()
	eng.setLocked("bed_mesh", "probed_matrix", []any{[]any{0.0, 0.1}, []any{0.0, 0.1}})
	eng.mu.Unlock()
	srv.restoreBedMap()
	if load() != 1 {
		t.Error("loaded over a map that is in use")
	}
}

func TestTheWipeTemperatureGoesInFrontOfAComment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.gcode")
	read := func() string { b, _ := os.ReadFile(path); return string(b) }
	_ = os.WriteFile(path, []byte("; head\nG9111 bedTemp=60 extruderTemp=220 ; start\nG1 X1\n"), 0644)
	if changed, err := setWipeTemp(path, 140); err != nil || !changed || read() != "; head\nG9111 bedTemp=60 extruderTemp=220 wipeTemp=140 ; start\nG1 X1\n" {
		t.Fatalf("%v %v:\n%s", changed, err, read())
	}
	if changed, err := setWipeTemp(path, 150); err != nil || !changed || read() != "; head\nG9111 bedTemp=60 extruderTemp=220 wipeTemp=150 ; start\nG1 X1\n" {
		t.Fatalf("the second time %v %v:\n%s", changed, err, read())
	}
	// A file that an earlier version changed behind the comment.
	_ = os.WriteFile(path, []byte("G9111 bedTemp=60 ; start wipeTemp=140\nG1 X1\n"), 0644)
	if _, err := setWipeTemp(path, 150); err != nil || read() != "G9111 bedTemp=60 wipeTemp=150 ; start wipeTemp=140\nG1 X1\n" {
		t.Fatalf("%v:\n%s", err, read())
	}
}

func TestHalfDoneFilesAreClearedAwayAtTheStart(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "sub"), 0755)
	gone := []string{".upload_123.tmp", ".prepare_9.tmp", "part.gcode.tmp", "sub/.prepare_1.tmp", "sub/deep.gcode.tmp"}
	stay := []string{"part.gcode", "sub/deep.gcode", "notes.tmp", "part.gcode.acm"}
	for _, n := range append(append([]string{}, gone...), stay...) {
		_ = os.WriteFile(filepath.Join(dir, filepath.FromSlash(n)), []byte("x"), 0644)
	}
	removeStaleUploads(dir)
	for _, n := range gone {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(n))); err == nil {
			t.Errorf("%s is still there", n)
		}
	}
	for _, n := range stay {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(n))); err != nil {
			t.Errorf("%s is gone", n)
		}
	}
}

// Saving waits for the flash. Whoever changed a setting must not wait with it: on the printer
// that is the touchscreen.
func TestSavingDoesNotHoldUpTheOneWhoChangedSomething(t *testing.T) {
	saveInBackground = true
	defer func() { saveInBackground = false }()
	dir := t.TempDir()
	st := NewSettingsStore(dir)
	st.Update(func(s *OpenS1Settings) { s.MeshGridSize = 5 })
	flushSaves(5 * time.Second)
	path := filepath.Join(dir, "settings.json")
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	} else {
		t.Fatalf("the first save did not arrive: %v", err)
	}

	busy := saveLock(path) // the flash is busy with something else
	busy.Lock()
	began := time.Now()
	for n := 6; n <= 9; n++ {
		st.Update(func(s *OpenS1Settings) { s.MeshGridSize = n })
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("four changes waited %s for the flash", took)
	}
	if got := st.Get().MeshGridSize; got != 9 {
		t.Errorf("in memory: %d", got)
	}
	if got := NewSettingsStore(dir).Get().MeshGridSize; got != 5 {
		t.Errorf("saved while the flash was busy: %d", got)
	}
	busy.Unlock()
	flushSaves(5 * time.Second)
	if got := NewSettingsStore(dir).Get().MeshGridSize; got != 9 {
		t.Errorf("saved in the end: %d", got)
	}

	// The same for the calibration values and the counters.
	cal := NewCalMemory(dir)
	cal.update(func(d *calData) { d.Presses = 7 })
	flushSaves(5 * time.Second)
	var back calData
	if !loadSaved(filepath.Join(dir, "calibration.json"), &back) || back.Presses != 7 {
		t.Errorf("calibration values: %+v", back)
	}
}

func TestTwoSavesAtOnceLeaveAWholeFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			b, _ := json.Marshal(map[string]any{"n": i, "pad": strings.Repeat("x", (i*37)%4000)})
			if err := writeFileAtomic(path, b); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	b, _ := os.ReadFile(path)
	if !json.Valid(b) {
		t.Errorf("the file cannot be read any more: %.60q ... %.30q", b, b[max(0, len(b)-30):])
	}
}

func TestADamagedFileIsNotThrownAwayWithoutAWord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	type saved struct {
		A int    `json:"a"`
		B string `json:"b"`
	}
	bad := func() bool { _, err := os.Stat(path + ".bad"); return err == nil }

	var v saved
	if loadSaved(path, &v) || bad() {
		t.Fatal("a file that is not there")
	}
	// What two saves at once left behind: a whole file with the end of a longer one after it.
	_ = os.WriteFile(path, []byte(`{"a":7,"b":"x"}"}`), 0644)
	if v = (saved{}); !loadSaved(path, &v) || v.A != 7 || v.B != "x" || bad() {
		t.Errorf("rubbish at the end: %+v", v)
	}
	// One value of another kind: the rest counts.
	_ = os.WriteFile(path, []byte(`{"a":"seven","b":"x"}`), 0644)
	if v = (saved{}); !loadSaved(path, &v) || v.B != "x" || bad() {
		t.Errorf("another kind of value: %+v", v)
	}
	// Half a file: the defaults, and the file is kept for whoever wants to look.
	_ = os.WriteFile(path, []byte(`{"a":7,"b":`), 0644)
	if v = (saved{}); loadSaved(path, &v) || !bad() {
		t.Errorf("half a file was read: %+v", v)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("the damaged file is still in the way")
	}

	// The real settings: a damaged file gives the defaults, and the next save works.
	st := NewSettingsStore(dir)
	st.Update(func(s *OpenS1Settings) { s.MeshGridSize = 9 })
	b, _ := os.ReadFile(path)
	_ = os.WriteFile(path, append(b, []byte(`  "x": 1}`)...), 0644)
	if got := NewSettingsStore(dir).Get().MeshGridSize; got != 9 {
		t.Errorf("settings with rubbish at the end: grid %d", got)
	}
}

// A printer without a clock battery starts in the past; its files then have times in the future.
func TestAFileFromTheFutureIsReadOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "printer.cfg")
	_ = os.WriteFile(path, []byte("[extruder]\nnozzle_diameter: 0.6\n"), 0644)
	later := time.Now().Add(48 * time.Hour)
	_ = os.Chtimes(path, later, later)
	reads := func() int {
		smallFiles.mu.Lock()
		defer smallFiles.mu.Unlock()
		return smallFiles.reads
	}
	n := reads()
	for i := 0; i < 10; i++ {
		if cfgSection(path, "extruder")["nozzle_diameter"] != "0.6" {
			t.Fatal("not read")
		}
	}
	if got := reads() - n; got != 1 {
		t.Errorf("read %d times", got)
	}
	_ = os.WriteFile(path, []byte("[extruder]\nnozzle_diameter: 0.4\n"), 0644)
	if cfgSection(path, "extruder")["nozzle_diameter"] != "0.4" {
		t.Error("a change is not seen")
	}
}

// Taps that piled up while the screen was busy: the first counts, the rest was aimed at a
// picture that is gone.
func TestPiledUpTapsDoNotAllFire(t *testing.T) {
	a, _ := touchFixture(t)
	a.tab, a.sub = "settings", "level"
	out := &bandScreen{}
	a.flush(out)
	r := buttonAt(t, a, "l_qc")
	was := a.srv.settings.Get().QuickBedCheck
	touches := make(chan TouchEvent, 8)
	for i := 0; i < 2; i++ {
		touches <- TouchEvent{X: r.X + r.W/2, Y: r.Y + r.H/2, Down: true}
		touches <- TouchEvent{X: r.X + r.W/2, Y: r.Y + r.H/2, Down: false}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.loop(ctx, out, touches, make(chan time.Time)); close(done) }()
	waitFor(t, "the taps", func() bool { return len(touches) == 0 })
	if _, ok := a.picture(2 * time.Second); !ok {
		t.Fatal("the screen does not answer")
	}
	cancel()
	<-done
	if a.srv.settings.Get().QuickBedCheck == was {
		t.Error("two taps that had piled up switched it on and off again")
	}

	// One at a time they all count.
	for i := 0; i < 2; i++ {
		a.handleTouch(TouchEvent{X: r.X + r.W/2, Y: r.Y + r.H/2, Down: true})
		if !a.handleTouch(TouchEvent{X: r.X + r.W/2, Y: r.Y + r.H/2, Down: false}) {
			t.Fatal("a tap on a button did nothing")
		}
		a.render()
	}
	if a.srv.settings.Get().QuickBedCheck == was {
		t.Error(fmt.Sprint("two taps, one after the other: ", a.srv.settings.Get().QuickBedCheck))
	}
}

// A fault of the program in the middle of a job: the printer is free again, the heaters go off,
// and the user is told. Before, Open S1 ended on the spot.
func TestAFaultInAJobLeavesThePrinterUsable(t *testing.T) {
	srv, eng, _ := fourSlots(t)
	srv.dataDir = t.TempDir()
	var nothing map[string]int
	if err := srv.runTask("Leveling the bed", "Measuring", true, func() (string, error) {
		nothing["x"] = 1 // a fault
		return "done", nil
	}); err != nil {
		t.Fatal(err)
	}
	n := waitTask(t, srv)
	if n.OK || n.Title != "Leveling the bed did not work" || !strings.Contains(n.Text, "heaters are switched off") {
		t.Errorf("the message: %+v", n)
	}
	if srv.prep.snapshot()["active"] == true {
		t.Error("the printer still counts as busy")
	}
	waitFor(t, "the heaters", func() bool { return strings.Contains(eng.sent(), "M104 S0\nM140 S0") })
	b, _ := os.ReadFile(filepath.Join(srv.dataDir, freezeFile))
	if !strings.Contains(string(b), "a fault in Leveling the bed") || !strings.Contains(string(b), "goroutine ") {
		t.Errorf("the report:\n%.200s", b)
	}
	// The next job runs.
	if err := srv.runTask("Leveling the bed", "Measuring", true, func() (string, error) { return "done", nil }); err != nil {
		t.Fatal(err)
	}
	if n := waitTask(t, srv); !n.OK {
		t.Errorf("the job after it: %+v", n)
	}
}

// A jog that the printer refuses must not leave it in relative mode.
func TestARefusedMoveSwitchesBack(t *testing.T) {
	srv, eng, url := fourSlots(t)
	eng.mu.Lock()
	eng.refuse = "G1 X10.00 F6000"
	eng.mu.Unlock()
	if code, _ := post(t, url+"/printer/gcode/script", `{"script":"G91\nG1 X10.00 F6000\nG90"}`); code == 200 {
		t.Fatal("a refused move was reported as done")
	}
	eng.mu.Lock()
	last := eng.scripts[len(eng.scripts)-1]
	eng.refuse = "G1 E5 F300"
	eng.mu.Unlock()
	if last != "G90" {
		t.Errorf("after the refused move came %q", last)
	}
	_, _ = post(t, url+"/printer/gcode/script", `{"script":"SAVE_GCODE_STATE NAME=opens1_ui\nM83\nG1 E5 F300\nRESTORE_GCODE_STATE NAME=opens1_ui"}`)
	eng.mu.Lock()
	last, n := eng.scripts[len(eng.scripts)-1], len(eng.scripts)
	eng.refuse = ""
	eng.mu.Unlock()
	if last != "RESTORE_GCODE_STATE NAME=opens1_ui" {
		t.Errorf("after the refused extrusion came %q", last)
	}
	// A move that works is not followed by anything.
	if code, m := post(t, url+"/printer/gcode/script", `{"script":"G91\nG1 X1.00 F6000\nG90"}`); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	eng.mu.Lock()
	more := len(eng.scripts) - n
	eng.mu.Unlock()
	if more != 1 {
		t.Errorf("%d scripts for one move", more)
	}
	for script, want := range map[string]string{"G90\nG1 X1": "", "G28": "", "G91\nG1 Z1": "", "g91\ng1 z1\n g90 ": "g90"} {
		if got := undoLines(script); got != want {
			t.Errorf("%q: %q", script, got)
		}
	}
	_ = srv
}

// Heaters that were forgotten are switched off after a while. Never during a job.
func TestForgottenHeatersAreSwitchedOff(t *testing.T) {
	srv, eng, url := fourSlots(t)
	heat := func(nozzle, bed float64) {
		eng.mu.Lock()
		eng.setLocked("extruder", "target", nozzle)
		eng.setLocked("heater_bed", "target", bed)
		eng.mu.Unlock()
		srv.klipper.pollOnce()
	}
	off := func() int { return strings.Count(eng.sent(), "M104 S0\nM140 S0") }
	if got := srv.settings.Get().IdleHeatMinutes; got != 60 {
		t.Fatalf("the time is %d minutes", got)
	}
	t0 := time.Now()
	at := func(minutes float64) time.Time { return t0.Add(time.Duration(minutes * float64(time.Minute))) }

	heat(0, 0)
	srv.tickIdleHeat(at(0))
	srv.tickIdleHeat(at(500))
	if off() != 0 {
		t.Fatal("cold heaters were switched off")
	}
	heat(0, 100) // a bed that is preheated for ABS
	srv.tickIdleHeat(at(500))
	srv.tickIdleHeat(at(559))
	if off() != 0 {
		t.Fatal("too early")
	}
	// Another temperature: somebody is there, the time starts anew.
	heat(260, 100)
	srv.tickIdleHeat(at(559.5))
	srv.tickIdleHeat(at(600))
	if off() != 0 {
		t.Fatal("the time did not start anew with a new temperature")
	}
	// A print in between: never, however long it takes; and afterwards the time starts anew.
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "a.gcode"}, nil)
	srv.tickIdleHeat(at(900))
	setPrintState(srv, eng, map[string]any{"state": "paused", "filename": "a.gcode"}, nil)
	srv.tickIdleHeat(at(1500))
	setPrintState(srv, eng, map[string]any{"state": "complete", "filename": "a.gcode"}, nil)
	srv.prep.begin("Leveling the bed")
	srv.tickIdleHeat(at(1600))
	srv.prep.finish(nil)
	srv.tickIdleHeat(at(1601))
	srv.tickIdleHeat(at(1660))
	if off() != 0 {
		t.Fatalf("switched off during or right after a job:\n%s", eng.sent())
	}
	srv.everySecond(at(1661.5)) // as the printer does it, with everything else that runs each second
	if off() != 1 {
		t.Fatalf("switched off %d times after an hour", off())
	}
	n := srv.notices.next(false)
	if n == nil || !n.OK || !strings.Contains(n.Text, "60 minutes") {
		t.Errorf("the message: %+v", n)
	}
	srv.tickIdleHeat(at(1662)) // the engine has not said "off" yet
	srv.tickIdleHeat(at(1663))
	if off() != 1 {
		t.Error("switched off again a second later")
	}

	// "Never", from the page, and a time that is out of range.
	if code, m := post(t, url+"/opens1/settings", `{"idle_heat_minutes":0}`); code != 200 || srv.settings.Get().IdleHeatMinutes != 0 {
		t.Fatalf("%d %v", code, m)
	}
	srv.tickIdleHeat(at(3000))
	srv.tickIdleHeat(at(9000))
	if off() != 1 {
		t.Error("switched off although the time is set to never")
	}
	_, _ = post(t, url+"/opens1/settings", `{"idle_heat_minutes":100000}`)
	if got := srv.settings.Get().IdleHeatMinutes; got != 240 {
		t.Errorf("a time of 100000 minutes was taken as %d", got)
	}

	// One minute is said as one minute. Seen on the printer on 2026-12-28: "They were on for 1 minutes".
	srv.notices.remove(func(Notice) bool { return true })
	srv.settings.Update(func(c *OpenS1Settings) { c.IdleHeatMinutes = 1 })
	heat(0, 60)
	srv.tickIdleHeat(at(9100))
	srv.tickIdleHeat(at(9101.5))
	if n := srv.notices.next(false); off() != 2 || n == nil || !strings.Contains(n.Text, "They were on for 1 minute without a print") {
		t.Errorf("after one minute, switched off %d times: %+v", off(), n)
	}
}

// The touchscreen sets the time on the preheat page.
func TestTheHeaterTimeIsSetOnThePreheatPage(t *testing.T) {
	a, _ := touchFixture(t)
	a.show("control/preheat")
	tap := func(id string) {
		t.Helper()
		r := buttonAt(t, a, id)
		a.handleTouch(TouchEvent{X: r.X + r.W/2, Y: r.Y + r.H/2, Down: true})
		a.handleTouch(TouchEvent{X: r.X + r.W/2, Y: r.Y + r.H/2, Down: false})
		a.show("control/preheat")
	}
	var seen []int
	for i := 0; i < 4; i++ {
		tap("ph_idle+")
		seen = append(seen, a.srv.settings.Get().IdleHeatMinutes)
	}
	for i := 0; i < 6; i++ {
		tap("ph_idle-")
		seen = append(seen, a.srv.settings.Get().IdleHeatMinutes)
	}
	if got := fmt.Sprint(seen); got != "[120 240 240 240 120 60 30 0 0 0]" {
		t.Errorf("the steps: %s", got)
	}
	buttonAt(t, a, "ph_off") // still there
}

// Open S1 starts anew, after an update for example, while the last print is still on the screen.
// The engine has gone on counting since the print ended; the time shown is the one it took.
func TestTheTimeOfAFinishedPrintIsRightAfterAStart(t *testing.T) {
	srv, eng, _ := fourSlots(t)
	done := map[string]any{"state": "complete", "filename": "cube.gcode", "print_duration": 5230.0}
	srv.history = NewHistoryService(srv, t.TempDir())
	srv.history.mu.Lock()
	srv.history.jobs = []HistoryJob{
		{ID: "2", File: "other.gcode", Status: "completed", Printed: 77},
		{ID: "1", File: "cube.gcode", Status: "completed", Printed: 1021},
		{ID: "0", File: "cube.gcode", Status: "completed", Printed: 5},
	}
	srv.history.mu.Unlock()
	setPrintState(srv, eng, done, nil)
	srv.tickJobClock()
	if got := srv.jobStatus().Elapsed; got != 1021 {
		t.Errorf("the print took %d s on the screen, 1021 s in the list", got)
	}
	done["print_duration"] = 5300.0 // the engine counts on
	setPrintState(srv, eng, done, nil)
	srv.tickJobClock()
	if got := srv.jobStatus().Elapsed; got != 1021 {
		t.Errorf("a second later: %d s", got)
	}

	// A print that is not in the list: what the engine says is all there is.
	srv2, eng2, _ := fourSlots(t)
	setPrintState(srv2, eng2, done, nil)
	srv2.tickJobClock()
	if got := srv2.jobStatus().Elapsed; got != 5300 {
		t.Errorf("without an entry in the list: %d s", got)
	}

	// A print that ends while Open S1 runs takes the engine's time at that moment, as before.
	srv3, eng3, _ := fourSlots(t)
	srv3.history = NewHistoryService(srv3, t.TempDir())
	srv3.history.mu.Lock()
	srv3.history.jobs = []HistoryJob{{ID: "1", File: "cube.gcode", Status: "completed", Printed: 1021}}
	srv3.history.mu.Unlock()
	setPrintState(srv3, eng3, map[string]any{"state": "printing", "filename": "cube.gcode", "print_duration": 300.0}, nil)
	srv3.tickJobClock()
	setPrintState(srv3, eng3, map[string]any{"state": "complete", "filename": "cube.gcode", "print_duration": 640.0}, nil)
	srv3.tickJobClock()
	if got := srv3.jobStatus().Elapsed; got != 640 {
		t.Errorf("a print that has just ended: %d s", got)
	}
}

// Commands typed without a space, and probing, must not get through while a print runs.
func TestCommandsWithoutASpaceAreBlockedToo(t *testing.T) {
	for cmd, want := range map[string][2]string{ // what is blocked while printing, and while paused
		"G1X10":                    {"G1", ""},
		"g1x10 f600":               {"G1", ""},
		"G0Z5":                     {"G0", ""},
		"G28X":                     {"G28", "G28"},
		"G28":                      {"G28", "G28"},
		"M84X":                     {"M84", "M84"},
		"PROBE":                    {"PROBE", "PROBE"},
		"PROBE_ACCURACY SAMPLES=5": {"PROBE_ACCURACY", "PROBE_ACCURACY"},
		"PROBE_CALIBRATE":          {"PROBE_CALIBRATE", "PROBE_CALIBRATE"},
		"BED_MESH_CLEAR":           {"BED_MESH_CLEAR", "BED_MESH_CLEAR"},
		"T1":                       {"T1", ""},
		"M104 S215":                {"", ""}, // tuning stays possible
		"M104S215":                 {"", ""},
		"M220 S90":                 {"", ""},
		"M106 S128\nG1X5":          {"G1", ""},
		"G10":                      {"", ""}, // not G1
		"G100":                     {"", ""},
		"M1840":                    {"", ""}, // not M18 or M84
		"; G28 in a comment":       {"", ""},
	} {
		if got := unsafeCommand(cmd, false); got != want[0] {
			t.Errorf("while printing, %q: blocked %q, want %q", cmd, got, want[0])
		}
		if got := unsafeCommand(cmd, true); got != want[1] {
			t.Errorf("while paused, %q: blocked %q, want %q", cmd, got, want[1])
		}
	}
	// Through the console of the web page, while a print runs.
	srv, eng, url := fourSlots(t)
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "a.gcode"}, nil)
	if code, m := post(t, url+"/printer/gcode/script", `{"script":"G1X10"}`); code == 200 || strings.Contains(eng.sent(), "G1X10") {
		t.Errorf("G1X10 went to the printer while printing: %d %v", code, m)
	}
}

// At the end of a print the heaters are switched off before anything that the printer can refuse.
func TestTheHeatersGoOffBeforeTheHeadMovesAway(t *testing.T) {
	bed, nozzle, first := -1, -1, -1
	for i, l := range nativeEndSequence {
		switch {
		case l == "M140 S0":
			bed = i
		case l == "M104 S0":
			nozzle = i
		case first < 0 && (l == "G91" || strings.HasPrefix(l, "G1 X") || strings.HasPrefix(l, "G1 Y") || strings.HasPrefix(l, "G1 Z")):
			first = i
		}
	}
	if bed < 0 || nozzle < 0 || first < 0 || bed > first || nozzle > first {
		t.Errorf("bed off at %d, nozzle off at %d, the first move at %d:\n%s", bed, nozzle, first, strings.Join(nativeEndSequence, "\n"))
	}
	if nativeEndSequence[2] != "G1 E-2 F3000" || nativeEndSequence[len(nativeEndSequence)-1] != "M84" {
		t.Error("the filament is pulled back first and the motors are released last")
	}
}

// A test print sets its own acceleration. When it ends, however it ends, the limits are as before.
func TestTheLimitsComeBackAfterATestPrint(t *testing.T) {
	srv, eng, _ := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoCalibrate = false })
	limits := func(accel, decel, corner float64) {
		eng.mu.Lock()
		eng.setLocked("toolhead", "max_accel", accel)
		eng.setLocked("toolhead", "max_accel_to_decel", decel)
		eng.setLocked("toolhead", "square_corner_velocity", corner)
		eng.mu.Unlock()
		srv.klipper.pollOnce()
	}
	back := func() int {
		return strings.Count(eng.sent(), "SET_VELOCITY_LIMIT ACCEL=20000 ACCEL_TO_DECEL=10000 SQUARE_CORNER_VELOCITY=15")
	}
	writeGcode(t, eng, "test.gcode", boxGcode(4))
	writeGcode(t, eng, "part.gcode", boxGcode(4))

	limits(20000, 10000, 15)
	if err := srv.startTestPrint("test.gcode", PrintOptions{}); err != nil {
		t.Fatal(err)
	}
	limits(3000, 1500, 9)                            // what the test sets
	srv.printEnded("complete", "part.gcode", "", 60) // another file: nothing
	if back() != 0 {
		t.Fatal("the limits were set at the end of another print")
	}
	srv.printEnded("cancelled", "test.gcode", "", 60)
	if back() != 1 {
		t.Fatalf("after a cancelled test the limits were put back %d times:\n%s", back(), eng.sent())
	}
	srv.printEnded("cancelled", "test.gcode", "", 60)
	if back() != 1 {
		t.Error("put back twice")
	}

	// A test whose end was missed, and a second test after it: what counts is how it was before the first.
	limits(20000, 10000, 15)
	if err := srv.startTestPrint("test.gcode", PrintOptions{}); err != nil {
		t.Fatal(err)
	}
	limits(8000, 4000, 9)
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	if err := srv.startTestPrint("test.gcode", PrintOptions{}); err != nil {
		t.Fatal(err)
	}
	srv.printEnded("complete", "test.gcode", "", 60)
	if back() != 2 || strings.Contains(eng.sent(), "ACCEL=8000") {
		t.Errorf("after two tests in a row: put back %d times\n%s", back(), eng.sent())
	}

	// An ordinary print is left alone, and an engine that does not tell its limits gets no command.
	if err := srv.startPrintFile("part.gcode"); err != nil {
		t.Fatal(err)
	}
	srv.printEnded("complete", "part.gcode", "", 60)
	limits(0, 0, 0)
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	if err := srv.startTestPrint("test.gcode", PrintOptions{}); err != nil {
		t.Fatal(err)
	}
	srv.printEnded("complete", "test.gcode", "", 60)
	if back() != 2 || strings.Count(eng.sent(), "SET_VELOCITY_LIMIT") != 2 {
		t.Errorf("limits were set without knowing them:\n%s", eng.sent())
	}
}
