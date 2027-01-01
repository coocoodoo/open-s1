package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The ACE Pro turns the spool too little when it pulls filament back. Measured with a camera on
// 2026-12-27: 17 to 26 % of the length stays loose, at every speed (10 to 50 mm/s) and in both modes.
// The engine pulls back 850 mm in one go, so more than 200 mm end up in loose turns, which slip off
// the spool and get caught on the others. A stroke forward pulls the turns tight.
//
// Why: one motor drives the filament and, through rubber rollers, the edge of the spool. The edge goes
// as far as the filament, but the filament lies further in, so less of it is wound up, and the emptier
// the spool is, the more stays loose. No command turns the spool alone.
//
// So unloadSlot pulls back in long pieces, and after each a stroke forward takes up just what is loose
// by then. A turn hangs over the edge when a good 300 mm are pulled in one go, however full the spool is:
// a fuller one leaves less loose, but has less room for it. See windBack. It goes from the toolhead to
// shortly before the sensor in the tube that all slots share (573 mm). The rest is left to the engine,
// which then knows that nothing is loaded, and parks the tip 300 mm before that sensor.
//
// longStrokes are for filament that the engine pulled back by itself. Pulling back again loosens only
// a part of the length, so they get shorter and shorter. Together they are zero: the tip ends where the
// engine parked it. They pass the place where the tubes meet, so nothing else may be loaded, and end well
// before the toolhead (880 mm).
var longStrokes = []int{450, -450, 200, -200, 80, -130, 50}

const (
	windSpeed   = 80   // mm/s
	windWay     = 400  // mm to go back before the engine takes over
	windMost    = 340  // mm in one go, like the engine's own pull, which stays inside the edge
	windEngine  = 348  // mm, what the engine pulls back after that
	windFirst   = 80   // mm, the first stroke forward: the tip has just left the toolhead
	windAhead   = 150  // mm the tip may stand before its parking place, well away from the other slots' way
	windMore    = 1.1  // a stroke forward is that much longer than what should be loose
	windUnknown = 0.32 // share that stays loose when nobody has said how much is on the spool
)

// looseShare is how much of a pulled length stays loose on a 1 kg spool with that much on it, with a
// bit to spare. On 2026-12-27 it was 17 to 26 % on a spool that was a good half full.
func looseShare(grams float64) float64 {
	const edge, full, core = 100.0, 90.0, 48.0 // mm
	r := math.Sqrt(core*core + (full*full-core*core)*clampF(grams/fullSpool, 0, 1))
	return 1 - r/edge + 0.05
}

// windBack plans the way back from the toolhead for a spool that leaves this share of a pull loose:
// the strokes up to where the engine takes over, and those after it.
func windBack(share float64) (pieces, park []int) {
	takeUp := func(loose float64) int { return int(math.Ceil(loose * windMore)) }
	start := 30 + 150*share // of leaving the toolhead
	for n := 2; n <= 12; n++ {
		for pull := windMost / 2; pull <= windMost; pull++ {
			first := min(takeUp(start), windFirst)
			pieces, loose, at := []int{first}, math.Max(0, start-float64(first)), first
			for i := 0; i < n; i++ {
				loose += float64(pull) * share
				back := takeUp(loose)
				pieces, loose, at = append(pieces, -pull, back), 0, at-pull+back
			}
			if at > -windWay {
				continue
			}
			pieces[len(pieces)-2] += -windWay - at // the last pull is a little shorter
			park = []int{takeUp(windEngine * share)}
			if over := park[0] - windAhead; over > 0 {
				again := takeUp(float64(over) * share)
				for park[0]-over+again > windAhead {
					over += 10
					again = takeUp(float64(over) * share)
				}
				park = append(park, -over, again)
			}
			return pieces, park
		}
	}
	return windBack(windUnknown) // not for any share there is
}

// windFor is the plan for the spool in a slot.
func (s *OpenS1Server) windFor(slot int) (pieces, park []int) {
	share := windUnknown
	if g, ok := s.spools.left(strconv.Itoa(slot)); ok {
		share = looseShare(g)
	}
	return windBack(share)
}

const (
	slackSpeed = 40 // mm/s, for longStrokes
	slackCalm  = 4  // seconds without anything going on before a spool is touched
)

var (
	slackUnwind = 8 * time.Second // shorter ones belong to loading, or are our own
	slackReady  = 15 * time.Second
)

