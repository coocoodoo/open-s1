package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Print start pipeline: check the file, repair it for the S1 engine, map ACE slots, arm the
// engine's own pre-print calibration stages, then start. Also holds the "is it safe to move
// the printer now" interlock used by every calibration and maintenance route.

type PrintOptions struct {
	Slots       map[int]int // tool index -> ACE slot index (hub*4 + slot); empty means automatic
	Calibration string      // auto, skip or manual; empty means what the settings say
	PauseAt     []int       // layers to pause before
}

// printPrep tracks the print being prepared. The zero value is ready to use.
type printPrep struct {
	mu        sync.Mutex
	busy      bool
	cancelled bool
	stage     string
	file      string
	lastErr   string
	lastFile  string
	needSlot  bool
	canSkip   bool // a calibration step is running that can be left out
	skipped   bool
	task      bool // not a print: leveling, loading and the like, see tasks.go
	own       bool // a task the printer began by itself; what the last print left to read stays
	canStop   bool // for a task
	plan      []calStep
	notes     []string
	ignored   []string
	clean     bool    // pressed clean and not hot since
	shift     float64 // mm the plate under the part came up since the bed map was measured, found by the check before this print
	shiftFile string  // the print it was found for; empty when there is none or it is used up
	shiftAt   time.Time
	mapName   string // the engine's bed map that was measured or checked for the print in mapFile
	mapFile   string
	mapAt     time.Time
}

var (
	errPrepCancelled = errors.New("print cancelled")
	prepPollInterval = time.Second // shortened by tests
	bedHeatTimeout   = 15 * time.Minute
)

func (p *printPrep) begin(file string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy {
		return false
	}
	p.busy, p.cancelled, p.needSlot, p.canSkip, p.skipped, p.task, p.canStop, p.plan = true, false, false, false, false, false, true, nil
	p.clean, p.own, p.shiftFile, p.mapFile = false, false, "", ""
	p.file, p.stage, p.lastErr = file, "Checking file", ""
	p.lastFile, p.notes, p.ignored = file, nil, nil
	return true
}

// beginOwn is begin for what the printer does by itself, such as rolling up a loose spool. Why
// the last print did not start, and what was said about its file, stays on the pages: the user
// asked for none of this, and the message used to vanish a few seconds after it appeared.
func (p *printPrep) beginOwn(what, stage string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy {
		return false
	}
	p.busy, p.cancelled, p.canSkip, p.skipped, p.plan = true, false, false, false, nil
	p.task, p.own, p.canStop, p.clean = true, true, false, false
	p.file, p.stage = what, stage
	return true
}

func (p *printPrep) setStage(stage string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancelled {
		return errPrepCancelled
	}
	p.stage = stage
	return nil
}

func (p *printPrep) isCancelled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cancelled
}

// finish ends a preparation or a task. stopped says that a print came through although a stop
// was asked for meanwhile, see endLaunch.
func (p *printPrep) finish(err error) (stopped bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	stopped = err == nil && p.busy && p.cancelled && !p.task
	p.busy, p.stage, p.file = false, "", ""
	if p.task && !p.own {
		p.notes, p.lastFile = nil, ""
	}
	p.task, p.own = false, false
	if err != nil && !errors.Is(err, errPrepCancelled) {
		p.lastErr = err.Error()
		var mismatch *SlotMismatchError
		p.needSlot = errors.As(err, &mismatch)
	}
	return stopped
}

// requestCancel reports whether a print was being prepared.
func (p *printPrep) requestCancel() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy {
		p.cancelled = true
	}
	return p.busy
}

// lastError is what the screens show about the last print that did not start.
func (p *printPrep) lastError() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastErr
}

func (p *printPrep) clearError() {
	p.mu.Lock()
	p.lastErr, p.needSlot = "", false
	p.mu.Unlock()
}

