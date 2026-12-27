package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// JobStatus is what both screens show about the current print.
type JobStatus struct {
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
}

var stageNames = map[string]string{
	"preparing": "Preparing", "printing": "Printing", "paused": "Paused", "complete": "Finished",
	"cancelled": "Cancelled", "error": "Stopped", "standby": "Ready", "": "Ready",
	"leveling": "Leveling the bed", "resonance": "Measuring vibration", "flow_cali": "Calibrating flow",
	"ace_drying": "Drying filament", "heating": "Heating", "heatingonpause": "Heating", "onpause": "Pausing", "fod": "Checking the plate",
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
	j.Stage = stageNames[j.State]
	if j.Stage == "" {
		j.Stage = strings.ReplaceAll(j.State, "_", " ")
	}
	if prep["active"] == true {
		j.State, j.Stage, j.File, j.Active = "preparing", toString(prep["stage"]), toString(prep["file"]), true
		j.Paused = false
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
	if j.State == "complete" {
		j.Progress, j.Remaining, j.Layer = 1, 0, j.Layers
	}
	return j
}

// loadedColors reads the slot colours OpenS1 wrote next to the file when the print started.
func (s *OpenS1Server) loadedColors(rel string) [][3]int {
	full, _, err := s.safeGcodePath(rel)
	if err != nil {
		return nil
	}
	b, err := os.ReadFile(acmPath(full))
	if err != nil {
		return nil
	}
	var doc acmFile
	if json.Unmarshal(b, &doc) != nil {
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
}

// =============================================================================
// Saved first-layer height
// =============================================================================

// The engine works out a new Z offset for every print and forgets live corrections. zTrim
// remembers them: the saved trim is added once per print, when the first layer begins.
type zTrim struct {
	mu      sync.Mutex
	seen    bool // a status has been processed since the daemon started
	inJob   bool
	applied bool
	live    float64 // corrections made during the current print, not saved yet
}

const maxZTrim = 0.20

// tickZTrim runs once a second from the status poll.
func (s *OpenS1Server) tickZTrim() {
	state := s.activePrintState()
	st := s.klipper.GetStatusSnapshot()
	sd, _ := st["virtual_sdcard"].(map[string]any)
	ps, _ := st["print_stats"].(map[string]any)
	layer := int(toFloat(sd["current_layer"]))
	// The engine sets its own Z offset during the start sequence, which would undo an earlier
	// trim. Extruding inside the first layer means that sequence is over.
	started := toFloat(ps["filament_used"]) > 0
	if in, ok := s.preview.Info(s.preview.KeyFor(toString(ps["filename"]))); ok && in.Error == "" {
		started = started && int64(toFloat(sd["file_position"])) >= in.FirstPos
	}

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
		if trim := s.settings.Get().FirstLayerTrim; trim != 0 {
			log.Printf("[ztrim] first layer height %+.3f mm", trim)
			if err := s.klipper.RunGcode(fmt.Sprintf("SET_GCODE_OFFSET Z_ADJUST=%.3f MOVE=1", trim)); err != nil {
				log.Printf("[ztrim] %v", err)
			}
		}
	}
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
			case <-t.C:
				s.tickZTrim()
				s.tickResume()
				s.history.tick()
			}
		}
	}()
}
