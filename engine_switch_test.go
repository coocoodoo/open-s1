package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// armProgram is the least that passes for a program for the printer's processor.
func armProgram() []byte {
	b := make([]byte, 64)
	copy(b, []byte{0x7f, 'E', 'L', 'F', 1, 1})
	b[18] = 40
	return b
}

func standingBy() map[string]any {
	return map[string]any{"print_stats": map[string]any{"state": "standby"}}
}

// fakeSystem stands in for the processes of the printer: which engines run, the watchdog, the start
// of the open engine.
type fakeSystem struct {
	mu      sync.Mutex
	procs   []engineProc
	steps   []string
	startOK bool
	stock   string // the stock engine's folder: the watchdog starts it there when no engine runs
	held    bool   // the watchdog is held
	// What the open engine does once it is started: "" runs on, "dies" ends by itself.
	openDoes string
	resetErr error
}

// watchdog does what the printer's watchdog does: with no engine running, and not held, it starts
// the stock engine. Called with the lock taken.
func (f *fakeSystem) watchdog() {
	if f.stock != "" && !f.held && len(f.procs) == 0 {
		f.procs = []engineProc{{PID: 100 + len(f.steps), Dir: f.stock}}
	}
}

func (f *fakeSystem) install(t *testing.T, srv *OpenS1Server) {
	t.Helper()
	oldProcs, oldHold, oldStart, oldKill, oldReset := engineProcs, holdWatchdog, startOpenEngine, killEngine, resetChips
	oldWait, oldPoll, oldAnswer := openEngineStart, prepPollInterval, engineAnswer
	t.Cleanup(func() {
		engineProcs, holdWatchdog, startOpenEngine, killEngine, resetChips = oldProcs, oldHold, oldStart, oldKill, oldReset
		openEngineStart, prepPollInterval, engineAnswer = oldWait, oldPoll, oldAnswer
	})
	resetChips = func(dir string, limit time.Duration) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.steps = append(f.steps, "reset")
		if len(f.procs) > 0 {
			t.Errorf("the chips were restarted while an engine ran: %v", f.procs)
		}
		if !f.held {
			t.Errorf("the chips were restarted while the watchdog was free to start an engine")
		}
		return f.resetErr
	}
	openEngineStart, prepPollInterval, engineAnswer = 3*time.Second, 5*time.Millisecond, 60*time.Millisecond
	note := func(step string) {
		f.steps = append(f.steps, step)
	}
	engineProcs = func() []engineProc {
		f.mu.Lock()
		defer f.mu.Unlock()
		return append([]engineProc(nil), f.procs...)
	}
	holdWatchdog = func() (func(), error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		note("hold")
		f.held = true
		return func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			note("release")
			f.held = false
			f.watchdog()
		}, nil
	}
	killEngine = func() error {
		f.mu.Lock()
		defer f.mu.Unlock()
		note("end")
		f.procs = nil
		f.watchdog()
		return nil
	}
	startOpenEngine = func(dir, socket string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		note("start")
		if !f.startOK {
			return errors.New("exec format error")
		}
		if f.openDoes != "dies" {
			f.procs = []engineProc{{PID: 2, Dir: dir}}
		}
		return nil
	}
}

func (f *fakeSystem) order() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.steps, " ")
}

