package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Two motion engines can drive this printer: the one it came with, and the open one that is built
// from the source Anycubic published. The open one is a separate program with a licence of its own
// (GPL). Open S1 does not contain it: it only takes its files, starts it, and talks to it over the
// same socket as the stock engine.
//
// It is tried out by hand. Nothing here starts it by itself, and it does not come back after a
// restart of the printer. Whenever it ends, for whatever reason, the watchdog starts the stock
// engine again within a few seconds, because that is the only engine the watchdog knows. So the
// stock engine is always one stop away.
//
// The open engine lives in its own folder, with its own copies of the printer's settings that are
// taken fresh at every switch. It never writes to the stock engine's files.

// engineFiles are the files of the open engine that can be put on the printer, and whether each
// must be a program for the printer's processor.
var engineFiles = map[string]bool{"gklib": true, "libc_helper.so": true, "VERSION": false}

type engineProc struct {
	PID int
	Dir string // the folder it runs in
}

var (
	// The parts that touch the system; tests replace them.
	engineProcs     = engineProcsOS     // the engines that run now
	holdWatchdog    = holdWatchdogOS    // keeps the watchdog from starting an engine; the answer lets it go on
	startOpenEngine = startOpenEngineOS // starts the open engine in its folder, on the given socket
	resetChips      = resetChipsOS      // has the open engine's program restart the printer's chips, and nothing else

	openEngineStart = 90 * time.Second // for the open engine to say that it is ready
	engineGone      = 6 * time.Second  // for an ended engine to be gone
	chipReset       = 25 * time.Second // for the chips to be restarted; the watchdog is held for 40
)

// Where the open engine writes: its log, what it says when it falls over, and the log of a
// restart of the chips.
const (
	openEngineLog   = "/tmp/gklib-open.log"
	openEngineErr   = "/tmp/gklib-open.err"
	chipResetLog    = "/tmp/gklib-open-reset.log"
	chipResetSocket = "/tmp/gklib-open-reset.sock"
)

type engineSwitch struct {
	mu        sync.Mutex
	switching bool
	lastError string
	lastAt    time.Time
	seen      engineView // what engineNow found last
	seenAt    time.Time
	tests     map[string]bool // what the open engine that runs can measure; nil until it was asked
}

// engineView is what the touchscreen shows about the engines.
type engineView struct {
	Running   string // "open", "stock" or "none"
	Installed bool   // the open engine's files are on the printer
	Switching bool
	// what the engine that runs can measure
	CanFlow, CanVibration bool
}

const engineSeenFor = 2 * time.Second

// enginePart is the part of the open engine that gets a print ready. It goes by the name of its
// section in the printer's settings, spelled as Anycubic spells it.
const enginePart = "printer_marco"

// engineNow is whichEngine for the touchscreen. Looking through all processes for every picture
// would take the printer too long, so the answer is kept for a moment.
func (s *OpenS1Server) engineNow() engineView {
	s.engine.mu.Lock()
	defer s.engine.mu.Unlock()
	if s.engine.seenAt.IsZero() || time.Since(s.engine.seenAt) > engineSeenFor {
		s.engine.seen = engineView{Running: s.whichEngine(), Installed: s.openEngineInstalled()}
		s.engine.seenAt = time.Now()
	}
	v := s.engine.seen
	v.Switching = s.engine.switching
	v.CanFlow, v.CanVibration = true, true
	if v.Running == "open" {
		v.CanFlow, v.CanVibration = s.engine.tests["flow"], s.engine.tests["vibration"]
	}
	return v
}

// askEngineTests asks the open engine which measurements it has: the first ones that came out had
// neither the flow test nor the vibration test. Not to be called where a picture waits for it.
func (s *OpenS1Server) askEngineTests() map[string]bool {
	raw, err := s.klipper.Call("objects/query", map[string]any{"objects": map[string]any{enginePart: []string{"tests"}}}, 3*time.Second)
	if err != nil {
		return nil // an engine that is busy; it is asked again
	}
	var out struct {
		Status map[string]struct {
			Tests []string `json:"tests"`
		} `json:"status"`
	}
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	tests := map[string]bool{}
	for _, t := range out.Status[enginePart].Tests {
		tests[t] = true
	}
	s.engine.mu.Lock()
	s.engine.tests = tests
	s.engine.mu.Unlock()
	return tests
}

