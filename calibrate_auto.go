package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Automatic calibration. Before each print Open S1 works out what is needed and does only that:
//
//	level      the area of this print and of the purge line, every time
//	flow       pressure in the nozzle, once for each filament and nozzle
//	vibration  the frame, the first time and then now and then
//
// All of it can be turned off, left out for one print, or skipped while it runs. The engine
// cannot interrupt a measurement, so skipping finishes the current one and leaves out the rest.

const (
	calAuto   = "auto"
	calSkip   = "skip"
	calManual = "manual" // only what is switched on under "always"
)

type calStep struct {
	ID      string `json:"id"` // vibration, level or flow
	Title   string `json:"title"`
	Why     string `json:"why"`
	Minutes int    `json:"minutes"`
}

type meshArea struct{ MinX, MinY, MaxX, MaxY float64 }

func (m meshArea) covers(o meshArea) bool {
	return m.MinX <= o.MinX+1 && m.MinY <= o.MinY+1 && m.MaxX >= o.MaxX-1 && m.MaxY >= o.MaxY-1
}

const (
	meshMargin  = 8.0
	purgeMinX   = 89.0 // the purge line at the back is printed in every job
	purgeMaxX   = 159.0
	meshWorst   = 2.5 // mm; a real bed is never that far off
	shaperEvery = 60 * 24 * time.Hour
	shaperHours = 100.0
	minutesVib  = 2
	minutesFlow = 4
)

// areaFor is what has to be measured for a print: the parts and the purge line. Outside the
// measured area the engine continues with the height at its edge, and on a tilted bed the nozzle
// would scrape there.
func areaFor(fp PrintFootprint) meshArea {
	full := meshArea{probeSafeLo, probeSafeLo, probeSafeHi, probeSafeHi}
	if !fp.HasBounds || fp.MaxX <= fp.MinX || fp.MaxY <= fp.MinY {
		return full
	}
	return meshArea{
		MinX: clampF(math.Min(fp.MinX, purgeMinX)-meshMargin, probeSafeLo, probeSafeHi),
		MaxX: clampF(math.Max(fp.MaxX, purgeMaxX)+meshMargin, probeSafeLo, probeSafeHi),
		MinY: clampF(math.Min(fp.MinY, homeY)-meshMargin, probeSafeLo, probeSafeHi-40), // with the homing point, see measureBed
		MaxY: probeSafeHi,
	}
}

// meshPlan keeps the point spacing of the user's own grid, so a smaller area takes less time but
// is measured just as finely.
func meshPlan(a meshArea, grid int) (cmd string, points int) {
	grid = min(max(grid, 7), 9) // at most 38 mm between two points
	spacing := (probeSafeHi - probeSafeLo) / float64(grid-1)
	count := func(span float64) int { return min(max(int(math.Ceil(span/spacing-0.05))+1, 3), 9) }
	nx, ny := count(a.MaxX-a.MinX), count(a.MaxY-a.MinY)
	algorithm := "lagrange" // for 3 points; it cannot handle more than 6
	if max(nx, ny) > 6 || min(nx, ny) >= 4 {
		nx, ny, algorithm = max(nx, 4), max(ny, 4), "bicubic"
	}
	// Without ADAPTIVE=1: with it the engine would use an area remembered from an earlier print.
	return fmt.Sprintf("BED_MESH_CALIBRATE MESH_MIN=%.1f,%.1f MESH_MAX=%.1f,%.1f PROBE_COUNT=%d,%d ALGORITHM=%s",
		a.MinX, a.MinY, a.MaxX, a.MaxY, nx, ny, algorithm), nx * ny
}

// jobSpool is the filament a tool of the file prints with.
type jobSpool struct {
	spool
	Tool  int
	Ratio float64 // amount of plastic the slicer already allowed for
	Test  bool    // a flow test must print with exactly the amounts in the file
}