func (p *printPrep) snapshot() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{
		"active":    p.busy,
		"stage":     p.stage,
		"file":      p.file,
		"error":     p.lastErr,
		"last_file": p.lastFile,
		"need_slot": p.needSlot,
		"can_skip":  p.canSkip && !p.skipped,
		"skipped":   p.skipped,
		"task":      p.task,
		"can_stop":  p.busy && p.canStop && !p.cancelled,
		"plan":      append([]calStep{}, p.plan...),
		"notes":     append([]string{}, p.notes...),
		"ignored":   append([]string{}, p.ignored...),
	}
}

// activePrintState returns the engine's print state while a job owns the machine, or "".
// Unknown states count as active: gklib also reports leveling, resonance, flow_cali,
// ace_drying, heating and others during a job.
func (s *OpenS1Server) activePrintState() string {
	ps, _ := s.klipper.GetStatusSnapshot()["print_stats"].(map[string]any)
	st := strings.ToLower(toString(ps["state"]))
	switch st {
	case "", "standby", "ready", "idle", "complete", "completed", "cancelled", "canceled", "error":
		return ""
	}
	return st
}

// fileInUse says why a file must stay as it is: it is being prepared or printed. Before 1.1.12 the
// slicer could send a file of the same name during the minutes of calibration; the new file was
// then printed without having been prepared, with the start sequence of another printer.
func (s *OpenS1Server) fileInUse(clean string) string {
	same := func(other string) bool {
		return other != "" && strings.EqualFold(filepath.ToSlash(strings.TrimPrefix(other, "/")), filepath.ToSlash(clean))
	}
	if p := s.prep.snapshot(); p["active"] == true && p["task"] != true && same(toString(p["file"])) {
		return "it is being prepared for printing"
	}
	if s.activePrintState() != "" {
		ps, _ := s.klipper.GetStatusSnapshot()["print_stats"].(map[string]any)
		if same(toString(ps["filename"])) {
			return "it is being printed"
		}
	}
	return ""
}

func (s *OpenS1Server) busyReason() string {
	s.klipper.RefreshPrintState()
	if p := s.prep.snapshot(); p["active"] == true {
		if p["task"] == true {
			return "the printer is busy (" + toString(p["file"]) + ")"
		}
		return "a print is being prepared"
	}
	if st := s.activePrintState(); st != "" {
		return "a print is active (" + st + ")"
	}
	if s.resumeBlocks() {
		return "the interrupted print is being continued"
	}
	return ""
}

// requireIdle blocks homing, probing and calibration while a job owns the machine. Running G28
// or a bed mesh mid-print would drive the nozzle through the part.
func (s *OpenS1Server) requireIdle(w http.ResponseWriter) bool {
	if why := s.busyReason(); why != "" {
		s.writeError(w, http.StatusConflict, "Not possible now: "+why+". Wait for it to finish or cancel it first.")
		return false
	}
	return true
}

// requireFilamentAccess also allows a paused print, when spools are normally changed.
func (s *OpenS1Server) requireFilamentAccess(w http.ResponseWriter) bool {
	s.klipper.RefreshPrintState()
	if s.activePrintState() == "paused" {
		return true
	}
	return s.requireIdle(w)
}