// engineCan says whether the engine that runs has the "flow" or the "vibration" test.
func (s *OpenS1Server) engineCan(test string) bool {
	if s.whichEngine() != "open" {
		return true
	}
	s.engine.mu.Lock()
	tests := s.engine.tests
	s.engine.mu.Unlock()
	if tests == nil {
		tests = s.askEngineTests()
	}
	return tests[test]
}

func (s *OpenS1Server) openEngineDir() string { return filepath.Join(s.ota.baseDir, "engine") }

func (s *OpenS1Server) openEngineInstalled() bool {
	dir := s.openEngineDir()
	return fileExists(filepath.Join(dir, "gklib")) && fileExists(filepath.Join(dir, "libc_helper.so"))
}

func sameFolder(a, b string) bool {
	return a != "" && filepath.Clean(a) == filepath.Clean(b)
}

// whichEngine says which engine runs: "open", "stock" or "none".
func (s *OpenS1Server) whichEngine() string {
	procs := engineProcs()
	for _, p := range procs {
		if sameFolder(p.Dir, s.openEngineDir()) {
			return "open"
		}
	}
	if len(procs) > 0 {
		return "stock"
	}
	return "none"
}

func (s *OpenS1Server) engineStatus() map[string]any {
	dir := s.openEngineDir()
	files := map[string]any{}
	for name := range engineFiles {
		if st, err := os.Stat(filepath.Join(dir, name)); err == nil {
			files[name] = map[string]any{"bytes": st.Size(), "sha256": fileSHA256(filepath.Join(dir, name))}
		}
	}
	version := ""
	if raw, err := os.ReadFile(filepath.Join(dir, "VERSION")); err == nil {
		version = strings.TrimSpace(string(raw))
	}
	s.engine.mu.Lock()
	defer s.engine.mu.Unlock()
	return map[string]any{
		"running":    s.whichEngine(),
		"installed":  s.openEngineInstalled(),
		"version":    version,
		"files":      files,
		"switching":  s.engine.switching,
		"last_error": s.engine.lastError,
		"last_at":    s.engine.lastAt,
	}
}

// storeEngineFile puts one file of the open engine on the printer.
func (s *OpenS1Server) storeEngineFile(name string, data []byte, expectedSHA string) error {
	program, known := engineFiles[name]
	if !known {
		return fmt.Errorf("'%s' is not a file of the open engine", name)
	}
	if s.whichEngine() == "open" {
		return errors.New("the open engine is running: switch back to the stock engine first")
	}
	if sum := sha256.Sum256(data); expectedSHA != "" && !strings.EqualFold(expectedSHA, hex.EncodeToString(sum[:])) {
		return errors.New("the file arrived damaged (checksum differs)")
	}
	mode := os.FileMode(0644)
	if program {
		if err := isValidARMELF(data); err != nil {
			return fmt.Errorf("%s: %v", name, err)
		}
		mode = 0755
	} else if len(data) > 200 || strings.ContainsAny(string(data), "\x00") {
		return fmt.Errorf("%s must be a short line of text", name)
	}
	dir := s.openEngineDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	fresh := filepath.Join(dir, name+".new")
	if err := writeSynced(fresh, data, mode); err != nil {
		_ = os.Remove(fresh)
		return err
	}
	return os.Rename(fresh, filepath.Join(dir, name))
}

// copyEngineSettings gives the open engine fresh copies of the printer's settings.
func copyEngineSettings(from, to string) (int, error) {
	names, err := filepath.Glob(filepath.Join(from, "*.cfg"))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, src := range names {
		if err := copySynced(src, filepath.Join(to, filepath.Base(src)), 0644); err != nil {
			return n, err
		}
		n++
	}
	if !fileExists(filepath.Join(to, "printer.cfg")) {
		return n, errors.New("the printer's settings file was not found")
	}
	return n, nil
}

func waitUntil(limit time.Duration, done func() bool) bool {
	for begin := time.Now(); time.Since(begin) < limit; time.Sleep(100 * time.Millisecond) {
		if done() {
			return true
		}
	}
	return done()
}