// jobSpools lists the filaments of a print by ACE slot; -1 is the external spool.
func jobSpools(a *GcodeAnalysis, slots []AceSlot, mapping map[int]int, nozzle float64) map[int]jobSpool {
	out := map[int]jobSpool{}
	add := func(slot, tool int, sp spool) {
		if sp.Type == "" && len(a.FilamentTypes) > 0 {
			sp.Type = a.FilamentTypes[min(tool, len(a.FilamentTypes)-1)]
		}
		sp.Nozzle, sp.Temp = nozzle, a.toolTemp(tool)
		ratio := 1.0
		if len(a.FlowRatios) > 0 {
			ratio = a.FlowRatios[min(tool, len(a.FlowRatios)-1)]
		}
		if ratio < 0.5 || ratio > 1.5 {
			ratio = 1
		}
		out[slot] = jobSpool{sp, tool, ratio, a.FlowTest}
	}
	for tool, slot := range mapping {
		for _, sl := range slots {
			if sl.Index == slot {
				add(slot, tool, spool{Type: sl.Type, Color: sl.Color})
			}
		}
	}
	if len(out) == 0 {
		// One spool on the holder, whichever filament of the slicer the file names.
		tool := a.startTool()
		var c [3]int
		if len(a.FilamentColors) > 0 {
			c = a.FilamentColors[min(tool, len(a.FilamentColors)-1)]
		}
		add(-1, tool, spool{Color: c, External: true})
	}
	return out
}

// flowPossible: the engine leaves out soft filament and PVA.
func flowPossible(kind string) bool {
	k := strings.ToUpper(kind)
	return !strings.Contains(k, "TPU") && !strings.Contains(k, "PVA")
}

func (s *OpenS1Server) printHours() float64 {
	if s.hms == nil {
		return 0
	}
	s.hms.mu.Lock()
	defer s.hms.mu.Unlock()
	return s.hms.stats.TotalPrintHours
}

// shaperDue reports whether the frame should be measured, and why.
func (s *OpenS1Server) shaperDue() (bool, string) {
	var last ShaperCal
	s.cal.read(func(d *calData) { last = d.Shaper })
	if last.At == 0 {
		c := s.savedConfig("input_shaper")
		fx, _ := strconv.ParseFloat(c["shaper_freq_x"], 64)
		fy, _ := strconv.ParseFloat(c["shaper_freq_y"], 64)
		if fx == 0 || fy == 0 || fx == 60 && fy == 60 {
			return true, "Never measured on this printer"
		}
		// Measured before Open S1 kept track of it: count from now.
		s.cal.update(func(d *calData) {
			d.Shaper = ShaperCal{At: time.Now().Unix(), Hours: s.printHours(), X: fmt.Sprintf("%.1f Hz", fx), Y: fmt.Sprintf("%.1f Hz", fy)}
		})
		return false, ""
	}
	if h := s.printHours() - last.Hours; h >= shaperHours {
		return true, fmt.Sprintf("%.0f print hours since the last time", h)
	}
	if age := time.Since(time.Unix(last.At, 0)); time.Now().Year() >= 2025 && last.At > 1735689600 && age > shaperEvery {
		return true, fmt.Sprintf("Last done %d days ago", int(age.Hours()/24))
	}
	return false, ""
}