func (s *OpenS1Server) startPrintFile(rel string, opts ...PrintOptions) (err error) {
	full, clean, err := s.safeGcodePath(rel)
	if err != nil {
		return err
	}
	begun := false
	defer func() {
		if r := recover(); r != nil && begun {
			err = s.panicked("The print", r)
		} else if r != nil {
			panic(r)
		}
	}()
	var opt PrintOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	s.klipper.RefreshPrintState()
	if st := s.activePrintState(); st != "" {
		return fmt.Errorf("cannot start %s: a print is already active (%s)", clean, st)
	}
	if strings.IndexFunc(clean, badNameChar) >= 0 {
		return fmt.Errorf("cannot start %s: its name has a quote, a semicolon or a line break, which the printer cannot take in a file name. Rename the file", clean)
	}
	if s.resuming() { // the engine does not say "printing" yet while it heats for it
		return fmt.Errorf("cannot start %s: the interrupted print is being continued", clean)
	}
	if !s.prep.begin(clean) {
		return fmt.Errorf("cannot start %s: another print is already being prepared", clean)
	}
	begun = true

	analysis, spools, err := s.prepareForPrint(full, opt)
	if err != nil {
		s.prep.finish(err)
		log.Printf("[print] not started: %v", err)
		return err
	}
	s.notices.remove(func(n Notice) bool { return n.Print }) // how the last print ended is old news now
	s.otherPrint()                                           // the planned one started already, or its plate is taken now
	s.extrasForPrint(spools)
	s.pauses.begin(clean, opt.PauseAt, analysis.pauseMarks, s.armLayerCheck(clean, full, analysis, spools))
	fp := ParseGcodeFootprintCached(full, clean)
	area := areaFor(fp)
	steps := s.calibrationPlan(analysis, fp, spools, s.calibrationMode(opt.Calibration))
	s.prep.mu.Lock()
	s.prep.plan = steps
	s.prep.mu.Unlock()
	if !planHas(steps, "level") && !planHas(steps, "fullbed") {
		s.mapForPrint(clean) // nothing is measured for this print: the saved map of the whole bed
		if err := s.mapUnusable(); err != nil {
			s.prep.finish(err)
			log.Printf("[print] not started: %v", err)
			return err
		}
		s.warnMeshArea(area)
	}

	if planHas(steps, "level") || planHas(steps, "vibration") || planHas(steps, "flow") || planHas(steps, "flow_engine") {
		// Heating and probing take minutes: run them in the background so the upload request
		// from OrcaSlicer returns instead of timing out.
		go func() {
			defer func() {
				if r := recover(); r != nil {
					_ = s.panicked("The print", r)
				}
			}()
			err := s.calibrateBeforePrint(steps, analysis, spools, area, fp)
			if errors.Is(err, errCalSkipped) {
				s.prep.note("Calibration skipped")
				steps, err = nil, nil
				s.restoreBedMap()
				if err = s.mapUnusable(); err == nil {
					s.warnMeshArea(area)
				}
			}
			if err == nil {
				err = s.launchPrint(clean, analysis, spools, steps)
			}
			if err != nil {
				s.dropTest(clean)
				if herr := s.klipper.RunGcode("M104 S0\nM140 S0"); herr != nil {
					log.Printf("[print] could not switch the heaters off: %v", herr)
				}
				s.restoreBedMap()
			}
			err = s.endLaunch(err)
			if err != nil && !errors.Is(err, errPrepCancelled) {
				log.Printf("[print] not started: %v", err)
				TriggerBuzzer(400)
			}
		}()
		return nil
	}

	err = s.launchPrint(clean, analysis, spools, steps)
	return s.endLaunch(err)
}

// endLaunch closes the preparation of a print. A stop that came in the last moment, after the
// engine took the file and before the preparation was over, was confirmed to the user: the
// print is cancelled. Before 1.1.13 it ran, unless the engine already said "printing".
func (s *OpenS1Server) endLaunch(err error) error {
	if stopped := s.prep.finish(err); !stopped {
		return err
	}
	log.Printf("[print] a stop came in the last moment: cancelling the print")
	if cerr := s.klipper.RunGcode("CANCEL_PRINT"); cerr != nil {
		log.Printf("[print] cancel: %v", cerr)
	}
	s.endJobCal()
	return errPrepCancelled
}

// restoreBedMap brings the saved bed map back when none is in use. Cleaning the nozzle begins by
// putting the map aside; a skip or a stop in the middle left the printer without one, and the
// print that followed ran on a bed that was taken to be flat. A map that was measured under a
// part, for a print that does not start with it after all, makes way for it as well.
func (s *OpenS1Server) restoreBedMap() {
	st := s.poll()
	if mapLoaded(st) && mapNamed(st) != mapArea {
		return // the one of the whole bed is in use
	}
	bm, _ := st["bed_mesh"].(map[string]any)
	profs, _ := bm["profiles"].(map[string]any)
	if _, saved := profs[mapWhole]; !saved {
		return
	}
	if err := s.klipper.RunGcode("BED_MESH_PROFILE LOAD=" + mapWhole); err != nil {
		log.Printf("[print] the saved bed map could not be loaded: %v", err)
		return
	}
	s.prep.setMap(mapWhole)
	log.Printf("[print] the saved bed map is in use again")
}