// useOpenEngine ends the stock engine and starts the open one in its place. When that does not
// work out, the open engine is ended and the watchdog brings the stock engine back.
func (s *OpenS1Server) useOpenEngine() error {
	if !s.openEngineInstalled() {
		return errors.New("the open engine is not on the printer yet")
	}
	if why := s.printAtRisk(); why != "" {
		return fmt.Errorf("not now: %s", why)
	}
	switch s.whichEngine() {
	case "open":
		return nil
	case "none":
		// The watchdog is about to start the stock engine. Held in the middle of that, it would
		// start it later, next to the open one.
		return errors.New("no engine is running at this moment. Try again in a few seconds")
	}
	dir := s.openEngineDir()
	if _, err := copyEngineSettings(filepath.Dir(s.printerCfg), dir); err != nil {
		return fmt.Errorf("the settings could not be copied for the open engine: %v", err)
	}
	// Without the watchdog nothing would bring the stock engine back, and with it running freely
	// it would start the stock engine in the moment between the two.
	release, err := holdWatchdog()
	if err != nil {
		return fmt.Errorf("the watchdog was not found, so nothing would bring the stock engine back: %v", err)
	}
	var once sync.Once
	letGo := func() { once.Do(release) }
	defer letGo()

	_ = killEngine() // "no such process" is fine
	if !waitUntil(engineGone, func() bool { return len(engineProcs()) == 0 }) {
		return errors.New("the stock engine did not end")
	}
	if err := startOpenEngine(dir, s.klipper.addr); err != nil {
		return fmt.Errorf("the open engine did not start (%v). The stock engine comes back by itself", err)
	}
	letGo()
	log.Printf("[engine] the open engine was started from %s", dir)

	// From here on the open engine may have set up the chips its own way.
	fallBack := func(why string) error {
		if err := s.bringStockBack(); err != nil {
			return fmt.Errorf("the open engine %s, and the stock engine did not come back: %v", why, err)
		}
		return fmt.Errorf("the open engine %s. It was ended, the stock engine runs again", why)
	}
	for begin := time.Now(); time.Since(begin) < openEngineStart; time.Sleep(prepPollInterval) {
		if s.whichEngine() != "open" {
			return fallBack("ended while it started")
		}
		raw, err := s.klipper.Call("info", nil, engineInfo)
		var info struct {
			State   string `json:"state"`
			Message string `json:"state_message"`
		}
		if err != nil || json.Unmarshal(raw, &info) != nil {
			continue
		}
		switch info.State {
		case "ready":
			return nil
		case "error", "shutdown":
			return fallBack("reported: " + strings.TrimSpace(info.Message))
		}
	}
	return fallBack("was not ready in time")
}

// useStockEngine ends the open engine and has the stock one start on chips that were restarted.
func (s *OpenS1Server) useStockEngine() error {
	if s.whichEngine() != "open" {
		return nil
	}
	if why := s.printAtRisk(); why != "" {
		return fmt.Errorf("not now: %s", why)
	}
	return s.bringStockBack()
}

// bringStockBack ends whatever engine runs, restarts the printer's chips and lets the watchdog
// start the stock engine. A chip keeps the setup the last engine gave it until it is restarted,
// and the stock engine does not get along with a setup that is not its own: it tries to restart
// itself, which is where it hangs. So the chips are restarted while no engine runs.
func (s *OpenS1Server) bringStockBack() error {
	release, err := holdWatchdog()
	if err != nil {
		// Nothing would start the stock engine. The engine that runs is better than none.
		return fmt.Errorf("the watchdog was not found (%v), so nothing was changed. Switching the printer off and on brings the stock engine back", err)
	}
	var once sync.Once
	letGo := func() { once.Do(release) }
	defer letGo()

	_ = killEngine() // "no such process" is fine
	if !waitUntil(engineGone, func() bool { return len(engineProcs()) == 0 }) {
		return errors.New("the engine did not end. Switch the printer off and on")
	}
	resetErr := resetChips(s.openEngineDir(), chipReset)
	if resetErr != nil {
		log.Printf("[engine] the chips were not restarted: %v", resetErr)
	}
	letGo()
	log.Printf("[engine] the watchdog starts the stock engine")
	if err := s.waitForEngine(false); err != nil {
		if resetErr != nil {
			return fmt.Errorf("the printer's chips could not be restarted (%v), and the stock engine did not get ready. Switch the printer off and on", resetErr)
		}
		return err
	}
	return nil
}

