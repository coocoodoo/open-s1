package main

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An engine that has stopped reading must not make the status wait: the touchscreen asks for it
// with every picture, and stood still behind the request that could not be written.
func TestTheStatusIsThereWhileARequestCannotBeWritten(t *testing.T) {
	old := writeLimit
	writeLimit = 400 * time.Millisecond
	defer func() { writeLimit = old }()

	ours, theirs := net.Pipe() // nobody reads the other end
	defer theirs.Close()
	kc := NewKlipperClient("tcp://127.0.0.1:1")
	kc.conn, kc.connected = ours, true
	kc.status["print_stats"] = map[string]any{"state": "printing"}

	done := make(chan error, 1)
	go func() {
		_, err := kc.Call("objects/query", nil, time.Second)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond) // the request is being written now

	asked := time.Now()
	for i := 0; i < 20; i++ {
		ps, _ := kc.GetStatusSnapshot()["print_stats"].(map[string]any)
		if ps["state"] != "printing" || !kc.IsConnected() || kc.GetInfo()["state"] != "startup" {
			t.Fatal("the status is wrong")
		}
	}
	if took := time.Since(asked); took > 100*time.Millisecond {
		t.Errorf("the status took %s while a request was being written", took)
	}

	// The request fails, and the connection is given up: half a request may be on the wire.
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a request that nobody read succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the request never came back")
	}
	if _, err := ours.Write([]byte("x")); err == nil {
		t.Error("the connection is still open after a request that got stuck")
	}
	kc.pendingMu.Lock()
	left := len(kc.pending)
	kc.pendingMu.Unlock()
	if left != 0 {
		t.Errorf("%d requests still wait", left)
	}
}

// An engine that says nothing any more is not "ready".
func TestASilentEngineIsNotReady(t *testing.T) {
	srv, eng, _ := newTestServer(t, map[string]any{"print_stats": map[string]any{"state": "standby"}})
	waitFor(t, "the engine", func() bool { return srv.klipper.GetInfo()["state"] == "ready" })
	alert := func() *HMSAlert {
		list, _ := srv.hms.Evaluate()["alerts"].([]HMSAlert)
		for _, a := range list {
			if a.Code == "HMS-0001" {
				return &a
			}
		}
		return nil
	}
	now := time.Now()
	if srv.klipper.noteSilence(now.Add(engineQuiet-2*time.Second)) || alert() != nil {
		t.Fatal("silent too early")
	}

	eng.mu.Lock()
	eng.hung, eng.silent = true, true
	eng.mu.Unlock()
	if srv.klipper.noteSilence(now.Add(engineQuiet + 2*time.Second)) {
		t.Error("silence counts as coming back")
	}
	a := alert()
	if a == nil || !strings.Contains(a.Description, "does not answer") || a.FixAction != "firmware_restart" {
		t.Fatalf("the alert: %+v", a)
	}
	if st := srv.klipper.GetInfo()["state"]; st != "error" {
		t.Errorf("state %v", st)
	}
	// Restarting it is allowed then, also while a print seems to run.
	if why := srv.printAtRisk(); why != "" {
		t.Errorf("the restart is refused: %s", why)
	}
	if srv.klipper.noteSilence(now.Add(engineQuiet + 9*time.Second)) {
		t.Error("told twice")
	}

	// It answers again: the real state is asked for at once.
	eng.mu.Lock()
	eng.hung, eng.silent = false, false
	eng.mu.Unlock()
	srv.klipper.heard.Store(time.Now().UnixNano())
	if !srv.klipper.noteSilence(time.Now()) {
		t.Fatal("coming back is not noticed")
	}
	srv.klipper.pollInfoAndACE()
	if st := srv.klipper.GetInfo()["state"]; st != "ready" || alert() != nil {
		t.Errorf("after it came back: state %v, alert %+v", st, alert())
	}
}