// badNameChars are characters that a file name cannot have in a command for the engine: the quote
// ends the name, the semicolon starts a comment, and a line break starts another command.
func badNameChar(r rune) bool { return r == '"' || r == ';' || r < 0x20 || r == 0x7f }

// engineSafeName replaces them, for a file that comes in.
func engineSafeName(name string) string {
	return strings.Map(func(r rune) rune {
		if badNameChar(r) {
			return '_'
		}
		return r
	}, name)
}

func (s *OpenS1Server) calibrationMode(asked string) string {
	switch asked {
	case calAuto, calSkip, calManual:
		return asked
	}
	if s.settings.Get().AutoCalibrate {
		return calAuto
	}
	return calManual
}

// mapUnusable says when no print can run on the bed map the printer has. A measurement that came
// out impossibly far off is turned down with "it was not used", but the engine keeps it, in use
// and as the map it goes back to. A print without leveling then followed a map that was
// millimetres wrong.
func (s *OpenS1Server) mapUnusable() error {
	pts := meshPoints(s.klipper.GetStatusSnapshot())
	if len(pts) == 0 {
		return nil
	}
	if lo, hi := meshRange(pts); hi-lo > meshWorst {
		return fmt.Errorf("the bed map of the printer is %.1f mm off, from a measurement that went wrong, so nothing can be printed on it. Start this print with bed leveling, or level the bed under Calibration first", hi-lo)
	}
	return nil
}

// warnMeshArea tells the user when the bed map that this print runs on does not reach it.
func (s *OpenS1Server) warnMeshArea(area meshArea) {
	st := s.klipper.GetStatusSnapshot()
	if off, ok := meshAt(st, homeX, homeY); ok && math.Abs(off) > fixWorst {
		s.prep.note(fmt.Sprintf("The saved bed map is %.2f mm off, so the first layer may fail. Level the bed again", math.Abs(off)))
		return
	}
	if got, ok := meshBounds(st); ok && !got.covers(area) {
		s.prep.note("The last bed measurement covers another part of the plate, so the first layer may be uneven")
	}
}

// prepareForPrint makes the file printable on this machine and writes the ACE slot mapping.
func (s *OpenS1Server) prepareForPrint(full string, opt PrintOptions) (*GcodeAnalysis, map[int]jobSpool, error) {
	if !strings.EqualFold(filepath.Ext(full), ".gcode") {
		return nil, nil, fmt.Errorf("the printer only accepts .gcode files, not %s", filepath.Ext(full))
	}
	a, err := AnalyzeGcode(full, loadSDWhitelist(s.printerCfg))
	if err != nil {
		return nil, nil, err
	}

	status := s.klipper.GetStatusSnapshot()
	ext, _ := status["extruder"].(map[string]any)
	if set := toFloat(ext["Nozzle_diameter"]); set > 0 && a.NozzleDiameter > 0 && diff(set, a.NozzleDiameter) > 0.001 {
		return nil, nil, fmt.Errorf("this file was sliced for a %.2g mm nozzle but the printer is set to %.2g mm: re-slice it, or change the nozzle size under Calibration", a.NozzleDiameter, set)
	}
	if err := a.unloadProblem(); err != nil {
		return nil, nil, err
	}

	slots, aceActive := aceSlots(status)
	var mapping map[int]int
	if aceActive {
		if mapping, err = MapToolsToSlots(a, slots, opt.Slots); err != nil {
			return nil, nil, err
		}
	}
	rel, _ := filepath.Rel(s.gcodeDir, full)
	oldKey := s.preview.KeyFor(rel)
	notes, err := PrepareGcode(full, a, aceActive)
	if err != nil {
		return nil, nil, err
	}
	if len(a.pauseLines) > 0 { // the file was written anew: where are the marks now?
		again, err := AnalyzeGcode(full, loadSDWhitelist(s.printerCfg))
		if err != nil {
			return nil, nil, err
		}
		a.pauseMarks = again.pauseMarks
	}
	s.preview.Rekey(oldKey, s.preview.KeyFor(rel))
	if aceActive {
		if err := WriteSlotMapping(full, a, slots, mapping); err != nil {
			return nil, nil, fmt.Errorf("could not write the ACE slot mapping: %w", err)
		}
		tools := make([]int, 0, len(mapping))
		for t := range mapping {
			tools = append(tools, t)
		}
		sort.Ints(tools)
		for _, t := range tools {
			notes = append(notes, fmt.Sprintf("T%d uses ACE slot %d", t, mapping[t]+1))
		}
	} else {
		_ = os.Remove(acmPath(full)) // a stale mapping must not outlive the ACE
	}

	ignored := make([]string, 0, len(a.Ignored))
	for cmd := range a.Ignored {
		ignored = append(ignored, cmd)
	}
	sort.Strings(ignored)
	s.prep.mu.Lock()
	s.prep.notes, s.prep.ignored = notes, ignored
	s.prep.mu.Unlock()
	for _, n := range notes {
		log.Printf("[print] %s", n)
	}
	if len(ignored) > 0 {
		log.Printf("[print] the engine will skip these commands in the file: %s", strings.Join(ignored, ", "))
	}
	nozzle := firstPositive(toFloat(ext["Nozzle_diameter"]), a.NozzleDiameter)
	return a, jobSpools(a, slots, mapping, nozzle), nil
}