// watchEngine looks after an open engine that ended without being asked to: it tells the user,
// and gives the stock engine, which the watchdog has started by then, a clean start.
func (s *OpenS1Server) watchEngine(every time.Duration) {
	was, missed, stopped := s.whichEngine(), 0, false
	for range time.Tick(every) {
		if was, missed, stopped = s.engineChanged(was, missed); stopped {
			s.afterOpenEngineStopped()
		}
		if was == "open" { // Open S1 itself started anew while the open engine ran
			s.engine.mu.Lock()
			ask := s.engine.tests == nil && !s.engine.switching
			s.engine.mu.Unlock()
			if ask {
				s.askEngineTests()
			}
		}
		s.tellSlots()
		s.tellHub()
	}
}

// engineChanged is one look of watchEngine. The open engine must be missing twice in a row: it
// restarts itself in place, and for a moment its name cannot be read then. The last answer says
// that it ended by itself.
func (s *OpenS1Server) engineChanged(was string, missed int) (string, int, bool) {
	now := s.whichEngine()
	if was != "open" || now == "open" {
		return now, 0, false
	}
	s.engine.mu.Lock()
	switching := s.engine.switching
	s.engine.mu.Unlock()
	if switching {
		return now, 0, false
	}
	if missed++; missed < 2 {
		return was, missed, false
	}
	log.Printf("[engine] the open engine ended by itself, the %s engine runs now", now)
	s.notices.add(Notice{Title: "The open engine stopped", Text: "The stock engine is started again. The printer homes before the next move."})
	return now, 0, true
}

// afterOpenEngineStopped gives the stock engine a clean start after the open one ended by itself.
// The watchdog has started the stock engine on chips that still carry the open engine's setup.
func (s *OpenS1Server) afterOpenEngineStopped() {
	if why := s.printAtRisk(); why != "" {
		log.Printf("[engine] the stock engine is left as it is: %s", why)
		return
	}
	s.engine.mu.Lock()
	if s.engine.switching {
		s.engine.mu.Unlock()
		return
	}
	s.engine.switching = true
	s.engine.mu.Unlock()
	err := s.bringStockBack()
	s.engine.mu.Lock()
	s.engine.switching, s.engine.lastAt, s.engine.lastError = false, time.Now(), ""
	s.engine.seenAt = time.Time{}
	if err != nil {
		s.engine.lastError = err.Error()
	}
	s.engine.mu.Unlock()
	if err != nil {
		log.Printf("[engine] the stock engine did not come back cleanly: %v", err)
		s.notices.add(Notice{Title: "The stock engine did not start cleanly", Text: sentence(err.Error())})
	}
}

// claimSwitch checks whether the switch to the "open" or the "stock" engine can begin now, and keeps
// others from beginning one. After http.StatusAccepted doSwitch has to follow; otherwise the text
// says why not.
func (s *OpenS1Server) claimSwitch(want string) (int, string) {
	if why := s.printAtRisk(); why != "" {
		return http.StatusConflict, "Not now: " + why + "."
	}
	if want == "open" && !s.openEngineInstalled() {
		return http.StatusBadRequest, "The open engine is not on the printer yet."
	}
	s.engine.mu.Lock()
	defer s.engine.mu.Unlock()
	if s.engine.switching {
		return http.StatusConflict, "A switch is already under way."
	}
	s.engine.switching, s.engine.lastError, s.engine.tests = true, "", nil
	return http.StatusAccepted, "Switching to the " + want + " engine."
}