// calibrationPlan decides what to do before a print.
func (s *OpenS1Server) calibrationPlan(a *GcodeAnalysis, fp PrintFootprint, spools map[int]jobSpool, mode string) []calStep {
	cfg := s.settings.Get()
	steps := []calStep{}
	if mode == calSkip {
		return steps
	}
	// The first open engines had no flow test and no vibration test.
	needs := map[string]string{"flow": "flow", "flow_engine": "flow", "vibration": "vibration"}
	add := func(id, title, why string, minutes int) {
		if test := needs[id]; test != "" && !s.engineCan(test) {
			return
		}
		steps = append(steps, calStep{id, title, why, minutes})
	}
	level := func(why string) {
		if nodes, _ := s.bedCheckNodes(fp, a.BedTemp); len(nodes) > 0 { // 3 seconds for each touch
			minutes := 1 + len(nodes)/20
			if cfg.CleanNozzle {
				minutes += 2
			}
			add("level", "Bed check", "The bed was measured at this temperature before. A few touches show whether that still fits", minutes)
			return
		}
		// Seen on the printer: 6 seconds for each point, and it measures the whole grid even when it
		// is asked for a smaller area in the command. It takes an area from a job of its own.
		title, minutes := "Bed leveling", 1+cfg.MeshGridSize*cfg.MeshGridSize/10
		if n, _ := s.areaPlan(bedArea{areaFor(fp), printSlot(spools)}); n > 0 {
			title, minutes = "Bed leveling under the part", 1+n/10
		}
		if cfg.CleanNozzle {
			minutes += 2
		}
		add("level", title, why, minutes)
	}
	if mode == calManual { // what the user switched on, before every print
		if cfg.PrintVibrationCal {
			add("vibration", "Vibration", "Before every print", minutesVib)
		}
		if cfg.PrintAutoLevel {
			add("fullbed", "Bed leveling", "The whole bed, before every print", 10)
		} else if cfg.AdaptiveMeshEnabled {
			level("Under this print, every time")
		}
		if cfg.PrintFlowCal {
			add("flow_engine", "Flow", "Before every print, by the printer itself", minutesFlow*len(spools))
		}
		return steps
	}

	if cfg.AutoVibration {
		if due, why := s.shaperDue(); due {
			add("vibration", "Vibration", why, minutesVib)
		}
	}
	if cfg.AutoLevel {
		level("Every time, so that the first layer sticks")
	}
	if cfg.AutoFlow && !a.SetsPressure {
		if unknown := s.unknownFlow(spools); len(unknown) > 0 {
			var names []string
			for _, slot := range unknown {
				names = append(names, nonEmpty(spools[slot].Type, "filament"))
			}
			add("flow", "Flow", "New filament: "+strings.Join(names, ", "), minutesFlow*len(unknown))
		}
	}
	return steps
}

func planHas(steps []calStep, id string) bool {
	for _, st := range steps {
		if st.ID == id {
			return true
		}
	}
	return false
}

// =============================================================================
// Before the print
// =============================================================================

var errCalSkipped = errors.New("calibration skipped")

// requestSkip leaves out the calibration steps that have not started yet.
func (p *printPrep) requestSkip() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.busy || !p.canSkip || p.skipped {
		return false
	}
	p.skipped = true
	return true
}

func (p *printPrep) isSkipped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.skipped
}

func (p *printPrep) note(text string) {
	p.mu.Lock()
	p.notes = append(p.notes, text)
	p.mu.Unlock()
	log.Printf("[print] %s", text)
}

func (p *printPrep) allowSkip(on bool) {
	p.mu.Lock()
	p.canSkip = on
	p.mu.Unlock()
}

// calStage starts a step, or reports that the user cancelled or skipped.
func (p *printPrep) calStage(stage string) error {
	if err := p.setStage(stage); err != nil {
		return err
	}
	if p.isSkipped() {
		return errCalSkipped
	}
	return nil
}

// calibrateBeforePrint runs the planned steps one after the other.
func (s *OpenS1Server) calibrateBeforePrint(steps []calStep, a *GcodeAnalysis, spools map[int]jobSpool, area meshArea, fp PrintFootprint) error {
	s.prep.allowSkip(true)
	defer s.prep.allowSkip(false)
	if planHas(steps, "flow") || planHas(steps, "flow_engine") {
		if err := s.setFlowMode(planHas(steps, "flow_engine")); err != nil {
			return err
		}
	}
	level := planHas(steps, "level")
	if level && a.BedTemp > 0 {
		if err := s.prep.calStage("Heating the bed"); err != nil {
			return err
		}
		// 140 C softens residue on the nozzle (it is the probe) without oozing.
		if err := s.klipper.RunGcode(fmt.Sprintf("M140 S%.0f\nM104 S140", a.BedTemp)); err != nil {
			return errors.New(ExplainEngineError(err))
		}
	}
	if planHas(steps, "vibration") { // while the bed heats
		if err := s.measureVibration(); err != nil {
			if errors.Is(err, errPrepCancelled) || errors.Is(err, errCalSkipped) {
				return err
			}
			s.prep.note("Vibration could not be measured: " + ExplainEngineError(err)) // the old values still work
		}
	}
	// Flow first: it pushes out plastic, and the print has to start with the nozzle as clean as it was
	// for leveling.
	if planHas(steps, "flow") {
		if err := s.measureFlowForPrint(spools, a.BedTemp, planHas(steps, "vibration")); err != nil {
			return err
		}
	}
	if level {
		return s.levelForPrint(a, area, fp, printSlot(spools))
	}
	return nil
}

