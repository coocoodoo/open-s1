package main

import (
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Measuring how the pressure in the nozzle behaves (pressure advance, "K").
//
// The engine pushes plastic past the load cell and calculates K. Left to itself it does that
// inside the print, once, and forgets the result when the next print starts. In its "dynamic"
// mode it does not even report the value. So Open S1 measures before the print, in the mode that
// can be read, until two measurements agree, and keeps the result for that filament.

const (
	flowMarker  = 0.00913 // a value no measurement gives: the engine rounds to 0.001
	flowMaxRuns = 4
	kLowest     = 0.004 // outside this range a measurement cannot be right
	kHighest    = 0.110
)

var (
	errFlowUnread   = errors.New("the printer gave no result")
	errFlowUnstable = errors.New("the measurements did not agree")
)

func kAgree(a, b float64) bool { return math.Abs(a-b) <= math.Max(0.003, 0.2*math.Max(a, b)) }

func (s *OpenS1Server) livePressure() float64 {
	ext, _ := s.klipper.GetStatusSnapshot()["extruder"].(map[string]any)
	return toFloat(ext["pressure_advance"])
}

// readFlowResult gets the last measurement out of the engine. After a successful one the engine
// ignores the value given with M900 and sets the measured one instead.
func (s *OpenS1Server) readFlowResult(before float64) (float64, error) {
	s.klipper.pollOnce()
	direct := s.livePressure()
	if err := s.klipper.RunGcode(fmt.Sprintf("M900 K%.5f", flowMarker)); err != nil {
		return 0, err
	}
	s.klipper.pollOnce()
	if k := s.livePressure(); math.Abs(k-flowMarker) > 0.00005 {
		return k, nil
	}
	if math.Abs(direct-before) > 0.00005 { // the engine fell back to an average value
		return direct, nil
	}
	return 0, nil
}

// measureFlow measures the filament in the nozzle until two results agree and saves the value.
func (s *OpenS1Server) measureFlow(sp spool, bed float64) (float64, error) {
	usual := defaultK(sp.Nozzle)
	if f, ok := s.cal.filament(sp.key()); ok && f.K > 0 {
		usual = f.K
	}
	defer func() { // never leave the marker behind
		if s.livePressure() == 0 || math.Abs(s.livePressure()-flowMarker) < 0.00005 {
			_ = s.klipper.RunGcode(fmt.Sprintf("M900 K%.5f", usual))
		}
	}()
	var got []float64
	for run := 1; run <= flowMaxRuns; run++ {
		if err := s.prep.calStage(fmt.Sprintf("Measuring flow of %s, %d", nonEmpty(sp.Type, "the filament"), run)); err != nil {
			return 0, err
		}
		before := s.livePressure()
		if err := s.klipper.RunGcode(fmt.Sprintf("PA_AUTO_CALIBRATE USE_ACE=0 EXTRUDERTEMP=%.0f BEDTEMP=%.0f", sp.Temp, bed)); err != nil {
			if s.prep.isCancelled() {
				return 0, errPrepCancelled
			}
			return 0, errors.New(ExplainEngineError(err))
		}
		k, err := s.readFlowResult(before)
		if err != nil {
			return 0, err
		}
		log.Printf("[calibrate] flow run %d: K=%.4f", run, k)
		if k < kLowest || k > kHighest {
			if len(got) == 0 && run == 2 {
				return 0, errFlowUnread
			}
			continue
		}
		for _, earlier := range got {
			if kAgree(k, earlier) {
				usual = math.Round((k+earlier)/2*1e4) / 1e4
				s.cal.setK(sp, usual, []float64{earlier, k})
				return usual, nil
			}
		}
		got = append(got, k)
	}
	if len(got) == 0 {
		return 0, errFlowUnread
	}
	return 0, errFlowUnstable
}

// measureFlowForPrint loads and measures each filament of a print that is not known yet. The
// first one to be printed comes last, so that it stays in the nozzle.
func (s *OpenS1Server) measureFlowForPrint(spools map[int]jobSpool, bed float64, homed bool) error {
	for _, slot := range s.unknownFlow(spools) {
		sp := spools[slot]
		if err := s.prep.calStage("Preparing to measure flow"); err != nil {
			return err
		}
		if !homed {
			if err := s.klipper.RunGcode("G28"); err != nil {
				return errors.New(ExplainEngineError(err))
			}
			homed = true
		}
		var k float64
		var err error
		if slot >= 0 {
			k, err = s.measureSlot(sp.spool, slot, bed)
			if herr := s.klipper.RunGcode(fmt.Sprintf("M140 S%.0f", bed)); herr != nil && err == nil { // the job switched it off
				err = herr
			}
		} else {
			k, err = s.measureFlow(sp.spool, bed)
		}
		switch {
		case errors.Is(err, errNotLoaded):
			// Not a reason to stop: the engine tries again itself when the print starts.
			s.prep.note(fmt.Sprintf("Flow was not measured, slot %d could not be loaded before the print", slot+1))
			return nil
		case errors.Is(err, errPrepCancelled), errors.Is(err, errCalSkipped):
			return err
		case err != nil:
			s.prep.note(fmt.Sprintf("Flow of %s was not measured, the usual value is used: %v", nonEmpty(sp.Type, "this filament"), err))
		default:
			s.prep.note(fmt.Sprintf("Flow of %s measured and saved: %.3f", nonEmpty(sp.Type, "this filament"), k))
		}
	}
	return nil
}

// unknownFlow lists the slots whose filament has no saved value, the first to be printed last.
func (s *OpenS1Server) unknownFlow(spools map[int]jobSpool) []int {
	var out []int
	for slot, sp := range spools {
		if !flowPossible(sp.Type) || sp.Temp < 170 {
			continue
		}
		if f, ok := s.cal.filament(sp.key()); !ok || f.K == 0 {
			out = append(out, slot)
		}
	}
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if spools[out[j]].Tool > spools[out[i]].Tool {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

var reDynamicPA = regexp.MustCompile(`(?mi)^(\s*enable_dyna_PA\s*[:=]\s*)(\w+)`)

// setFlowMode switches the engine between the mode Open S1 can read (dynamic off) and Anycubic's
// own one. The engine reads the setting only when it starts, so a change restarts it; that
// happens once. The mode the printer came with is restored when the user goes back to it.
func (s *OpenS1Server) setFlowMode(dynamic bool) error {
	b, err := os.ReadFile(s.printerCfg)
	if err != nil {
		return err
	}
	m := reDynamicPA.FindSubmatch(b)
	if m == nil || strings.EqualFold(string(m[2]), "true") == dynamic {
		return nil
	}
	if dynamic {
		ours := false
		s.cal.read(func(d *calData) { ours = d.DynamicOff })
		if !ours {
			return nil // the user's own choice
		}
	}
	if err := s.prep.setStage("Setting up flow measurement, only once"); err != nil {
		return err
	}
	_ = os.WriteFile(s.printerCfg+".bak", b, 0644)
	if err := writeFileAtomic(s.printerCfg, reDynamicPA.ReplaceAll(b, []byte(fmt.Sprintf("${1}%t", dynamic)))); err != nil {
		return err
	}
	s.cal.update(func(d *calData) { d.DynamicOff = !dynamic })
	return s.restartEngine()
}

// runCalibration is the manual way: started from a calibration page. A nil slot means the filament
// that is loaded.
func (s *OpenS1Server) runCalibration(kind string, slot *int, material string, temp float64) error {
	if kind == "vibration" {
		return s.runTask("Vibration calibration", "Getting ready", true, func() (string, error) {
			if err := s.measureVibration(); err != nil {
				return "", err
			}
			var now ShaperCal
			s.cal.read(func(d *calData) { now = d.Shaper })
			return fmt.Sprintf("X %s, Y %s. The values are saved, and every print uses them against ringing.", now.X, now.Y), nil
		})
	}
	if slot == nil {
		cur := s.currentSlot(s.klipper.GetStatusSnapshot())
		if cur < 0 && material == "" {
			return errFlowNoSource
		}
		slot = &cur
	}
	return s.startFlowCalibration(*slot, material, temp)
}

// =============================================================================
// During the print
// =============================================================================

const noSlot = -99

// jobCal follows one print and sets the saved values of whichever filament is in the nozzle.
type jobCal struct {
	mu      sync.Mutex
	active  bool
	started bool
	looked  bool // for a print from before a restart
	spools  map[int]jobSpool
	keepK   bool      // the file or the engine sets pressure advance itself
	slot    int       // whose values are set; noSlot before the first layer
	wantK   float64   // to check that the engine took it
	checkAt time.Time // when to look; zero while the engine has not got to the command yet
}

func defaultK(nozzle float64) float64 {
	if nozzle >= 0.55 {
		return 0.020
	}
	return 0.030
}

func (s *OpenS1Server) currentSlot(status map[string]any) int {
	fh, _ := status["filament_hub"].(map[string]any)
	if fh == nil || truthy(fh["ext_spool"]) {
		return -1
	}
	return parseCurrentFilament(fh["current_filament"])
}

// beginJobCal remembers the filaments of the print that is about to start.
func (s *OpenS1Server) beginJobCal(file string, a *GcodeAnalysis, spools map[int]jobSpool, engineMeasures bool) error {
	j := &s.job
	j.mu.Lock()
	j.looked = true
	j.active, j.started, j.spools, j.keepK, j.slot, j.wantK = true, false, spools, a.SetsPressure || engineMeasures, noSlot, 0
	keep := j.keepK
	j.mu.Unlock()
	s.cal.update(func(d *calData) { d.Job = &savedJob{file, spools, keep} })
	first, found := jobSpool{Ratio: 1}, false
	for _, sp := range spools {
		if !found || sp.Tool < first.Tool {
			first, found = sp, true
		}
	}
	cmd := fmt.Sprintf("M221 S%.1f", s.flowPercent(first))
	if f, ok := s.cal.filament(first.key()); ok && f.K > 0 && !keep {
		cmd += fmt.Sprintf("\nM900 K%.5f", f.K)
	}
	return s.klipper.RunGcode(cmd)
}

func (s *OpenS1Server) endJobCal() {
	s.job.mu.Lock()
	s.job.active = false
	s.job.mu.Unlock()
	s.cal.update(func(d *calData) { d.Job = nil })
}

// continueJob picks up a print that was running before Open S1 or the printer was restarted.
func (j *jobCal) continueJob(saved *savedJob, file string) {
	j.looked = true
	if saved == nil || file == "" || path.Base(saved.File) != path.Base(file) {
		return
	}
	j.active, j.started, j.spools, j.keepK, j.slot, j.wantK = true, true, saved.Spools, saved.KeepK, noSlot, 0
	log.Printf("[calibrate] going on with the values for %s", file)
}

// flowPercent is the M221 value that gives the tested amount of plastic, whatever the slicer
// already allowed for.
func (s *OpenS1Server) flowPercent(sp jobSpool) float64 {
	flow := s.cal.flowFor(sp.spool)
	if flow <= 0 || sp.Ratio <= 0 || sp.Test {
		return 100
	}
	return clampF(flow/sp.Ratio*100, 80, 120)
}

// tickCalibration runs once a second.
func (s *OpenS1Server) tickCalibration() {
	j := &s.job
	j.mu.Lock()
	defer j.mu.Unlock()
	st := s.klipper.GetStatusSnapshot()
	state := s.activePrintState()
	if !j.active && !j.looked && state != "" {
		var saved *savedJob
		s.cal.read(func(d *calData) { saved = d.Job })
		ps, _ := st["print_stats"].(map[string]any)
		j.continueJob(saved, toString(ps["filename"]))
	}
	if !j.active {
		return
	}
	if state == "" {
		if j.started {
			j.active = false
			s.cal.update(func(d *calData) { d.Job = nil })
		}
		return
	}
	j.started = true
	slot := s.currentSlot(st)
	sp, known := j.spools[slot]
	live := s.livePressure()
	if j.wantK > 0 && !j.checkAt.IsZero() && time.Now().After(j.checkAt) {
		if math.Abs(live-j.wantK) > 0.002 {
			s.prep.note(fmt.Sprintf("The printer kept its own flow value, %.3f instead of %.3f", live, j.wantK))
		}
		j.wantK = 0
	}
	if state != "printing" || !known || j.slot == slot {
		return
	}
	// Wait for the first layer: the start sequence may set both values itself. Afterwards only a
	// change of filament sets them again, because the user may adjust them by hand.
	sd, _ := st["virtual_sdcard"].(map[string]any)
	ps, _ := st["print_stats"].(map[string]any)
	if toFloat(ps["filament_used"]) <= 0 || toFloat(sd["current_layer"]) < 1 && toFloat(sd["total_layer"]) > 0 {
		return
	}
	j.slot = slot
	var cmd []string
	if f, ok := s.cal.filament(sp.key()); ok && f.K > 0 && !j.keepK && math.Abs(live-f.K) > 0.0003 {
		cmd = append(cmd, fmt.Sprintf("M900 K%.5f", f.K))
		j.wantK, j.checkAt = f.K, time.Time{}
	}
	gm, _ := st["gcode_move"].(map[string]any)
	if want := s.flowPercent(sp); math.Abs(toFloat(gm["extrude_factor"])*100-want) > 0.2 {
		cmd = append(cmd, fmt.Sprintf("M221 S%.1f", want))
	}
	if len(cmd) == 0 {
		return
	}
	log.Printf("[calibrate] slot %d: %s", slot+1, strings.Join(cmd, " "))
	want := j.wantK
	go func() { // in the background: the engine answers only when it gets to it
		err := s.klipper.RunGcode(strings.Join(cmd, "\n"))
		if err != nil {
			log.Printf("[calibrate] %v", err)
		}
		// In the middle of a filament change the engine gets to it minutes later. Looking before
		// that said "the printer kept its own flow value" about a value it had not been given yet.
		j.mu.Lock()
		if j.wantK == want && want > 0 {
			if err != nil {
				j.wantK = 0
			} else {
				j.checkAt = time.Now().Add(3 * prepPollInterval)
			}
		}
		j.mu.Unlock()
	}()
}