// doSwitch does what was claimed. It takes a while.
func (s *OpenS1Server) doSwitch(want string) error {
	var err error
	if want == "open" {
		err = s.useOpenEngine()
	} else {
		err = s.useStockEngine()
	}
	if err == nil && want == "open" {
		s.askEngineTests()
	}
	s.engine.mu.Lock()
	defer s.engine.mu.Unlock()
	s.engine.switching, s.engine.lastAt = false, time.Now()
	s.engine.seenAt = time.Time{}
	if err != nil {
		s.engine.lastError = err.Error()
		log.Printf("[engine] switch to the %s engine failed: %v", want, err)
	}
	return err
}

// beginEngineSwitch is the switch in the background; a message on the screens says how it went.
func (s *OpenS1Server) beginEngineSwitch(want string) (int, string) {
	code, text := s.claimSwitch(want)
	if code != http.StatusAccepted {
		return code, text
	}
	go func() {
		if err := s.doSwitch(want); err != nil {
			s.notices.add(Notice{Title: "The engine was not switched", Text: sentence(err.Error())})
			return
		}
		text := "The printer runs on Anycubic's engine again."
		if want == "open" {
			text = "The printer runs on the open engine. It homes before the next move. After switching the printer off and on, Anycubic's engine runs again."
		}
		s.notices.add(Notice{Title: "Engine switched", Text: text, OK: true})
	}()
	return code, text
}

func (s *OpenS1Server) registerEngineRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/engine/status", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, s.engineStatus())
	})

	// GET /opens1/engine/settings lists the settings files a switch would hand to the open engine,
	// and with ?name= gives one of them as text. Nothing is changed. With these the open engine can
	// be tried on a computer with the printer's real settings before it ever runs on the printer.
	mux.HandleFunc("/opens1/engine/settings", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "GET required")
			return
		}
		if !s.ota.checkToken(r) {
			s.writeError(w, http.StatusUnauthorized, "invalid X-OpenS1-Token")
			return
		}
		from := filepath.Dir(s.printerCfg)
		name := r.URL.Query().Get("name")
		if name == "" {
			paths, _ := filepath.Glob(filepath.Join(from, "*.cfg"))
			files := []map[string]any{}
			for _, p := range paths {
				if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
					files = append(files, map[string]any{"name": filepath.Base(p), "bytes": st.Size(), "changed": st.ModTime().UTC()})
				}
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"files": files})
			return
		}
		if name != filepath.Base(name) || strings.ContainsAny(name, `/\`) || !strings.HasSuffix(name, ".cfg") {
			s.writeError(w, http.StatusBadRequest, "name must be one of the listed settings files")
			return
		}
		st, err := os.Stat(filepath.Join(from, name))
		if err != nil || !st.Mode().IsRegular() || st.Size() > 4<<20 {
			s.writeError(w, http.StatusNotFound, "no such settings file")
			return
		}
		data, err := os.ReadFile(filepath.Join(from, name))
		if err != nil {
			s.writeError(w, http.StatusNotFound, "no such settings file")
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(data)
	})

	mux.HandleFunc("/opens1/engine/file", func(w http.ResponseWriter, r *http.Request) {
		s.ioBusy.Add(1)
		defer s.ioBusy.Add(-1)
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if !s.ota.checkToken(r) {
			s.writeError(w, http.StatusUnauthorized, "invalid X-OpenS1-Token")
			return
		}
		data, expectedSHA, err := readUploadPayload(r)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		name := r.URL.Query().Get("name")
		if err := s.storeEngineFile(name, data, expectedSHA); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		log.Printf("[engine] file %s of the open engine stored (%d bytes)", name, len(data))
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name, "bytes": len(data), "installed": s.openEngineInstalled()})
	})

	// POST /opens1/engine/use?engine=open|stock . The switch runs in the background; the status says
	// how it went, and a message appears on the screens.
	mux.HandleFunc("/opens1/engine/use", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if !s.ota.checkToken(r) {
			s.writeError(w, http.StatusUnauthorized, "invalid X-OpenS1-Token")
			return
		}
		want := r.URL.Query().Get("engine")
		if want != "open" && want != "stock" {
			s.writeError(w, http.StatusBadRequest, "engine must be 'open' or 'stock'")
			return
		}
		code, text := s.beginEngineSwitch(want)
		if code != http.StatusAccepted {
			s.writeError(w, code, text)
			return
		}
		s.writeJSON(w, code, map[string]any{"ok": true, "message": text})
	})
}
