package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

// JobStatus is what both screens show about the current print.
// jobClock tells prints apart and stops their time at the end: the engine goes on counting
// print_duration after the last line.
type jobClock struct {
	mu      sync.Mutex
	run     int // number of prints since the start of the program
	active  bool
	stopped bool
	elapsed int
	file    string
	ending  int // seconds left to wait for the final state
}

func (s *OpenS1Server) tickJobClock() {
	ps, _ := s.klipper.GetStatusSnapshot()["print_stats"].(map[string]any)
	if len(ps) == 0 {
		return
	}
	active := s.activePrintState() != ""
	c := &s.clock
	// Open S1 has just started and finds a print that has ended: the engine has gone on counting
	// since then, and an update in the night made a print of 17 minutes one of an hour and a
	// half. The list of prints knows how long it took.
	c.mu.Lock()
	fresh := !active && !c.active && !c.stopped
	c.mu.Unlock()
	took, known := 0, false
	if fresh {
		took, known = s.history.printed(toString(ps["filename"]))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	state := strings.ToLower(toString(ps["state"]))
	if active {
		c.ending = 0
		if file := toString(ps["filename"]); file != "" {
			c.file = file
		}
	} else if c.active {
		c.ending = endingTicks
	}
	if active && !c.active {
		c.run++
	}
	if !active && (c.active || !c.stopped) {
		c.elapsed = int(toFloat(ps["print_duration"]))
		if known {
			c.elapsed = took
		}
	}
	c.active, c.stopped = active, !active
	if c.ending > 0 {
		c.ending--
		if endStates[state] {
			c.ending = 0
			defer s.printEnded(state, c.file, toString(ps["message"]), c.elapsed)
			if state == "complete" {
				go s.releaseMotors(c.run + 1)
			}
		}
	}
}

// After the last line the engine shows "standby" for a moment before it says how the print ended.
const endingTicks = 30

var endStates = map[string]bool{"complete": true, "completed": true, "cancelled": true, "canceled": true, "error": true}

type JobStatus struct {
	Run       int      `json:"run"`   // changes with every print, also of the same file
	State     string   `json:"state"` // engine state, or "preparing"
	Stage     string   `json:"stage"` // plain-language description
	Active    bool     `json:"active"`
	Paused    bool     `json:"paused"`
	File      string   `json:"file"`
	Preview   string   `json:"preview,omitempty"` // cache key when the 3D preview is ready
	Progress  float64  `json:"progress"`
	Layer     int      `json:"layer"`
	Layers    int      `json:"layers"`
	Elapsed   int      `json:"elapsed"`
	Remaining int      `json:"remaining"` // seconds; -1 when unknown
	FilePos   int64    `json:"file_pos"`
	Colors    [][3]int `json:"colors,omitempty"` // colour actually loaded, per tool
	Material  string   `json:"material,omitempty"`
	ZOffset   float64  `json:"z_offset"`
	SpeedMode string   `json:"speed_mode"` // from the engine: a preset, or "custom"
	Speed     int      `json:"speed"`      // percent of the sliced speed
	CanSkip   bool     `json:"can_skip"`   // a calibration step can be left out now
	Task      bool     `json:"task"`       // not a print but leveling, loading and the like
	CanStop   bool     `json:"can_stop"`
	Why       string   `json:"why,omitempty"` // why it is paused
	PauseAt   []int    `json:"pause_at"`      // layers it will pause before
	// what the camera saw of the first layer, when it was asked to look
	FirstLayer *layerVerdict `json:"first_layer,omitempty"`
}

var stageNames = map[string]string{
	"preparing": "Preparing", "printing": "Printing", "paused": "Paused", "complete": "Finished",
	"cancelled": "Cancelled", "error": "Stopped", "standby": "Ready", "": "Ready",
	"leveling": "Leveling the bed", "resonance": "Measuring vibration", "flow_cali": "Measuring flow",
	"ace_drying": "Drying filament", "heating": "Heating", "heatingonpause": "Heating", "onpause": "Pausing", "fod": "Checking the plate",
}

// printEnding is the print whose last line is done while the engine only says "standby": it has not
// said yet how the print ended.
func (s *OpenS1Server) printEnding(state string) string {
	s.clock.mu.Lock()
	defer s.clock.mu.Unlock()
	if state != "standby" || !s.clock.active && s.clock.ending == 0 || ownJob(s.clock.file) {
		return ""
	}
	return s.clock.file
}

func (s *OpenS1Server) jobStatus() JobStatus {
	st := s.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	sd, _ := st["virtual_sdcard"].(map[string]any)
	gm, _ := st["gcode_move"].(map[string]any)
	prep := s.prep.snapshot()

	j := JobStatus{State: strings.ToLower(toString(ps["state"])), File: toString(ps["filename"]), Remaining: -1}
	j.SpeedMode, j.Speed = speedMode(st)
	j.Active = s.activePrintState() != ""
	j.Paused = j.State == "paused"
	if j.Paused {
		j.Why = s.pauseReason(st)
	}
	if file, layers := s.pauses.shown(); samePrintFile(file, j.File) {
		j.PauseAt = layers
	}
	j.FirstLayer = s.layerVerdict(j.File)
	j.CanStop = j.Active
	if ownJob(j.File) && !j.Active { // nothing the user has to know about
		j.File, j.State = "", "standby"
	}
	j.Stage = stageNames[j.State]
	if j.Stage == "" {
		j.Stage = strings.ReplaceAll(j.State, "_", " ")
	}
	// The last line is done, but the engine has not said yet how the print ended.
	ending := false
	if file := s.printEnding(j.State); file != "" {
		ending = true
		j.File, j.State, j.Stage, j.Active, j.CanStop = file, "printing", "Print is done", true, false
	}
	if prep["active"] == true {
		ending = false
		j.State, j.Stage, j.File, j.Active = "preparing", toString(prep["stage"]), toString(prep["file"]), true
		j.Paused = false
		j.CanSkip = prep["can_skip"] == true
		j.Task, j.CanStop = prep["task"] == true, prep["can_stop"] == true
	}
	if home, ok := gm["homing_origin"].([]any); ok && len(home) >= 3 {
		j.ZOffset = math.Round(toFloat(home[2])*1000) / 1000
	}
	if j.File == "" {
		return j
	}

	if key := s.preview.KeyFor(j.File); s.preview.Ready(key) {
		j.Preview = key
		if in, ok := s.preview.Info(key); ok {
			j.Layers, j.Colors = in.Layers, in.Colors
			if len(in.Materials) > 0 {
				j.Material = in.Materials[0]
			}
		}
	}
	if loaded := s.loadedColors(j.File); loaded != nil {
		j.Colors = loaded
	}
	if j.State == "preparing" {
		return j
	}
	// The engine counts layers on virtual_sdcard; print_stats.info stays at 0.
	j.Layer = int(toFloat(sd["current_layer"]))
	if n := int(toFloat(sd["total_layer"])); n > 0 {
		j.Layers = n
	}
	j.Elapsed = int(toFloat(ps["print_duration"]))
	s.clock.mu.Lock()
	j.Run = s.clock.run
	if !j.Active && s.clock.stopped {
		j.Elapsed = s.clock.elapsed
	}
	s.clock.mu.Unlock()
	j.FilePos = int64(toFloat(sd["file_position"]))
	size := toFloat(sd["file_size"])
	if size > 0 {
		j.Progress = clampF(float64(j.FilePos)/size, 0, 1)
	} else {
		j.Progress = clampF(toFloat(sd["progress"]), 0, 1)
	}
	if left := toFloat(sd["remain_time"]); left > 0 {
		j.Remaining = int(left)
	} else if j.Progress > 0.03 && j.Elapsed > 60 {
		j.Remaining = int(float64(j.Elapsed) * (1 - j.Progress) / j.Progress)
	}
	if j.State == "complete" || ending {
		j.Progress, j.Remaining, j.Layer = 1, 0, j.Layers
	} else if j.Active && !j.Paused && s.slack.partDone(j.File, j.FilePos) {
		// Seen on 2026-12-27: "Printing, 99%" stayed for three minutes after the last layer.
		j.Stage, j.Progress, j.Remaining = "Print is done, rolling up the spool", 1, 0
		if s.tuneRuns() {
			j.Stage = "Print is done, playing the tune"
		}
		if j.Layers > 0 {
			j.Layer = j.Layers
		}
	}
	return j
}

// loadedColors reads the slot colours OpenS1 wrote next to the file when the print started.
func (s *OpenS1Server) loadedColors(rel string) [][3]int {
	full, _, err := s.safeGcodePath(rel)
	if err != nil {
		return nil
	}
	// Asked for with every picture of the screen while a print runs.
	v, _ := smallFiles.parsed(acmPath(full), "colors", func(text string) any {
		var doc acmFile
		if json.Unmarshal([]byte(text), &doc) != nil {
			return nil
		}
		var out [][3]int
		for _, it := range doc.Mapping {
			if it.PaintIndex < 0 || it.PaintIndex > 15 || len(it.AmsColor) < 3 {
				continue
			}
			for len(out) <= it.PaintIndex {
				out = append(out, [3]int{160, 160, 160})
			}
			out[it.PaintIndex] = [3]int{it.AmsColor[0], it.AmsColor[1], it.AmsColor[2]}
		}
		return out
	})
	colors, _ := v.([][3]int)
	if colors == nil {
		return nil
	}
	return append([][3]int(nil), colors...)
}

// =============================================================================
// Saved first-layer height
// =============================================================================

// The engine works out a new Z offset for every print and forgets live corrections. zTrim
// remembers them: the saved trim is added once per print, when the first layer begins, together with
// what the bed map is off, see mapFix.
type zTrim struct {
	mu      sync.Mutex
	seen    bool // a status has been processed since the daemon started
	inJob   bool
	applied bool
	live    float64 // corrections made during the current print, not saved yet
}

const maxZTrim = 0.20

// inBackground runs fn without waiting for it. Tests run it at once, so that they can look at
// what it did.
var inBackground = func(fn func()) { go fn() }

// tickZTrim runs once a second from the status poll.
func (s *OpenS1Server) tickZTrim() {
	state := s.activePrintState()
	st := s.klipper.GetStatusSnapshot()
	sd, _ := st["virtual_sdcard"].(map[string]any)
	ps, _ := st["print_stats"].(map[string]any)
	layer := int(toFloat(sd["current_layer"]))
	// The engine sets its own Z offset during the start sequence, which would undo an earlier
	// trim. Extruding inside the first layer means that sequence is over.
	started, _ := s.partStarted(ps, sd)

	if len(st) == 0 {
		return // not connected yet
	}
	s.trim.mu.Lock()
	joined := !s.trim.seen
	s.trim.seen = true
	if state == "" {
		s.trim.inJob, s.trim.applied = false, false
		s.trim.mu.Unlock()
		return
	}
	if !s.trim.inJob {
		s.trim.inJob, s.trim.live = true, 0
		// The daemon started in the middle of a print, for example after an update: the trim may
		// be active already, and adding it twice could press the nozzle into the bed.
		s.trim.applied = joined
	}
	due := !s.trim.applied && state == "printing" && layer == 1 && started
	if due || (started && layer > 1) {
		s.trim.applied = true
	}
	s.trim.mu.Unlock()

	if due {
		file := toString(ps["filename"])
		saved, fix, why := s.settings.Get().FirstLayerTrim, mapFix(st), ""
		// The engine starts a print with the bed map it loaded last, and that is the one that was
		// measured or checked for this print, see mapForPrint. Should it be on another one, or on
		// none, after all: the right one goes in now, before the first layer.
		var cmds []string
		if want := s.prep.mapFor(file); want != "" && (mapNamed(st) != want || !mapLoaded(st)) {
			if pts, a, ok := savedMap(st, want); ok {
				log.Printf("[ztrim] the engine is on the bed map %q, not on %q that was prepared for this print: loading it", mapNamed(st), want)
				cmds = append(cmds, "BED_MESH_PROFILE LOAD="+want)
				fix = fixFor(heightIn(pts, a, homeX, homeY))
			}
		}
		// A saved map that was checked before this print: the touches told how far the plate under
		// the part has moved against the homing point since the map was measured.
		rise, checked := s.prep.takeShift(file)
		if checked {
			why = fmt.Sprintf(", %+.3f for the bed under the part", rise)
		}
		if trim := saved + fix + rise; math.Abs(trim) >= 0.001 {
			log.Printf("[ztrim] first layer height %+.3f mm: %+.3f saved, %+.3f for the bed map%s", trim, saved, fix, why)
			cmds = append(cmds, fmt.Sprintf("SET_GCODE_OFFSET Z_ADJUST=%.3f MOVE=1", trim))
		}
		if len(cmds) > 0 {
			// Not in this loop: it also runs the clock, the messages and the history, and an
			// engine that answers late would hold all of that up.
			inBackground(func() {
				for _, cmd := range cmds {
					if err := s.klipper.RunGcode(cmd); err != nil {
						log.Printf("[ztrim] %v", err)
					}
				}
			})
		}
	}
}

// partStarted reports that the start sequence is over and the part itself is being printed. exact
// is false when the place where the part begins is not known, because the file has no 3D preview
// yet: then the first filament counts, and that may be the purge line.
func (s *OpenS1Server) partStarted(ps, sd map[string]any) (started, exact bool) {
	started = toFloat(ps["filament_used"]) > 0
	if in, ok := s.preview.Info(s.preview.KeyFor(toString(ps["filename"]))); ok && in.Error == "" {
		return started && int64(toFloat(sd["file_position"])) >= in.FirstPos, true
	}
	return started, false
}

// AdjustZ moves the nozzle closer (negative) or farther away while printing.
func (s *OpenS1Server) AdjustZ(delta float64) error {
	if math.Abs(delta) > 0.1001 {
		return fmt.Errorf("adjust Z in steps of 0.1 mm or less")
	}
	if err := s.klipper.RunGcode(fmt.Sprintf("SET_GCODE_OFFSET Z_ADJUST=%.3f MOVE=1", delta)); err != nil {
		return err
	}
	s.trim.mu.Lock()
	s.trim.live += delta
	s.trim.mu.Unlock()
	return nil
}

func (s *OpenS1Server) liveTrim() float64 {
	s.trim.mu.Lock()
	defer s.trim.mu.Unlock()
	return math.Round(s.trim.live*1000) / 1000
}

// SaveZTrim keeps the corrections made so far for every future print.
func (s *OpenS1Server) SaveZTrim() float64 {
	s.trim.mu.Lock()
	live := s.trim.live
	s.trim.live = 0
	s.trim.mu.Unlock()
	return s.SetZTrim(s.settings.Get().FirstLayerTrim + live)
}

func (s *OpenS1Server) SetZTrim(v float64) float64 {
	v = math.Round(clampF(v, -maxZTrim, maxZTrim)*1000) / 1000
	s.settings.Update(func(c *OpenS1Settings) { c.FirstLayerTrim = v })
	return v
}

func (s *OpenS1Server) registerJobRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/job", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, s.jobStatus())
	})
	mux.HandleFunc("/opens1/zoffset", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Adjust float64  `json:"adjust"`
				Save   bool     `json:"save"`
				Trim   *float64 `json:"trim"` // set the saved value directly; 0 clears it
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				s.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			if body.Adjust != 0 {
				if err := s.AdjustZ(body.Adjust); err != nil {
					s.writeError(w, http.StatusBadRequest, err.Error())
					return
				}
			}
			if body.Save {
				s.SaveZTrim()
			}
			if body.Trim != nil {
				s.SetZTrim(*body.Trim)
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"saved": s.settings.Get().FirstLayerTrim, "unsaved": s.liveTrim()})
	})
}

// startJobTicker drives the per-second bookkeeping that must work with no screen open.
func (s *OpenS1Server) startJobTicker(done <-chan struct{}) {
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-t.C:
				s.everySecond(now)
			}
		}
	}()
}

func (s *OpenS1Server) everySecond(now time.Time) {
	s.tickJobClock()
	s.tickZTrim()
	s.tickResume()
	s.tickCalibration()
	s.tickNotices()
	s.tickPause(now)
	s.tickFirstLayer()
	s.tickSlack()
	s.tickTune(now)
	s.tickIdleHeat(now)
	s.tickSpools(now)
	s.tickPauses()
	s.tickExtras(now)
	s.tickQueue(now)
	s.history.tick()
}