// levelForPrint checks the saved bed map or measures the bed, under the part where that can be done.
// slot is the ACE slot the print begins with.
func (s *OpenS1Server) levelForPrint(a *GcodeAnalysis, area meshArea, fp PrintFootprint, slot int) error {
	cmd, _ := meshPlan(area, s.settings.Get().MeshGridSize)
	return s.measureBed("Leveling the bed", cmd, s.residueTemp(a.NozzleTemp), a.BedTemp, &fp, &bedArea{area, slot})
}

var reMeshArea = regexp.MustCompile(`MESH_MIN=([\d.]+),([\d.]+) MESH_MAX=([\d.]+),([\d.]+)`)

// noteMesh remembers which part of the bed was measured last, whoever asked for it.
func (s *OpenS1Server) noteMesh(script string) {
	i := strings.LastIndex(strings.ToUpper(script), "BED_MESH_CALIBRATE")
	if i < 0 {
		return
	}
	var area *meshArea // nil: the whole bed
	if m := reMeshArea.FindStringSubmatch(strings.ToUpper(script[i:])); m != nil {
		area = &meshArea{firstFloat(m[1]), firstFloat(m[2]), firstFloat(m[3]), firstFloat(m[4])}
	}
	s.cal.update(func(d *calData) { d.MeshArea = area })
}

func (s *OpenS1Server) waitForBed(target float64) error {
	if target <= 0 {
		return nil
	}
	deadline := time.Now().Add(bedHeatTimeout)
	for {
		if err := s.prep.calStage(fmt.Sprintf("Heating the bed to %.0f°C", target)); err != nil {
			return err
		}
		bed, _ := s.klipper.GetStatusSnapshot()["heater_bed"].(map[string]any)
		if toFloat(bed["temperature"]) >= target-1 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the bed did not reach %.0f°C in time", target)
		}
		time.Sleep(prepPollInterval)
	}
}

var reShaperResult = regexp.MustCompile(`(?i)Recommended shaper_type_([xy]) = (\w+), shaper_freq_[xy] = ([\d.]+)`)

// measureVibration saves the result only when it makes sense. SHAPER_CALIBRATE puts it to use at
// once, so a bad one is replaced by the values from before.
func (s *OpenS1Server) measureVibration() error {
	before := s.savedConfig("input_shaper")
	restore := fmt.Sprintf("SET_INPUT_SHAPER SHAPER_FREQ_X=%s SHAPER_FREQ_Y=%s SHAPER_TYPE_X=%s SHAPER_TYPE_Y=%s",
		nonEmpty(before["shaper_freq_x"], "60"), nonEmpty(before["shaper_freq_y"], "60"), nonEmpty(before["shaper_type_x"], "mzv"), nonEmpty(before["shaper_type_y"], "mzv"))
	begin := float64(time.Now().Unix()) - 1
	for i, axis := range []string{"x", "y"} {
		// Half a measurement is not saved, and it does not stay in use either: the first axis
		// was put to use when it was measured, unchecked, and a skip or a stop here left it so.
		half := func(err error) error {
			if i > 0 {
				if rerr := s.klipper.RunGcode(restore); rerr != nil {
					log.Printf("[calibrate] the vibration values from before could not be put back: %v", rerr)
				}
			}
			return err
		}
		if err := s.prep.calStage(fmt.Sprintf("Measuring vibration, %d of 2", i+1)); err != nil {
			return half(err)
		}
		cmd := "SHAPER_CALIBRATE AXIS=" + axis
		if i == 0 {
			cmd = "G28\n" + cmd
		}
		if err := s.klipper.RunGcode(cmd); err != nil {
			return half(err)
		}
	}
	got := map[string]string{}
	for _, l := range s.klipper.GetGcodeLog(0) {
		if m := reShaperResult.FindStringSubmatch(l.Message); m != nil && l.Time >= begin {
			got[strings.ToLower(m[1])] = m[3] + " Hz " + m[2]
		}
	}
	plausible := func() bool {
		for _, v := range got {
			if f := firstFloat(v); f < 20 || f > 139 {
				return false
			}
		}
		return true
	}
	if plausible() {
		if err := s.klipper.RunGcode("SAVE_CONFIG"); err != nil {
			return err
		}
		if err := s.shareShaper(); err != nil {
			log.Printf("[calibrate] the vibration values were not kept for Anycubic's engine: %v", err)
		}
		if len(got) == 0 { // the engine did not say; read what it saved
			now := s.savedConfig("input_shaper")
			for _, axis := range []string{"x", "y"} {
				got[axis] = now["shaper_freq_"+axis] + " Hz " + now["shaper_type_"+axis]
			}
		}
	}
	if !plausible() {
		if err := s.klipper.RunGcode(restore); err != nil {
			return err
		}
		return errors.New("the result was not plausible, the earlier values are kept")
	}
	s.cal.update(func(d *calData) {
		d.Shaper = ShaperCal{At: time.Now().Unix(), Hours: s.printHours(), X: got["x"], Y: got["y"]}
	})
	return nil
}