func diff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

// beforeFileStart is set by tests that press "stop" at the last moment.
var beforeFileStart func()

func (s *OpenS1Server) launchPrint(clean string, a *GcodeAnalysis, spools map[int]jobSpool, steps []calStep) error {
	if err := s.prep.setStage("Starting"); err != nil {
		return err
	}
	// The engine runs these stages itself before the first line of the file, reports them as
	// print states, and stops them when the print is cancelled. Each RPC takes one value, "S".
	for _, f := range []struct {
		method string
		on     bool
	}{
		{"level/auto_level", planHas(steps, "fullbed")},
		{"reson/resonance_detect", false}, // done already, see measureVibration
		{"flow/flow_cali", planHas(steps, "flow_engine")},
	} {
		if _, err := s.klipper.Call(f.method, map[string]any{"S": boolInt(f.on)}, 3*time.Second); err != nil {
			if f.on {
				return fmt.Errorf("could not enable %s: %s", f.method, ExplainEngineError(err))
			}
			log.Printf("[print] %s: %v", f.method, err)
		}
	}
	// The speed factor outlives a print. A first layer at 150% left over from yesterday would not stick.
	if _, pct := speedMode(s.klipper.GetStatusSnapshot()); pct != 100 {
		if err := s.klipper.RunGcode("M220 S100"); err != nil {
			return errors.New(ExplainEngineError(err))
		}
	}
	if err := s.beginJobCal(clean, a, spools, planHas(steps, "flow_engine")); err != nil {
		log.Printf("[calibrate] saved values not set: %v", err) // the print works without them
	}
	if planHas(steps, "fullbed") {
		s.cal.update(func(d *calData) { d.MeshArea = nil })
	}
	s.keepNozzleClean(clean)
	for slot := range spools {
		if slot >= 0 { // not from the external spool
			s.waitAtEnd(clean)
			break
		}
	}
	s.mapForPrint(clean) // the engine starts with the bed map that it loaded last
	// The last steps can take a while with a big file. A stop that came meanwhile was confirmed
	// to the user, and before 1.1.12 the print started all the same.
	if beforeFileStart != nil {
		beforeFileStart()
	}
	if s.prep.isCancelled() {
		s.endJobCal()
		return errPrepCancelled
	}
	cmd := fmt.Sprintf(`SDCARD_PRINT_FILE FILENAME="%s"`, clean)
	log.Printf("[print] starting: %s", cmd)
	if err := s.klipper.RunGcode(cmd); err != nil {
		s.endJobCal()
		return errors.New(ExplainEngineError(err))
	}
	if s.prep.isCancelled() { // it came while the engine took the file
		// The engine has the file, so a print is on its way, whether or not it says "printing"
		// already. It is cancelled without asking first.
		if err := s.klipper.RunGcode("CANCEL_PRINT"); err != nil {
			log.Printf("[print] cancel: %v", err)
		}
		s.endJobCal()
		return errPrepCancelled
	}
	s.noteNozzleTemp(a.hottestTemp())
	s.klipper.RefreshPrintState() // or both screens would say "Ready" until the next poll
	return nil
}