func postEngine(t *testing.T, url string, body []byte) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(url, "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func engineState(t *testing.T, url string) map[string]any {
	t.Helper()
	resp, err := http.Get(url + "/opens1/engine/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func putOpenEngine(t *testing.T, url string) {
	t.Helper()
	for _, name := range []string{"gklib", "libc_helper.so"} {
		if code, out := postEngine(t, url+"/opens1/engine/file?name="+name, armProgram()); code != http.StatusOK {
			t.Fatalf("%s was refused: %d %v", name, code, out)
		}
	}
}

func TestOpenEngineFilesAreChecked(t *testing.T) {
	srv, _, ts := newTestServer(t, standingBy())
	sys := &fakeSystem{procs: []engineProc{{PID: 1, Dir: "/userdata/app/gk"}}}
	sys.install(t, srv)

	if code, _ := postEngine(t, ts.URL+"/opens1/engine/file?name=gklib", []byte("#!/bin/sh\nrm -rf /\n")); code != http.StatusBadRequest {
		t.Fatalf("a script was taken as the engine: %d", code)
	}
	if code, _ := postEngine(t, ts.URL+"/opens1/engine/file?name=watchdog.sh", armProgram()); code != http.StatusBadRequest {
		t.Fatalf("a file that is not part of the engine was taken: %d", code)
	}
	if code, _ := postEngine(t, ts.URL+"/opens1/engine/file?name=../opens1-daemon", armProgram()); code != http.StatusBadRequest {
		t.Fatalf("a path out of the engine folder was taken: %d", code)
	}
	if st := engineState(t, ts.URL); st["installed"] != false || st["running"] != "stock" {
		t.Fatalf("status before the files are there: %v", st)
	}
	putOpenEngine(t, ts.URL)
	if code, out := postEngine(t, ts.URL+"/opens1/engine/file?name=VERSION", []byte("02d4164+open-s1 2026-12-29\n")); code != http.StatusOK {
		t.Fatalf("the version note was refused: %d %v", code, out)
	}
	st := engineState(t, ts.URL)
	if st["installed"] != true || st["version"] != "02d4164+open-s1 2026-12-29" {
		t.Fatalf("status with the files there: %v", st)
	}
	if info, err := os.Stat(filepath.Join(srv.openEngineDir(), "gklib")); err != nil || info.Size() != 64 {
		t.Fatalf("the engine file is not where it belongs: %v", err)
	}
}

func TestSwitchToTheOpenEngineAndBack(t *testing.T) {
	srv, _, ts := newTestServer(t, standingBy())
	stock := filepath.Dir(srv.printerCfg)
	sys := &fakeSystem{procs: []engineProc{{PID: 1, Dir: stock}}, startOK: true, stock: stock}
	sys.install(t, srv)
	_ = os.WriteFile(filepath.Join(stock, "printer_mutable.cfg"), []byte(`{"probe":{"z_offset":"0.05"}}`), 0644)

	if code, _ := postEngine(t, ts.URL+"/opens1/engine/use?engine=open", nil); code != http.StatusBadRequest {
		t.Fatalf("a switch without the engine's files was accepted: %d", code)
	}
	putOpenEngine(t, ts.URL)
	if code, out := postEngine(t, ts.URL+"/opens1/engine/use?engine=open", nil); code != http.StatusAccepted {
		t.Fatalf("the switch was refused: %d %v", code, out)
	}
	waitFor(t, "the switch to end", func() bool { return engineState(t, ts.URL)["switching"] == false })
	st := engineState(t, ts.URL)
	if st["running"] != "open" || st["last_error"] != "" {
		t.Fatalf("after the switch: %v", st)
	}
	// The watchdog is held before the stock engine ends and let go once the open one is started.
	if got := sys.order(); got != "hold end start release" {
		t.Fatalf("order of the switch: %q", got)
	}
	for _, name := range []string{"printer.cfg", "printer_mutable.cfg"} {
		if !fileExists(filepath.Join(srv.openEngineDir(), name)) {
			t.Fatalf("the open engine did not get its own copy of %s", name)
		}
	}
	// Its files cannot be replaced while it runs.
	if code, _ := postEngine(t, ts.URL+"/opens1/engine/file?name=gklib", armProgram()); code != http.StatusBadRequest {
		t.Fatalf("the running engine's file was replaced: %d", code)
	}

	// Back: the open engine is ended, and what comes back (the watchdog's doing) is the stock one.
	if code, out := postEngine(t, ts.URL+"/opens1/engine/use?engine=stock", nil); code != http.StatusAccepted {
		t.Fatalf("the way back was refused: %d %v", code, out)
	}
	waitFor(t, "the way back to end", func() bool {
		st := engineState(t, ts.URL)
		return st["switching"] == false && st["running"] == "stock"
	})
	// The chips are restarted while no engine runs and the watchdog is held (the stand-in checks
	// both), and only then the stock engine starts.
	if got := sys.order(); !strings.HasPrefix(got, "hold end start release hold end reset release") {
		t.Fatalf("order of the way back: %q", got)
	}
	if st := engineState(t, ts.URL); st["last_error"] != "" {
		t.Fatalf("the way back reported: %v", st)
	}
}

func TestAnOpenEngineThatDiesAtItsStartLeavesTheStockEngineClean(t *testing.T) {
	srv, _, ts := newTestServer(t, standingBy())
	stock := filepath.Dir(srv.printerCfg)
	sys := &fakeSystem{procs: []engineProc{{PID: 1, Dir: stock}}, startOK: true, stock: stock, openDoes: "dies"}
	sys.install(t, srv)
	putOpenEngine(t, ts.URL)

	if code, out := postEngine(t, ts.URL+"/opens1/engine/use?engine=open", nil); code != http.StatusAccepted {
		t.Fatalf("the switch was refused: %d %v", code, out)
	}
	waitFor(t, "the switch to end", func() bool { return engineState(t, ts.URL)["switching"] == false })
	st := engineState(t, ts.URL)
	msg, _ := st["last_error"].(string)
	if !strings.Contains(msg, "ended while it started") || !strings.Contains(msg, "the stock engine runs again") || st["running"] != "stock" {
		t.Fatalf("after an open engine that died at its start: %v", st)
	}
	// It may have set up the chips before it died: they are restarted before the stock engine stays.
	if got := sys.order(); !strings.HasPrefix(got, "hold end start release hold end reset release") {
		t.Fatalf("order: %q", got)
	}
}

func TestNoSwitchInTheMomentWithoutAnEngine(t *testing.T) {
	srv, _, ts := newTestServer(t, standingBy())
	sys := &fakeSystem{startOK: true}
	sys.install(t, srv)
	putOpenEngine(t, ts.URL)

	if code, out := postEngine(t, ts.URL+"/opens1/engine/use?engine=open", nil); code != http.StatusAccepted {
		t.Fatalf("the switch was refused: %d %v", code, out)
	}
	waitFor(t, "the switch to end", func() bool { return engineState(t, ts.URL)["switching"] == false })
	st := engineState(t, ts.URL)
	if msg, _ := st["last_error"].(string); !strings.Contains(msg, "no engine is running") {
		t.Fatalf("a switch while the watchdog is about to start the stock engine: %v", st)
	}
	if got := sys.order(); got != "" {
		t.Fatalf("something was done: %q", got)
	}
}

func TestTheSettingsForTheOpenEngineCanBeReadOnly(t *testing.T) {
	srv, _, ts := newTestServer(t, standingBy())
	folder := filepath.Dir(srv.printerCfg)
	saved := `{"probe":{"z_offset":"0.05"}}`
	_ = os.WriteFile(filepath.Join(folder, "printer_mutable.cfg"), []byte(saved), 0644)
	_ = os.WriteFile(filepath.Join(folder, "secret.txt"), []byte("not a settings file"), 0644)
	get := func(query string) (int, string) {
		t.Helper()
		resp, err := http.Get(ts.URL + "/opens1/engine/settings" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp.StatusCode, buf.String()
	}

	code, list := get("")
	if code != http.StatusOK || !strings.Contains(list, `"printer.cfg"`) || !strings.Contains(list, `"printer_mutable.cfg"`) {
		t.Fatalf("the list of settings files: %d %s", code, list)
	}
	if strings.Contains(list, "secret.txt") {
		t.Fatalf("a file that is no settings file is listed: %s", list)
	}
	if code, text := get("?name=printer_mutable.cfg"); code != http.StatusOK || text != saved {
		t.Fatalf("the saved values were not given as they are: %d %q", code, text)
	}
	for _, name := range []string{"secret.txt", "../printer.cfg", "..%2Fprinter.cfg", "nothing.cfg"} {
		if code, text := get("?name=" + name); code == http.StatusOK {
			t.Fatalf("%s was given out: %q", name, text)
		}
	}
	if code, _ := postEngine(t, ts.URL+"/opens1/engine/settings?name=printer.cfg", []byte("[printer]\n")); code != http.StatusMethodNotAllowed {
		t.Fatalf("the settings route took a write: %d", code)
	}
}

func TestAFailedStartLetsTheWatchdogGoOn(t *testing.T) {
	srv, _, ts := newTestServer(t, standingBy())
	stock := filepath.Dir(srv.printerCfg)
	sys := &fakeSystem{procs: []engineProc{{PID: 1, Dir: stock}}, stock: stock}
	sys.install(t, srv)
	putOpenEngine(t, ts.URL)

	if code, out := postEngine(t, ts.URL+"/opens1/engine/use?engine=open", nil); code != http.StatusAccepted {
		t.Fatalf("the switch was refused: %d %v", code, out)
	}
	waitFor(t, "the switch to end", func() bool { return engineState(t, ts.URL)["switching"] == false })
	st := engineState(t, ts.URL)
	if msg, _ := st["last_error"].(string); !strings.Contains(msg, "did not start") {
		t.Fatalf("the failed start was not reported: %v", st)
	}
	if st["running"] != "stock" {
		t.Fatalf("the stock engine is not back after the failed start: %v", st)
	}
	if got := sys.order(); got != "hold end start release" {
		t.Fatalf("the watchdog was not let go after the failed start: %q", got)
	}
}

func TestNoEngineSwitchDuringAPrint(t *testing.T) {
	status := map[string]any{"print_stats": map[string]any{"state": "printing", "filename": "cube.gcode"}}
	srv, _, ts := newTestServer(t, status)
	sys := &fakeSystem{procs: []engineProc{{PID: 1, Dir: filepath.Dir(srv.printerCfg)}}, startOK: true}
	sys.install(t, srv)
	putOpenEngine(t, ts.URL)

	if code, _ := postEngine(t, ts.URL+"/opens1/engine/use?engine=open&force=1", nil); code != http.StatusConflict {
		t.Fatalf("the engine was switched during a print: %d", code)
	}
	if got := sys.order(); got != "" {
		t.Fatalf("something was done to the engine during a print: %q", got)
	}
}

func TestAnOpenEngineThatStopsByItselfIsReported(t *testing.T) {
	srv, _, _ := newTestServer(t, standingBy())
	sys := &fakeSystem{procs: []engineProc{{PID: 2, Dir: srv.openEngineDir()}}}
	sys.install(t, srv)
	notices := func(of *OpenS1Server) []Notice {
		of.notices.mu.Lock()
		defer of.notices.mu.Unlock()
		return append([]Notice(nil), of.notices.list...)
	}
	told := func() bool {
		for _, n := range notices(srv) {
			if n.Title == "The open engine stopped" {
				return true
			}
		}
		return false
	}

	was, missed, stopped := srv.engineChanged("open", 0)
	if was != "open" || missed != 0 || stopped || told() {
		t.Fatalf("a running open engine was reported: %s %d", was, missed)
	}
	// It restarts itself in place: missing once is not the end.
	sys.mu.Lock()
	sys.procs = nil
	sys.mu.Unlock()
	if was, missed, stopped = srv.engineChanged(was, missed); was != "open" || missed != 1 || stopped || told() {
		t.Fatalf("one miss was taken for the end: %s %d", was, missed)
	}
	sys.mu.Lock()
	sys.procs = []engineProc{{PID: 2, Dir: srv.openEngineDir()}}
	sys.mu.Unlock()
	if was, missed, stopped = srv.engineChanged(was, missed); was != "open" || missed != 0 || stopped {
		t.Fatalf("the engine that came back was not seen: %s %d", was, missed)
	}
	// Gone twice in a row, the stock engine in its place: that is told.
	stock := filepath.Dir(srv.printerCfg)
	sys.mu.Lock()
	sys.procs, sys.stock = []engineProc{{PID: 9, Dir: stock}}, stock
	sys.mu.Unlock()
	was, missed, _ = srv.engineChanged(was, missed)
	if was, missed, stopped = srv.engineChanged(was, missed); was != "stock" || !stopped || !told() {
		t.Fatalf("the end of the open engine was not told: %s %d", was, missed)
	}
	// The stock engine the watchdog started sits on chips with the open engine's setup. It is
	// ended, the chips are restarted, and it starts once more.
	srv.afterOpenEngineStopped()
	if got := sys.order(); !strings.HasPrefix(got, "hold end reset release") {
		t.Fatalf("the stock engine did not get a clean start: %q", got)
	}
	if st := srv.engineStatus(); st["running"] != "stock" || st["last_error"] != "" || st["switching"] != false {
		t.Fatalf("after the clean start: %v", st)
	}

	// Ended on request: the switch itself reports, the watcher keeps quiet.
	srv2, _, _ := newTestServer(t, standingBy())
	srv2.engine.switching = true
	sys2 := &fakeSystem{}
	sys2.install(t, srv2)
	was, missed, stopped = srv2.engineChanged("open", 1)
	if was != "none" || stopped || len(notices(srv2)) != 0 {
		t.Fatalf("a requested switch was reported as a stop: %s %d", was, missed)
	}
}

// The open engine's program is larger than an ordinary request may be. Its route must take it
// whole through the same wrapper the printer uses.
func TestAnEngineFileOfRealSizeGetsThroughTheRequestLimit(t *testing.T) {
	if !largeBody("/opens1/engine/file") {
		t.Fatal("the route that takes the open engine's files is held to the small request limit")
	}
	got := -1
	h := corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _, err := readUploadPayload(r)
		if err != nil {
			t.Errorf("reading the upload: %v", err)
		}
		got = len(data)
	}))
	body := bytes.Repeat([]byte{7}, 9<<20)
	r := httptest.NewRequest(http.MethodPost, "/opens1/engine/file?name=gklib", bytes.NewReader(body))
	h.ServeHTTP(httptest.NewRecorder(), r)
	if got != len(body) {
		t.Fatalf("%d of %d bytes arrived", got, len(body))
	}
}