// shareShaper hands the vibration values the open engine has just saved to Anycubic's engine as
// well. The open engine works in a folder of its own, with a copy of the settings that is made
// anew at every switch, so without this its measurement would be gone after the next one. The
// frame of the printer is the same for both.
func (s *OpenS1Server) shareShaper() error {
	if s.whichEngine() != "open" {
		return nil
	}
	const name, section = "printer_mutable.cfg", "input_shaper"
	read := func(path string) (map[string]any, error) {
		doc := map[string]any{}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("%s: %v", path, err)
		}
		return doc, nil
	}
	from, err := read(filepath.Join(s.openEngineDir(), name))
	if err != nil {
		return err
	}
	values, _ := from[section].(map[string]any)
	if len(values) == 0 {
		return errors.New("the open engine saved none")
	}
	path := filepath.Join(filepath.Dir(s.printerCfg), name)
	to, err := read(path)
	if errors.Is(err, os.ErrNotExist) {
		to = map[string]any{}
	} else if err != nil {
		return err // not a file to write over
	}
	old, _ := to[section].(map[string]any)
	if old == nil {
		old = map[string]any{}
	}
	for k, v := range values {
		old[k] = v
	}
	to[section] = old
	raw, err := json.Marshal(to)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, raw)
}

// =============================================================================
// Web
// =============================================================================

func (s *OpenS1Server) registerAutoCalibrationRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/calibration/skip", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if !s.prep.requestSkip() {
			s.writeError(w, http.StatusConflict, "there is nothing to skip right now")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("/opens1/filaments", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodDelete:
			s.cal.forget(r.URL.Query().Get("key"))
		case http.MethodPost:
			var body struct {
				Key   string  `json:"key"`
				Flow  float64 `json:"flow"`
				Again bool    `json:"measure_again"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Flow != 0 && (body.Flow < 0.8 || body.Flow > 1.2) {
				s.writeError(w, http.StatusBadRequest, "the flow must be between 80 and 120 percent")
				return
			}
			if body.Again {
				s.cal.measureAgain(body.Key)
				break
			}
			s.cal.update(func(d *calData) {
				if f := d.Filaments[body.Key]; f != nil {
					f.Flow, f.FlowAt = body.Flow, time.Now().Unix()
				}
			})
		}
		var shaper ShaperCal
		s.cal.read(func(d *calData) { shaper = d.Shaper })
		s.writeJSON(w, http.StatusOK, map[string]any{"filaments": s.cal.list(), "shaper": shaper, "outer_accel": s.outerAccel()})
	})
	s.registerFlowTestRoutes(mux)
	s.registerLayerTestRoutes(mux)
	s.registerGhostTestRoutes(mux)
}