// slackWatch knows which spools have a loop, also when the engine pulled the filament back by itself
// at the end of a print.
type slackWatch struct {
	mu    sync.Mutex
	since map[int]time.Time
	loose map[int]bool
	calm  int

	unloading bool   // at the end of a print
	file      string // the print that waits for it, and where
	waitsAt   int64
	endRun    int    // the print, see printRun, whose file had to wait at its end
	endFile   string // the print whose part is finished, and from where in the file
	endAt     int64
}

// partDone reports that a print has reached the place where it only waits for the filament to be
// pulled back. That takes two to three minutes, and the part is finished all the while.
func (w *slackWatch) partDone(file string, pos int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return file != "" && w.endFile == file && pos >= w.endAt
}

func (w *slackWatch) done(slot int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.loose, slot)
	delete(w.since, slot)
}

// look takes in what the slots do and returns a spool with a loop once everything is at rest, or -1.
func (w *slackWatch) look(slots []AceSlot, rest bool, now time.Time) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.loose == nil {
		w.loose, w.since = map[int]bool{}, map[int]time.Time{}
	}
	next := -1
	for _, sl := range slots {
		began, unwinding := w.since[sl.Index]
		switch sl.Status {
		case "unwinding":
			rest = false
			if !unwinding {
				w.since[sl.Index] = now
			}
			continue
		case "ready":
			if unwinding && now.Sub(began) >= slackUnwind {
				w.loose[sl.Index] = true
			}
		case "empty":
			delete(w.loose, sl.Index)
		case "feeding": // takes up the loop
			delete(w.loose, sl.Index)
			rest = false
		default:
			rest = false
		}
		delete(w.since, sl.Index)
		if next < 0 && w.loose[sl.Index] && !sl.Loaded {
			next = sl.Index
		}
	}
	if !rest {
		w.calm = 0
		return -1
	}
	if w.calm++; w.calm < slackCalm {
		return -1
	}
	return next
}

// tickSlack rolls up what is loose as soon as the printer has nothing else to do.
func (s *OpenS1Server) tickSlack() {
	st := s.klipper.GetStatusSnapshot()
	s.unloadAfterPrint(st)
	slots, _, _ := hubState(st)
	drying := false
	for _, b := range aceBoxes(st) {
		on, _, _ := boxDrying(b)
		drying = drying || on
	}
	rest := s.activePrintState() == "" && s.prep.snapshot()["active"] != true && !drying && pathFree(st)
	slot := s.slack.look(slots, rest, time.Now())
	if slot < 0 || !s.settings.Get().TightenSpool || s.busyReason() != "" {
		return
	}
	s.slack.done(slot) // one try
	if !s.prep.beginOwn(fmt.Sprintf("Rolling up slot %d", slot+1), "Taking up loose filament") {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				_ = s.panicked("Rolling up the spool", r)
			}
		}()
		s.rollUp(slot, longStrokes, slackSpeed)
		s.prep.finish(nil)
	}()
}

// pathFree tells whether nothing is in the tube that all slots share.
func pathFree(st map[string]any) bool {
	fh, _ := st["filament_hub"].(map[string]any)
	return !truthy(fh["filament_present"]) && !truthy(fh["tracker_filament_present"]) && parseCurrentFilament(fh["current_filament"]) < 0
}

// rollUp pulls the loose turns of a spool tight. Nothing may be loaded. A loop is no reason to let
// anything else fail, so problems only go to the log.
func (s *OpenS1Server) rollUp(slot int, strokes []int, speed int) {
	if !s.settings.Get().TightenSpool {
		return
	}
	err := s.waitSlotReady(slot)
	if err == nil {
		err = s.klipper.RunGcode(strokeGcode(slot, strokes, speed)) // one script, so that nothing gets in between
	}
	s.slack.done(slot)
	if err != nil {
		log.Printf("[spool] slot %d was not rolled up: %v", slot+1, err)
		return
	}
	log.Printf("[spool] slot %d rolled up", slot+1)
}

func strokeGcode(slot int, strokes []int, speed int) string {
	var b strings.Builder
	for _, mm := range strokes {
		if mm > 0 {
			fmt.Fprintf(&b, "TEST_HUB ACTION=14 COUNT=1 %s LENGTH=%d SPEED=%d\n", slotID(slot), mm, speed)
		} else {
			fmt.Fprintf(&b, "TEST_HUB ACTION=15 COUNT=1 %s LENGTH=%d SPEED=%d MODE=0\n", slotID(slot), -mm, speed)
		}
	}
	return strings.TrimSpace(b.String())
}

// unloadSlot takes the filament of a slot out of the toolhead. The nozzle has to be hot. Whatever goes
// wrong on the way, the engine's own command can still do it.
func (s *OpenS1Server) unloadSlot(slot int) error { return s.unloadSlotAnd(slot, func() {}) }