// "Stop" must not be answered with "ok" when nothing stopped.
func TestAnEmergencyStopThatDoesNotArriveIsNotOK(t *testing.T) {
	srv, _, ts := newTestServer(t, map[string]any{"print_stats": map[string]any{"state": "printing"}})
	waitFor(t, "the engine", func() bool { return srv.klipper.IsConnected() })
	kills, fail := 0, false
	old := killEngine
	killEngine = func() error {
		kills++
		if fail {
			return errors.New("no such process")
		}
		return nil
	}
	defer func() { killEngine = old }()
	stop := func() int {
		res, err := http.Post(ts.URL+"/printer/emergency_stop", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	if code := stop(); code != 200 || kills != 0 {
		t.Fatalf("an engine that takes the stop: %d, ended %d times", code, kills)
	}

	// The engine is not there: it is ended for good measure, and that counts as stopped.
	srv.klipper.mu.Lock()
	conn := srv.klipper.conn
	srv.klipper.conn = nil
	srv.klipper.mu.Unlock()
	if code := stop(); code != 200 || kills != 1 {
		t.Errorf("an engine that is gone: %d, ended %d times", code, kills)
	}
	// Neither works: the user has to know.
	fail = true
	if code := stop(); code != 500 || kills != 2 {
		t.Errorf("nothing worked: %d, ended %d times", code, kills)
	}
	srv.klipper.mu.Lock()
	srv.klipper.conn = conn
	srv.klipper.mu.Unlock()
}

// The logs are in memory. They are shortened, in place, because their writers keep them open.
func TestLogsInMemoryAreShortened(t *testing.T) {
	dir := t.TempDir()
	big, small, other := filepath.Join(dir, "heater.log"), filepath.Join(dir, "gklib.log"), filepath.Join(dir, "notes.txt")
	var text bytes.Buffer
	for i := 0; text.Len() < 300_000; i++ {
		text.WriteString("heater line ")
		text.WriteString(strings.Repeat("x", i%40))
		text.WriteString("\n")
	}
	text.WriteString("the last line\n")
	writer, err := os.OpenFile(big, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644) // the engine keeps it open
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	_, _ = writer.Write(text.Bytes())
	_ = os.WriteFile(small, []byte("short\n"), 0644)
	_ = os.WriteFile(other, text.Bytes(), 0644)

	freed := capLogs(dir, 100_000, 20_000)
	st, _ := os.Stat(big)
	kept, _ := os.ReadFile(big + ".1")
	if st.Size() != 0 || freed < 250_000 {
		t.Fatalf("the log has %d bytes, %d went away", st.Size(), freed)
	}
	if len(kept) < 15_000 || len(kept) > 20_000 || !bytes.HasSuffix(kept, []byte("the last line\n")) || !bytes.HasPrefix(kept, []byte("heater line ")) {
		t.Errorf("kept %d bytes: %.40q ... %.20q", len(kept), kept, kept[max(0, len(kept)-20):])
	}
	if b, _ := os.ReadFile(small); string(b) != "short\n" {
		t.Error("a short log was touched")
	}
	if st, _ := os.Stat(other); st.Size() != int64(text.Len()) {
		t.Error("a file that is no log was touched")
	}
	if _, err := os.Stat(small + ".1"); err == nil {
		t.Error("a short log got a copy")
	}

	// The writer goes on in the same file.
	_, _ = writer.WriteString("after\n")
	if b, _ := os.ReadFile(big); string(b) != "after\n" {
		t.Errorf("the log after shortening: %.40q", b)
	}
	if capLogs(dir, 100_000, 20_000) != 0 {
		t.Error("shortened twice")
	}

	// A writer that does not append leaves a gap in front; the end of the log is still read.
	gap := filepath.Join(dir, "gap.log")
	_ = os.WriteFile(gap, append(make([]byte, 150_000), []byte("first\nsecond\n")...), 0644)
	capLogs(dir, 100_000, 20_000)
	if b, _ := os.ReadFile(gap + ".1"); string(b) != "first\nsecond\n" {
		t.Errorf("after a gap: %.40q", b)
	}
	if b, _ := readTail(gap+".1", 7); string(b) != "second\n" {
		t.Errorf("the end of a log: %q", b)
	}
	if _, err := readTail(filepath.Join(dir, "none.log"), 10); err == nil {
		t.Error("a log that is not there")
	}
}

func init() {
	inBackground = func(fn func()) { fn() } // tests look at the result right away
	modelEvery = 0                          // and at every layer of a print
}

// The loop that runs once a second keeps the clock, the messages and the history going. It must
// not wait for an engine that is slow to answer.
func TestTheSecondsLoopDoesNotWaitForTheEngine(t *testing.T) {
	old := inBackground
	inBackground = func(fn func()) { go fn() } // as on the printer
	defer func() { inBackground = old }()

	srv, eng, _ := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	srv.settings.Update(func(s *OpenS1Settings) { s.FirstLayerTrim = -0.05 })
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	srv.tickZTrim()
	eng.mu.Lock()
	eng.hung = true // it takes commands and never comes back
	eng.mu.Unlock()
	setPrintState(srv, eng, map[string]any{"state": "printing", "filament_used": 5.0, "filename": "a.gcode"}, map[string]any{"current_layer": 1})

	done := make(chan struct{})
	go func() {
		srv.tickZTrim()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the loop waits for the engine")
	}
	// The question whether a print was interrupted, which is asked when nothing runs.
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	srv.resume.mu.Lock()
	srv.resume.settled, srv.resume.running, srv.resume.asked = false, false, time.Time{}
	srv.resume.mu.Unlock()
	done = make(chan struct{})
	go func() {
		srv.tickResume()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the loop waits for the engine's answer about an interrupted print")
	}
	waitFor(t, "the question", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, c := range eng.calls {
			if c.Method == "print/query_resume_print" {
				return true
			}
		}
		return false
	})
	waitFor(t, "the command", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, c := range eng.calls {
			if c.Method == "gcode/script" && strings.Contains(toString(c.Params["script"]), "Z_ADJUST=-0.050") {
				return true
			}
		}
		return false
	})
}

