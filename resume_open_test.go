package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// putRecord leaves what the open engine leaves behind when the power goes in a print.
func putRecord(t *testing.T, srv *OpenS1Server, name string, size int64) {
	t.Helper()
	old := openRecordPath
	openRecordPath = filepath.Join(t.TempDir(), "open_s1_resume.json")
	t.Cleanup(func() { openRecordPath = old })
	for path, v := range map[string]any{
		openRecordJob(): map[string]any{"version": 1, "id": 77, "path": "/useremain/app/gk/gcodes/" + name, "size": size},
		openRecordPath:  map[string]any{"id": 77, "position": size / 2, "layer": 12, "layers": 40, "total": 900, "paused": 100, "init": 200},
	} {
		b, _ := json.Marshal(v)
		if err := os.WriteFile(path, b, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func askAboutResume(t *testing.T, srv *OpenS1Server) *ResumeInfo {
	t.Helper()
	srv.resume.mu.Lock()
	srv.resume.settled, srv.resume.asked, srv.resume.info = false, time.Time{}, nil
	srv.resume.mu.Unlock()
	srv.tickResume()
	for i := 0; i < 100; i++ {
		if r := srv.resumeInfo(); r != nil {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}

func TestAPrintOfTheOpenEngineGoesOnAfterAPowerCut(t *testing.T) {
	srv, eng, ts := newTestServer(t, standingBy())
	sys := &fakeSystem{startOK: true, stock: filepath.Dir(srv.printerCfg)}
	sys.install(t, srv)
	sys.mu.Lock()
	sys.watchdog() // after the power is back it is always the stock engine
	sys.mu.Unlock()
	putOpenEngine(t, ts.URL)
	file := filepath.Join(srv.gcodeDir, "vase.gcode")
	if err := os.WriteFile(file, []byte(strings.Repeat("G1 X1\n", 100)), 0644); err != nil {
		t.Fatal(err)
	}

	putRecord(t, srv, "vase.gcode", 599)
	if r := askAboutResume(t, srv); r != nil {
		t.Fatalf("the file has another size than on record, and it was offered: %+v", r)
	}
	putRecord(t, srv, "gone.gcode", 600)
	if r := askAboutResume(t, srv); r != nil {
		t.Fatalf("the file is gone, and it was offered: %+v", r)
	}
	putRecord(t, srv, "vase.gcode", 600)
	r := askAboutResume(t, srv)
	if r == nil || r.Engine != "open" || r.File != "vase.gcode" || r.Layer != 12 || r.Layers != 40 || r.Elapsed != 600 || r.Progress != 0.5 {
		t.Fatalf("offered: %+v", r)
	}
	if err := srv.answerResume(true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the command", func() bool { return strings.Contains(eng.sent(), "SDCARD_RESUME_PRINT enable=1") })
	if srv.whichEngine() != "open" {
		t.Error("the stock engine was asked to continue a print it knows nothing of")
	}
	if srv.resuming() || srv.resumeInfo() != nil {
		t.Error("the question is still open")
	}
}

func TestTheRecordOfTheOpenEngineIsForgotten(t *testing.T) {
	srv, eng, _ := newTestServer(t, standingBy())
	sys := &fakeSystem{stock: filepath.Dir(srv.printerCfg)}
	sys.install(t, srv)
	sys.mu.Lock()
	sys.watchdog()
	sys.mu.Unlock()
	if err := os.WriteFile(filepath.Join(srv.gcodeDir, "vase.gcode"), []byte(strings.Repeat("G1 X1\n", 100)), 0644); err != nil {
		t.Fatal(err)
	}
	putRecord(t, srv, "vase.gcode", 600)
	if askAboutResume(t, srv) == nil {
		t.Fatal("nothing was offered")
	}
	if err := srv.answerResume(false); err != nil {
		t.Fatal(err)
	}
	if fileExists(openRecordPath) || fileExists(openRecordJob()) || srv.resumeInfo() != nil {
		t.Error("discarded, and it is still there")
	}
	if strings.Contains(eng.sent(), "SDCARD_RESUME_PRINT") {
		t.Error("the stock engine was asked about a record that is not its own")
	}

	// Another print moves the bed: the height on record is no longer true.
	putRecord(t, srv, "vase.gcode", 600)
	if askAboutResume(t, srv) == nil {
		t.Fatal("nothing was offered")
	}
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "other.gcode"}, nil)
	srv.tickResume()
	waitFor(t, "the record to go", func() bool { return !fileExists(openRecordPath) })
}

func TestWithoutTheOpenEngineItsPrintCannotGoOn(t *testing.T) {
	srv, eng, ts := newTestServer(t, standingBy())
	sys := &fakeSystem{startOK: false, stock: filepath.Dir(srv.printerCfg)}
	sys.install(t, srv)
	sys.mu.Lock()
	sys.watchdog()
	sys.mu.Unlock()
	putOpenEngine(t, ts.URL)
	if err := os.WriteFile(filepath.Join(srv.gcodeDir, "vase.gcode"), []byte(strings.Repeat("G1 X1\n", 100)), 0644); err != nil {
		t.Fatal(err)
	}
	putRecord(t, srv, "vase.gcode", 600)
	if askAboutResume(t, srv) == nil {
		t.Fatal("nothing was offered")
	}
	if err := srv.answerResume(true); err == nil || !strings.Contains(err.Error(), "open engine") {
		t.Errorf("the user is told: %v", err)
	}
	if strings.Contains(eng.sent(), "SDCARD_RESUME_PRINT") {
		t.Error("the stock engine was asked to continue it")
	}
	if srv.resuming() || srv.resumeInfo() == nil || !fileExists(openRecordPath) {
		t.Error("the print can no longer be tried again")
	}
}

func TestTheEngineIsToldTheHubSettings(t *testing.T) {
	st := aceStatus("", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"})
	hub := st["filament_hub"].(map[string]any)
	hub["auto_refill"] = 0
	srv, eng, _ := newTestServer(t, st)
	sys := &fakeSystem{stock: filepath.Dir(srv.printerCfg)}
	sys.install(t, srv)
	runs := func(dir string) {
		sys.mu.Lock()
		sys.procs = []engineProc{{PID: 7, Dir: dir}}
		sys.mu.Unlock()
	}
	told := func() (out []map[string]any) {
		srv.hubTold.mu.Lock()
		srv.hubTold.last = time.Time{}
		srv.hubTold.mu.Unlock()
		eng.mu.Lock()
		eng.calls = nil
		eng.mu.Unlock()
		srv.klipper.pollOnce()
		srv.tellHub()
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, c := range eng.calls {
			if c.Method == "filament_hub/set_config" {
				out = append(out, c.Params)
			}
		}
		return out
	}
	set := func(key string, v any) {
		eng.mu.Lock()
		eng.setLocked("filament_hub", key, v)
		eng.mu.Unlock()
	}

	runs(filepath.Dir(srv.printerCfg))
	got := told()
	if len(got) != 1 || toFloat(got[0]["auto_refill"]) != 1 {
		t.Fatalf("the switch shows on, the engine says off, and it was told %v", got)
	}
	if _, there := got[0]["stuck_detect"]; there {
		t.Error("the stock engine was told about a setting it does not have")
	}
	for i := 0; i < 5; i++ {
		got = told()
	}
	if len(got) != 0 {
		t.Error("an engine that does not take it is told again and again")
	}
	set("auto_refill", 1)
	if got = told(); len(got) != 0 {
		t.Errorf("the engine has it, and was told %v", got)
	}

	// The open engine, which has the other switch as well.
	runs(srv.openEngineDir())
	set("stuck_detect", 1)
	set("features", []any{"park", "refill", "stuck"})
	srv.settings.Update(func(c *OpenS1Settings) { c.AceClogDetect = false })
	if got = told(); len(got) != 1 || got[0]["stuck_detect"] == nil || toFloat(got[0]["stuck_detect"]) != 0 {
		t.Errorf("told %v", got)
	}
	setPrintState(srv, eng, map[string]any{"state": "printing"}, nil)
	if got = told(); len(got) != 0 {
		t.Error("the engine was told in the middle of a print")
	}
	if !engineLooksAfter(srv.klipper.GetStatusSnapshot(), "stuck") || engineLooksAfter(srv.klipper.GetStatusSnapshot(), "tea") {
		t.Error("the list of what the engine looks after is not read")
	}
}

// The touchscreen said 1.0 and the engine flushed 1.3: seen on a real printer.
func TestThePurgeAmountIsTheOneOfTheEngine(t *testing.T) {
	srv, eng, _ := newTestServer(t, aceStatus("", [2]string{"ready", "PLA"}))
	sys := &fakeSystem{stock: filepath.Dir(srv.printerCfg)}
	sys.install(t, srv)
	sys.mu.Lock()
	sys.procs = []engineProc{{PID: 7, Dir: filepath.Dir(srv.printerCfg)}}
	sys.mu.Unlock()
	if err := os.WriteFile(srv.printerCfg, []byte("[filament_hub]\nflush_multiplier: 1.30 # stock\n"), 0644); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	eng.flush = 1.3
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	tell := func() {
		srv.hubTold.mu.Lock()
		srv.hubTold.purgeAsked = time.Time{}
		srv.hubTold.mu.Unlock()
		srv.tellHub()
	}
	flushes := func() float64 { eng.mu.Lock(); defer eng.mu.Unlock(); return eng.flush }

	tell()
	if got := srv.settings.Get().AceFlushMultiplier; got != 1.3 || flushes() != 1.3 {
		t.Fatalf("the screens show %v, the engine flushes %v", got, flushes())
	}
	// Changed by anybody, such as a backup that was put back.
	srv.settings.Update(func(c *OpenS1Settings) { c.AceFlushMultiplier = 0.8 })
	tell()
	b, _ := os.ReadFile(srv.printerCfg)
	if flushes() != 0.8 || !strings.Contains(string(b), "flush_multiplier: 0.80 # stock") {
		t.Errorf("the engine flushes %v, and its next start reads %q", flushes(), b)
	}
	if err := srv.setPurge(1.1); err != nil || flushes() != 1.1 {
		t.Errorf("%v, the engine flushes %v", err, flushes())
	}
}