func (s *OpenS1Server) cancelPrint() error {
	// A bed measurement runs for minutes as one command, and a cancel queues behind it. The open
	// engine takes a request that gets past the running command and ends the measurement at its
	// next point. The stock engine has no such request, so it is not asked.
	if s.whichEngine() == "open" {
		go func() {
			if _, err := s.klipper.Call("s1/abort", map[string]any{}, 3*time.Second); err != nil {
				log.Printf("[print] cancel: the running measurement was not stopped: %v", err)
			}
		}()
	}
	if s.prep.requestCancel() {
		// The goroutine behind it stops at its next step and turns the heaters off. A calibration
		// job in the engine is cut short.
		if s.klipper.RefreshPrintState(); s.activePrintState() != "" {
			go func() {
				if err := s.klipper.RunGcode("CANCEL_PRINT"); err != nil {
					log.Printf("[print] cancel: %v", err)
				}
			}()
		}
		return nil
	}
	return s.klipper.RunGcode("CANCEL_PRINT")
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SetLight switches the chamber light. The engine's RPC reads the value from "S"; any other
// name is treated as 0, which is why the light used to flash and go out again.
func (s *OpenS1Server) SetLight(on bool) error {
	_, err := s.klipper.Call("led/set_led", map[string]any{"S": boolInt(on)}, 2*time.Second)
	if err == nil {
		return nil
	}
	return SetChamberLED(on) // engine not running: drive the pin directly
}

var supportedNozzles = map[float64]bool{0.2: true, 0.25: true, 0.4: true, 0.6: true, 0.8: true}

// SetNozzle tells the engine which nozzle is fitted. gklib stores it and restarts, and then
// refuses files that were sliced for another size.
func (s *OpenS1Server) SetNozzle(diameter float64) error {
	if !supportedNozzles[diameter] {
		return fmt.Errorf("unsupported nozzle size %.2f mm (use 0.2, 0.25, 0.4, 0.6 or 0.8)", diameter)
	}
	ext, _ := s.klipper.GetStatusSnapshot()["extruder"].(map[string]any)
	material := nonEmpty(toString(ext["Nozzle_material"]), "standard") // both arguments are required
	// Anycubic's note in printer.cfg: PA_MIN is 0.005 for 0.6/0.8 mm and 0.01 for 0.2/0.4 mm.
	if err := setPAMinForNozzle(s.printerCfg, diameter); err != nil {
		log.Printf("[nozzle] pressure advance minimum not updated: %v", err)
	}
	_, err := s.klipper.Call("print/set_extru_diameter", map[string]any{"S": diameter, "M": material}, 20*time.Second)
	if err != nil {
		return errors.New(ExplainEngineError(err))
	}
	return nil
}

func (s *OpenS1Server) registerPrintRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/nozzle", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Diameter float64 `json:"diameter"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if !s.requireIdle(w) {
			return
		}
		if err := s.changeNozzle(body.Diameter); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "diameter": body.Diameter})
	})

	// What OpenS1 would do with a file, without changing or printing it.
	mux.HandleFunc("/opens1/print/check", func(w http.ResponseWriter, r *http.Request) {
		full, clean, err := s.safeGcodePath(r.URL.Query().Get("filename"))
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a, err := AnalyzeGcode(full, loadSDWhitelist(s.printerCfg))
		if err != nil {
			s.writeError(w, http.StatusNotFound, err.Error())
			return
		}
		slots, aceActive := aceSlots(s.klipper.GetStatusSnapshot())
		out := map[string]any{"filename": clean, "analysis": a, "ace_active": aceActive, "slots": slots}
		if aceActive {
			if m, err := MapToolsToSlots(a, slots, nil); err != nil {
				out["error"] = err.Error()
			} else {
				out["mapping"] = m
			}
		}
		if err := a.unloadProblem(); err != nil {
			out["error"] = err.Error()
		}
		mapping, _ := out["mapping"].(map[int]int)
		if short := s.shortSpools(a, slots, mapping, aceActive); len(short) > 0 {
			out["short"] = short
		}
		ext, _ := s.klipper.GetStatusSnapshot()["extruder"].(map[string]any)
		spools := jobSpools(a, slots, mapping, firstPositive(toFloat(ext["Nozzle_diameter"]), a.NozzleDiameter))
		fp := ParseGcodeFootprintCached(full, clean)
		out["calibration"] = map[string]any{
			"mode":   s.calibrationMode(""),
			"auto":   s.calibrationPlan(a, fp, spools, calAuto),
			"manual": s.calibrationPlan(a, fp, spools, calManual),
		}
		s.writeJSON(w, http.StatusOK, out)
	})
}