// unloadSlotAnd calls out as soon as the filament has left the toolhead, before the long way back.
func (s *OpenS1Server) unloadSlotAnd(slot int, out func()) error {
	engine := "UNWIND_FILAMENT " + slotID(slot)
	present, _ := inToolhead(s.poll())
	if !s.settings.Get().TightenSpool || !present {
		return s.klipper.RunGcode(engine)
	}
	err := s.klipper.RunGcode("CUT_FILAMENT")
	if err == nil {
		// The extruder lets go of it slowly while the ACE begins to pull, as the engine does it.
		err = s.klipper.RunGcode(fmt.Sprintf("M83\nG1 E-25 F300\nTEST_HUB ACTION=15 COUNT=1 %s LENGTH=150 SPEED=20 MODE=0", slotID(slot)))
	}
	if err == nil {
		time.Sleep(prepPollInterval)
		if present, _ := inToolhead(s.poll()); present {
			err = errors.New("the filament is still in the toolhead")
		}
	}
	if err != nil {
		log.Printf("[spool] slot %d is not pulled back in pieces: %v", slot+1, err)
		return s.klipper.RunGcode(engine)
	}
	out()
	engine += " CUT=0" // done already
	pieces, park := s.windFor(slot)
	if err := s.klipper.RunGcode(strokeGcode(slot, pieces, windSpeed) + "\n" + engine); err != nil {
		log.Printf("[spool] slot %d: the engine pulls back the rest: %v", slot+1, err)
		if err := s.klipper.RunGcode(engine); err != nil {
			return err
		}
	}
	if s.currentSlot(s.poll()) != slot {
		s.rollUp(slot, park, windSpeed)
	}
	return nil
}

// waitSlotReady waits for the ACE, which goes on for a few seconds after the engine is done.
func (s *OpenS1Server) waitSlotReady(slot int) error {
	for deadline := time.Now().Add(slackReady); ; time.Sleep(prepPollInterval) {
		st := s.poll()
		sl, ok := findSlot(st, slot)
		switch {
		case !ok || sl.Status == "empty":
			return errors.New("there is no filament in it")
		case !pathFree(st):
			return errors.New("there is filament on the way to the nozzle")
		case sl.Status == "ready":
			return nil
		case time.Now().After(deadline):
			return fmt.Errorf("the ACE Pro is still busy (%s)", sl.Status)
		}
	}
}

// The engine pulls the filament back by itself when a print ends, but only if there still is some. So
// a print waits for a moment at its very end, and Open S1 unloads in the meantime. Without Open S1 the
// print goes on after that and ends as ever.
const (
	endWaitFlow = 0.98 // flow factor that the file sets there, to be noticed
	endWaitMark = "; Open S1 unloads the filament here"
	endWait     = 30  // seconds. The file does not go on while a command runs, so this is only for the time in between
	endWaitTemp = 200 // below 170 C the engine leaves the filament in the toolhead, seen on 2026-12-27
)

func endWaitGcode() string {
	return endWaitMark + "\n" + fmt.Sprintf("M104 S%d\nM221 S%.0f\n", endWaitTemp, endWaitFlow*100) + strings.Repeat("G4 P1000\n", endWait) + "M221 S100\nM104 S0\n"
}

var motorsOff = regexp.MustCompile(`(?m)^M(84|18)\b`)

// motorsStayOn takes the slicer's "motors off" out of the end of a print file, by making it a comment.
// With the motors off the engine no longer knows where the head and the plate are. Seen on 2026-12-31:
// it said 4 mm above a cube of 20 mm, and the tune at the end was never played after a real print. Put
// behind the wait instead, it made the engine home once more two minutes after the last line, when
// somebody was taking the part out. Now nothing moves there, and releaseMotors does it in the end.
func motorsStayOn(name string) error {
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	waits, _, err := findEndWait(f)
	if err != nil || waits < 0 {
		return err
	}
	from := max(0, waits-4096)
	b := make([]byte, waits-from+2048)
	n, err := f.ReadAt(b, from)
	if err != nil && err != io.EOF {
		return err
	}
	for _, m := range motorsOff.FindAllIndex(b[:n], -1) {
		if _, err := f.WriteAt([]byte(";"), from+int64(m[0])); err != nil {
			return err
		}
	}
	return nil
}