// The engine puts its full log aside under a new name every hour or two and never takes one
// away. Only the newest of these copies stays.
func TestOldCopiesOfTheEngineLogAreClearedAway(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, n int) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, bytes.Repeat([]byte("x"), n), 0644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("gklib.log", 500)
	write("gklib-2026-12-28T02-55-30.691.log", 0)        // emptied by the first 1.1.12
	write("gklib-2026-12-28T02-55-30.691.log.1", 20_000) // and what it kept of it
	write("gklib-2026-12-28T04-10-00.123.log", 210_000)
	newest := write("gklib-2026-12-28T05-20-00.456.log", 220_000) // over the limit, and stays whole
	other := write("heater-2026-12-28T01-00-00.000.log", 30_000)  // the only copy of another log
	write("notes-2026.log", 50)                                   // no copy: an ordinary log

	freed := capLogs(dir, 100_000, 20_000)
	left, _ := filepath.Glob(filepath.Join(dir, "*"))
	var names []string
	for _, p := range left {
		names = append(names, filepath.Base(p))
	}
	want := "gklib-2026-12-28T05-20-00.456.log gklib.log heater-2026-12-28T01-00-00.000.log notes-2026.log"
	if got := strings.Join(names, " "); got != want {
		t.Errorf("left:\n%s\nwant:\n%s", got, want)
	}
	if freed != 230_000 {
		t.Errorf("%d bytes went away", freed)
	}
	for p, n := range map[string]int64{newest: 220_000, other: 30_000} {
		if st, err := os.Stat(p); err != nil || st.Size() != n {
			t.Errorf("%s was touched", filepath.Base(p))
		}
	}
	if capLogs(dir, 100_000, 20_000) != 0 {
		t.Error("cleared away twice")
	}
}

// A program that was started with ">" does not append: after its log is emptied it goes on at its
// old position. The log then looks as long as before, but only what came after counts.
func TestALogWhoseWriterDoesNotAppendIsNotEmptiedEveryMinute(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gklib_dump.log")
	w, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	line := []byte(strings.Repeat("a", 99) + "\n")
	for i := 0; i < 3000; i++ {
		_, _ = w.Write(line)
	}
	if capLogs(dir, 100_000, 20_000) < 250_000 {
		t.Fatal("not shortened")
	}
	_, _ = w.WriteString("after\n") // lands behind a gap of 300,000 bytes
	if st, _ := os.Stat(path); st.Size() != 300_006 {
		t.Fatalf("the log has %d bytes", st.Size())
	}
	if freed := capLogs(dir, 100_000, 20_000); freed != 0 {
		t.Fatalf("emptied again, %d bytes, although it holds six", freed)
	}
	if b, _ := readTail(path, 1000); string(b) != "after\n" {
		t.Errorf("the log reads %.40q", b)
	}
	if kept, _ := os.ReadFile(path + ".1"); len(kept) < 15_000 || kept[0] != 'a' {
		t.Errorf("the part that was kept is gone: %d bytes", len(kept))
	}
	// It fills up again, and is shortened again.
	for i := 0; i < 1500; i++ {
		_, _ = w.Write(bytes.ToUpper(line))
	}
	if freed := capLogs(dir, 100_000, 20_000); freed < 120_000 || freed > 150_010 {
		t.Fatalf("%d bytes went away the second time", freed)
	}
	if kept, _ := os.ReadFile(path + ".1"); len(kept) < 15_000 || kept[len(kept)-2] != 'A' {
		t.Errorf("kept after the second time: %d bytes", len(kept))
	}
	// A log that is replaced by a new, short one starts from nothing.
	w.Close()
	_ = os.WriteFile(path, bytes.Repeat(line, 1200), 0644)
	if capLogs(dir, 100_000, 20_000) < 90_000 {
		t.Error("a new log in its place was not shortened")
	}
}