// =============================================================================
// Cross-site request protection
// =============================================================================

// extraAllowedOrigins comes from -allow-origins, for example "http://my.mainsail.xyz".
var extraAllowedOrigins = map[string]bool{}

func setAllowedOrigins(list string) {
	for _, o := range strings.Split(list, ",") {
		if o = strings.ToLower(strings.TrimRight(strings.TrimSpace(o), "/")); o != "" {
			extraAllowedOrigins[o] = true
		}
	}
}

// originAllowed accepts pages served from this LAN and rejects pages from the internet, so a
// website open in a browser at home cannot heat, move or re-flash the printer. Slicers and
// scripts send no Origin header and are not affected.
func originAllowed(origin string) bool {
	if origin == "" {
		return true
	}
	if extraAllowedOrigins[strings.ToLower(origin)] {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return false // includes "null", which sandboxed pages send
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	if !strings.Contains(host, ".") {
		return true // localhost and plain LAN host names
	}
	for _, suffix := range []string{".local", ".lan", ".home", ".internal", ".home.arpa", ".localhost"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// Routes that act on the printer. A GET must not trigger them: an image tag on any web page
// can send a GET, and browsers attach no Origin header to it.
var actionRoutes = map[string]bool{
	"/printer/gcode/script":     true,
	"/printer/print/start":      true,
	"/printer/print/pause":      true,
	"/printer/print/resume":     true,
	"/printer/print/cancel":     true,
	"/printer/emergency_stop":   true,
	"/printer/restart":          true,
	"/printer/firmware_restart": true,
	"/machine/reboot":           true,
	"/machine/shutdown":         true,
	"/opens1/ace/dry":           true,
	"/opens1/ace/slot":          true,
	"/opens1/beep":              true,
	"/opens1/notify/test":       true,
	"/opens1/spaghetti/reset":   true,
}

const maxRequestBody = 4 << 20 // the largest request is a printer.cfg, a few kilobytes

// largeBody names the routes that take a file.
func largeBody(path string) bool {
	return path == "/server/files/upload" || path == "/api/files/local" || strings.HasPrefix(path, "/opens1/ota/") ||
		path == "/opens1/backup" ||
		path == "/opens1/engine/file" // the open engine's program is 8.6 MB; the first try on the printer was refused
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowed := originAllowed(origin)
		w.Header().Set("Vary", "Origin")
		if origin != "" && allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Api-Key, Authorization, X-OpenS1-SHA256")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		readOnly := r.Method == http.MethodGet || r.Method == http.MethodHead
		if !allowed && (!readOnly || r.URL.Path == "/websocket") {
			log.Printf("[security] blocked %s %s from %s", r.Method, r.URL.Path, origin)
			http.Error(w, "blocked: request came from a website outside this network", http.StatusForbidden)
			return
		}
		if readOnly && actionRoutes[r.URL.Path] {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		// A request is read into memory whole before it is understood, and the printer has
		// 218 MB of it. Only files and updates may be large; they have limits of their own.
		if r.Body != nil && !largeBody(r.URL.Path) {
			r.Body = http.MaxBytesReader(w, r.Body, maxRequestBody)
		}
		next.ServeHTTP(w, r)
	})
}