// releaseMotors switches the motors off after a print whose file no longer does it. The engine may
// have done so itself by then.
func (s *OpenS1Server) releaseMotors(run int) {
	time.Sleep(motorsWait)
	w := &s.slack
	w.mu.Lock()
	ours := w.endRun == run
	w.mu.Unlock()
	th, _ := s.poll()["toolhead"].(map[string]any)
	if !ours || toString(th["homed_axes"]) == "" || s.busyReason() != "" || s.tuneRuns() {
		return
	}
	if err := s.klipper.RunGcode("M84"); err != nil {
		log.Printf("[print] the motors stay on: %v", err)
	}
}

var motorsWait = 5 * time.Second

// findEndWait looks at the end of a print file: where it waits (or -1), and where that belongs.
func findEndWait(f *os.File) (waits, end int64, err error) {
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return -1, 0, err
	}
	from := max(0, size-1<<20) // the slicer writes its settings at the end
	b := make([]byte, size-from)
	if _, err := io.ReadFull(io.NewSectionReader(f, from, size-from), b); err != nil {
		return -1, 0, err
	}
	if i := bytes.LastIndex(b, []byte("\n"+endWaitMark)); i >= 0 {
		return from + int64(i) + 1, 0, nil
	}
	for _, mark := range []string{"\n; EXECUTABLE_BLOCK_END", "\n; CONFIG_BLOCK_START"} {
		if i := bytes.LastIndex(b, []byte(mark)); i >= 0 {
			return -1, from + int64(i) + 1, nil
		}
	}
	return -1, size, nil
}

// waitAtEnd makes a print file wait for unloadAfterPrint.
func (s *OpenS1Server) waitAtEnd(rel string) {
	name := filepath.Join(s.gcodeDir, filepath.FromSlash(rel))
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer f.Close()
	waits, end, err := findEndWait(f)
	if cfg := s.settings.Get(); err != nil || !cfg.TightenSpool && !cfg.FinishTune {
		return
	}
	old := s.preview.KeyFor(rel)
	if waits < 0 {
		if err := insertInFile(f, name, end, "\n"+endWaitGcode()); err != nil {
			log.Printf("[spool] the print does not wait at its end: %v", err) // the engine unloads
			return
		}
	}
	_ = f.Close()
	if err := motorsStayOn(name); err != nil {
		log.Printf("[spool] the motors go off before the tune: %v", err)
	}
	s.preview.Rekey(old, s.preview.KeyFor(rel))
}

func (s *OpenS1Server) unloadAfterPrint(st map[string]any) {
	ps, _ := st["print_stats"].(map[string]any)
	sd, _ := st["virtual_sdcard"].(map[string]any)
	gm, _ := st["gcode_move"].(map[string]any)
	file := toString(ps["filename"])
	// The state is not always "printing" there: after a file that only loads filament it is "heating".
	state := s.activePrintState()
	if state == "" {
		// No print: what is remembered belongs to the one before. A file of the same name that is
		// printed next, a part that was sliced again for example, was judged by the place where
		// the older one ended, and both screens said "Print is done" long before it was.
		w := &s.slack
		w.mu.Lock()
		if !w.unloading {
			w.file, w.endFile = "", ""
		}
		w.mu.Unlock()
		return
	}
	if strings.HasPrefix(state, "paus") || strings.HasPrefix(state, "cancel") || file == "" || ownJob(file) || math.Abs(toFloat(gm["extrude_factor"])-endWaitFlow) > 0.001 {
		return
	}
	slot := s.currentSlot(st)
	present, _ := inToolhead(st)
	unload := s.settings.Get().TightenSpool && slot >= 0 && present
	w, run := &s.slack, s.printRun()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.unloading || !unload && !s.tuneIsDue() {
		return
	}
	if w.file != file { // the user may have chosen the same factor, so the place counts, too
		w.file, w.waitsAt = file, -1
		if f, err := os.Open(filepath.Join(s.gcodeDir, filepath.FromSlash(file))); err == nil {
			w.waitsAt, _, _ = findEndWait(f)
			f.Close()
		}
	}
	if w.waitsAt < 0 || int64(toFloat(sd["file_position"])) < w.waitsAt {
		return
	}
	w.unloading, w.endRun = true, run
	w.endFile, w.endAt = file, w.waitsAt
	go func() {
		if unload {
			log.Printf("[spool] the print is done, slot %d is unloaded", slot+1)
			if err := s.unloadSlotAnd(slot, func() { s.tuneAtEnd(false) }); err != nil {
				log.Printf("[spool] left to the engine: %v", err)
			}
		} else {
			s.tuneAtEnd(true)
		}
		_ = s.klipper.RunGcode("M104 S0")
		w.mu.Lock()
		w.unloading, w.file = false, ""
		w.mu.Unlock()
	}()
}
