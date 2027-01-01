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
	"strings"
	"sync"
	"time"
)

// Things that take a while, such as leveling the bed or loading a spool. They run one at a time in
// the background, the home page shows what is going on, and at the end a message says how it went.
// The message stays on the touchscreen and in the browser until somebody confirms it.

// Notice is a message that has to be confirmed. Confirming it in one place removes it everywhere.
type Notice struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
	OK    bool   `json:"ok"`
	Page  string `json:"page,omitempty"`  // offers a button to this page: "flowtest", "layertest", "ghosttest"
	Print bool   `json:"print,omitempty"` // about a print; the touchscreen has its own page for that
}

type noticeBoard struct {
	mu    sync.Mutex
	last  int64
	list  []Notice
	onAdd func(Notice) // passes every message on; must not wait. Set before the first message
}

const noticesKept = 5

func (b *noticeBoard) add(n Notice) {
	b.mu.Lock()
	b.last = max(b.last+1, time.Now().UnixMilli()) // unique, also after a restart
	n.ID = b.last
	b.list = append(b.list, n)
	if len(b.list) > noticesKept {
		b.list = b.list[len(b.list)-noticesKept:]
	}
	b.mu.Unlock()
	log.Printf("[notice] %s: %s", n.Title, n.Text)
	TriggerBuzzer(150)
	if b.onAdd != nil {
		b.onAdd(n)
	}
}

// next is the oldest message that waits for a confirmation. The touchscreen leaves out those about
// a print.
func (b *noticeBoard) next(touch bool) *Notice {
	return b.nextOf(func(n Notice) bool { return !touch || !n.Print })
}

func (b *noticeBoard) nextOf(wanted func(Notice) bool) *Notice {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, n := range b.list {
		if wanted(n) {
			return &n
		}
	}
	return nil
}

func (b *noticeBoard) remove(gone func(Notice) bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var keep []Notice
	for _, n := range b.list {
		if !gone(n) {
			keep = append(keep, n)
		}
	}
	b.list = keep
}

func (b *noticeBoard) confirm(id int64) { b.remove(func(n Notice) bool { return n.ID == id }) }

// runTask starts a job in the background. fn returns the text of the message at the end.
func (s *OpenS1Server) runTask(title, stage string, canStop bool, fn func() (string, error)) error {
	if why := s.busyReason(); why != "" {
		return errors.New(why)
	}
	if !s.prep.begin(title) {
		return errors.New("another job is already being prepared")
	}
	s.prep.mu.Lock()
	s.prep.task, s.prep.canStop, s.prep.stage, s.prep.lastFile = true, canStop, stage, ""
	s.prep.mu.Unlock()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				_ = s.panicked(title, r)
			}
		}()
		text, err := fn()
		s.klipper.pollOnce() // the message comes together with the new values
		s.prep.finish(nil)
		switch {
		case errors.Is(err, errPrepCancelled):
			log.Printf("[task] %s: stopped by the user", title)
		case err != nil:
			text := err.Error()
			if !strings.Contains(text, "(printer said:") { // not explained yet
				text = ExplainEngineError(err)
			}
			s.notices.add(Notice{Title: title + " did not work", Text: sentence(text)})
		default:
			s.notices.add(Notice{Title: title + " finished", Text: text, OK: true})
		}
	}()
	return nil
}

func sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	text = strings.ToUpper(text[:1]) + text[1:]
	if !strings.ContainsAny(text[len(text)-1:], ".!?)") {
		text += "."
	}
	return text
}

// =============================================================================
// Bed, heaters, nozzle size
// =============================================================================

// startLeveling measures the whole bed and saves the result.
func (s *OpenS1Server) startLeveling(size int) error {
	cmd, _, n := BuildGridMeshGcode(size)
	return s.runTask("Bed leveling", fmt.Sprintf("Measuring %d points", n*n), false, func() (string, error) {
		if err := s.levelNow(cmd, true); err != nil {
			return "", err
		}
		return fmt.Sprintf("%d points measured and saved. %s", n*n, s.bedVerdict()), nil
	})
}

// levelNow measures the bed outside of a print and switches the nozzle off again.
func (s *OpenS1Server) levelNow(cmd string, save bool) error {
	err := s.measureBed("Measuring the bed", cmd, s.residueTemp(0), 0, nil, nil) // asked for by the user: the whole bed
	end := "M104 S0"
	if err == nil && save {
		end += "\nSAVE_CONFIG"
	}
	if herr := s.klipper.RunGcode(end); herr != nil && err == nil {
		err = herr
	}
	if err != nil {
		// Cleaning the nozzle begins by putting the bed map aside. A leveling that failed or
		// was stopped after that left the printer without one.
		s.restoreBedMap()
	}
	s.klipper.pollOnce()
	return err
}

func (s *OpenS1Server) bedVerdict() string {
	pts := meshPoints(s.klipper.GetStatusSnapshot())
	if len(pts) == 0 {
		return ""
	}
	lo, hi := meshRange(pts)
	text := fmt.Sprintf("The highest and the lowest point are %.2f mm apart. ", hi-lo)
	switch {
	case hi-lo > bedSuspect:
		return text + "That is too much. Check that the plate is seated and nothing lies under it, then measure again."
	case hi-lo > bedUneven:
		return text + "The bed is not level, but the printer follows the difference while it prints."
	}
	return text + "That is good."
}

// tuneHeater runs the PID tuning of the nozzle or the bed.
func (s *OpenS1Server) tuneHeater(bed bool, target float64) error {
	name, heater, lo, hi, usual := "Nozzle heater", "extruder", 170.0, 300.0, 220.0
	if bed {
		name, heater, lo, hi, usual = "Bed heater", "heater_bed", 40.0, 110.0, 65.0
	}
	if target < lo || target > hi {
		target = usual
	}
	return s.runTask(name+" tuning", fmt.Sprintf("Heating to %.0f°C several times", target), false, func() (string, error) {
		if err := s.klipper.RunGcode(fmt.Sprintf("PID_CALIBRATE HEATER=%s TARGET=%.0f\nSAVE_CONFIG", heater, target)); err != nil {
			return "", err
		}
		return fmt.Sprintf("The %s is tuned for %.0f°C and the new values are saved.", strings.ToLower(name), target), nil
	})
}

// changeNozzle tells the engine about another nozzle and waits until it has restarted.
func (s *OpenS1Server) changeNozzle(diameter float64) error {
	if !supportedNozzles[diameter] {
		return s.SetNozzle(diameter) // says what is possible
	}
	return s.runTask("Nozzle change", "Restarting the motion system", false, func() (string, error) {
		if err := s.SetNozzle(diameter); err != nil {
			return "", err
		}
		if err := s.waitForEngine(false); err != nil {
			return "", err
		}
		ext, _ := s.klipper.GetStatusSnapshot()["extruder"].(map[string]any)
		if now := toFloat(ext["Nozzle_diameter"]); now > 0 && diff(now, diameter) > 0.001 {
			return "", fmt.Errorf("the printer still says %.2g mm", now)
		}
		return fmt.Sprintf("The printer now works with a %.2g mm nozzle. Files sliced for another size are refused.", diameter), nil
	})
}

// =============================================================================
// Loading and unloading
// =============================================================================

func slotID(slot int) string { return fmt.Sprintf("ID=%d INDEX=%d", slot/4, slot%4) }

// inToolhead tells whether the sensor in the toolhead sees filament. known is false when the
// printer does not say.
func inToolhead(st map[string]any) (present, known bool) {
	fh, _ := st["filament_hub"].(map[string]any)
	v, known := fh["filament_present"]
	return truthy(v), known
}

func (s *OpenS1Server) poll() map[string]any {
	s.klipper.pollOnce()
	return s.klipper.GetStatusSnapshot()
}

func findSlot(st map[string]any, slot int) (AceSlot, bool) {
	slots, _, _ := hubState(st)
	for _, sl := range slots {
		if sl.Index == slot {
			return sl, true
		}
	}
	return AceSlot{}, false
}

// heatNozzle waits for the temperature without blocking the engine, so it can be stopped.
func (s *OpenS1Server) heatNozzle(target float64) error {
	if err := s.klipper.RunGcode(fmt.Sprintf("M104 S%.0f", target)); err != nil {
		return err
	}
	s.noteNozzleTemp(target)
	for deadline := time.Now().Add(nozzleHeatTimeout); ; time.Sleep(prepPollInterval) {
		ext, _ := s.poll()["extruder"].(map[string]any)
		now := toFloat(ext["temperature"])
		if err := s.prep.setStage(fmt.Sprintf("Heating the nozzle to %.0f°C, now %.0f°C", target, now)); err != nil {
			return err
		}
		if now >= target-3 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the nozzle did not reach %.0f°C in time", target)
		}
	}
}

var nozzleHeatTimeout = 6 * time.Minute

// emptyToolhead has the ACE pull back whatever is in the toolhead. The nozzle has to be hot.
func (s *OpenS1Server) emptyToolhead() error {
	st := s.poll()
	if present, _ := inToolhead(st); !present {
		return nil
	}
	if err := s.prep.setStage("Taking out the old filament"); err != nil {
		return err
	}
	// After a restart the engine does not know which slot the filament belongs to. It finds out by
	// pulling at each of them.
	var err error
	if cur := s.currentSlot(st); cur >= 0 {
		err = s.unloadSlot(cur)
	} else {
		err = s.klipper.RunGcode("UNWIND_ALL_FILAMENT")
	}
	if err != nil {
		return errors.New(ExplainEngineError(err))
	}
	if present, _ := inToolhead(s.poll()); present {
		return errors.New("the ACE Pro cannot pull the filament out of the toolhead. Heat the nozzle, pull the filament out by hand, then try again")
	}
	return nil
}

// loadTemp is hot enough for the new filament and for what is left of the old one.
func (s *OpenS1Server) loadTemp(st map[string]any, kind string) float64 {
	temp, _ := usualTemps(kind)
	if present, _ := inToolhead(st); !present {
		return temp
	}
	old := 250.0 // unknown, so it may be ABS
	if sl, ok := findSlot(st, s.currentSlot(st)); ok {
		old, _ = usualTemps(sl.Type)
	}
	return math.Max(temp, old)
}

// moveFilament loads a slot or pulls it back. The engine refuses both with a cold nozzle.
func (s *OpenS1Server) moveFilament(slot int, load bool) error {
	st := s.klipper.GetStatusSnapshot()
	sl, ok := findSlot(st, slot)
	if !ok {
		return fmt.Errorf("there is no slot %d", slot+1)
	}
	if load && sl.Status == "empty" {
		return fmt.Errorf("slot %d is empty", slot+1)
	}
	name := nonEmpty(sl.Type, "The filament")
	title := map[bool]string{true: "Loading", false: "Unloading"}[load] + fmt.Sprintf(" slot %d", slot+1)
	return s.runTask(title, "Getting ready", true, func() (string, error) {
		st := s.poll()
		present, _ := inToolhead(st)
		if load && present && s.currentSlot(st) == slot {
			return fmt.Sprintf("%s from slot %d is already in the nozzle.", name, slot+1), nil
		}
		ext, _ := st["extruder"].(map[string]any)
		before := toFloat(ext["target"])
		defer func() { _ = s.klipper.RunGcode(fmt.Sprintf("M104 S%.0f", before)) }()
		if load || present {
			if err := s.heatNozzle(math.Max(before, s.loadTemp(st, sl.Type))); err != nil {
				return "", err
			}
		}
		if !load {
			if err := s.prep.setStage(fmt.Sprintf("Unloading slot %d", slot+1)); err != nil {
				return "", err
			}
			if err := s.unloadSlot(slot); err != nil {
				return "", err
			}
			st := s.poll()
			if still, _ := inToolhead(st); still || s.currentSlot(st) == slot {
				return "", errors.New("the printer still has this filament in the nozzle")
			}
			return fmt.Sprintf("%s is back in slot %d.", name, slot+1), nil
		}
		if err := s.emptyToolhead(); err != nil {
			return "", err
		}
		if err := s.prep.setStage(fmt.Sprintf("Loading slot %d", slot+1)); err != nil {
			return "", err
		}
		if err := s.klipper.RunGcode("FEED_FILAMENT " + slotID(slot)); err != nil {
			return "", err
		}
		if s.currentSlot(s.poll()) != slot {
			return "", fmt.Errorf("slot %d did not reach the nozzle. Check the spool and the tube", slot+1)
		}
		return fmt.Sprintf("%s from slot %d is in the nozzle.", name, slot+1), nil
	})
}

func (s *OpenS1Server) unloadAll() error {
	return s.runTask("Unloading all slots", "Getting ready", true, func() (string, error) {
		st := s.poll()
		ext, _ := st["extruder"].(map[string]any)
		before := toFloat(ext["target"])
		if present, _ := inToolhead(st); present {
			defer func() { _ = s.klipper.RunGcode(fmt.Sprintf("M104 S%.0f", before)) }()
			if err := s.heatNozzle(math.Max(before, s.loadTemp(st, ""))); err != nil {
				return "", err
			}
		}
		if err := s.prep.setStage("Pulling back every filament"); err != nil {
			return "", err
		}
		if err := s.klipper.RunGcode("UNWIND_ALL_FILAMENT"); err != nil {
			return "", err
		}
		if present, _ := inToolhead(s.poll()); present {
			return "", errors.New("there is still filament in the toolhead that the ACE Pro cannot pull back")
		}
		return "Every filament is back on its spool.", nil
	})
}

// filamentCommand is a button on a filament page. A paused print keeps the engine's own way,
// because the nozzle belongs to the print.
func (s *OpenS1Server) filamentCommand(action string, slot int) (started bool, err error) {
	if s.activePrintState() == "paused" {
		cmd := map[string]string{"load": "FEED_FILAMENT " + slotID(slot), "unload": "UNWIND_FILAMENT " + slotID(slot), "unload_all": "UNWIND_ALL_FILAMENT"}[action]
		if err := s.klipper.RunGcode(cmd); err != nil {
			return false, errors.New(ExplainEngineError(err))
		}
		return false, nil
	}
	if action == "unload_all" {
		return true, s.unloadAll()
	}
	return true, s.moveFilament(slot, action == "load")
}

// =============================================================================
// Messages about things that end on their own
// =============================================================================

type heatGoal struct {
	name        string
	nozzle, bed float64
	until       time.Time
}

type dryRun struct {
	temp float64
	left float64 // minutes, at the last look
}

type watchState struct {
	mu       sync.Mutex
	drying   map[int]dryRun // by ACE, while its dryer runs
	goal     *heatGoal
	orphaned int
}

// preheat sets both heaters and says when they are ready.
func (s *OpenS1Server) preheat(name string, nozzle, bed float64) error {
	if err := s.RunUserGcode(fmt.Sprintf("M104 S%.0f\nM140 S%.0f", nozzle, bed)); err != nil {
		return err
	}
	s.watch.mu.Lock()
	s.watch.goal = &heatGoal{name, nozzle, bed, time.Now().Add(30 * time.Minute)}
	s.watch.mu.Unlock()
	return nil
}

// tickNotices runs once a second.
func (s *OpenS1Server) tickNotices() {
	st := s.klipper.GetStatusSnapshot()
	w := &s.watch
	w.mu.Lock()
	defer w.mu.Unlock()

	if g := w.goal; g != nil {
		ext, _ := st["extruder"].(map[string]any)
		bed, _ := st["heater_bed"].(map[string]any)
		changed := diff(toFloat(ext["target"]), g.nozzle) > 0.5 || diff(toFloat(bed["target"]), g.bed) > 0.5
		switch {
		case time.Now().After(g.until), s.activePrintState() != "", changed && time.Until(g.until) < 30*time.Minute-5*time.Second:
			w.goal = nil
		case !changed && toFloat(ext["temperature"]) >= g.nozzle-2 && toFloat(bed["temperature"]) >= g.bed-1:
			w.goal = nil
			s.notices.add(Notice{Title: "Preheated for " + g.name, Text: fmt.Sprintf("The nozzle has %.0f°C and the bed %.0f°C. The heaters stay on until you turn them off.", g.nozzle, g.bed), OK: true})
		}
	}

	boxes := aceBoxes(st)
	for _, b := range boxes {
		on, target, left := boxDrying(b)
		was, ran := w.drying[b.ID]
		switch {
		case on:
			if w.drying == nil {
				w.drying = map[int]dryRun{}
			}
			w.drying[b.ID] = dryRun{math.Max(1, target), left}
		case ran:
			if was.left <= 2 { // otherwise somebody stopped it
				s.notices.add(Notice{Title: "Drying finished", Text: fmt.Sprintf("The filament in %s was dried at %.0f°C.", boxName(b.ID, len(boxes)), was.temp), OK: true})
			}
			delete(w.drying, b.ID)
		}
	}

	// A calibration job whose program was restarted: nobody is waiting for it any more.
	ps, _ := st["print_stats"].(map[string]any)
	if s.activePrintState() != "" && ownJob(toString(ps["filename"])) && s.prep.snapshot()["active"] != true {
		if w.orphaned++; w.orphaned == 15 {
			go s.endOwnJob()
		}
	} else {
		w.orphaned = 0
	}
}

// testOf is the page on which the result of a test print is chosen; empty for any other print.
func (s *OpenS1Server) testOf(file string) string {
	if t := s.flowTest(); t != nil && t.File == file {
		return "flowtest"
	}
	if t := s.layerTest(); t != nil && t.File == file {
		return "layertest"
	}
	if t := s.ghostTest(); t != nil && t.File == file {
		return "ghosttest"
	}
	return ""
}

// printEnded is called when the engine stops working on a file.
func (s *OpenS1Server) printEnded(state, file, message string, seconds int) {
	if file == "" || ownJob(file) {
		return
	}
	s.restoreLimits(file)
	if state == "cancelled" || state == "canceled" || state == "error" {
		s.dropTest(file)
	}
	switch state {
	case "complete", "completed":
		if t := s.flowTest(); t != nil && t.File == file {
			s.notices.add(Notice{Title: "Flow test finished", Text: "Let the plate cool down, then choose the pad with the smoothest top.", OK: true, Page: "flowtest"})
			return
		}
		if t := s.layerTest(); t != nil && t.File == file {
			s.notices.add(Notice{Title: "First layer test finished", Text: "Let the plate cool down, then choose the best pad: closed, smooth, and well stuck to the plate.", OK: true, Page: "layertest"})
			return
		}
		if t := s.ghostTest(); t != nil && t.File == file {
			s.notices.add(Notice{Title: "Ghosting test finished", Text: "Look at the walls just behind the corners, with light from the side. Count the sections from the bottom and choose the highest one without waves.", OK: true, Page: "ghosttest"})
			return
		}
		n := Notice{Title: "Print finished", Text: fmt.Sprintf("%s is done after %s.", plainName(file), durText(seconds)), OK: true, Print: true}
		if q := s.nextInList(); q != nil {
			n.Text += fmt.Sprintf(" Next in the list: %s. Take this one off the plate first.", plainName(q.File))
			n.Page = "queue"
		}
		s.notices.add(n)
	case "error":
		s.notices.add(Notice{Title: "The print stopped", Text: strings.TrimSpace(plainName(file) + " was not finished. " + sentence(explainEngineText(message))), Print: true})
	}
}

// noteUpdate tells that another version is running than last time.
func (s *OpenS1Server) noteUpdate(dir string) {
	told := s.updates != nil && s.updates.settle()
	path := filepath.Join(dir, "last_build")
	before, _ := os.ReadFile(path)
	if strings.TrimSpace(string(before)) == BuildID {
		return
	}
	if err := writeFileAtomic(path, []byte(BuildID+"\n")); err != nil {
		return // or the message would come back at every start
	}
	if told {
		return
	}
	s.notices.add(Notice{Title: "Open S1 is updated", Text: "Version " + OpenS1Version + " is running now.", OK: true})
}

func (s *OpenS1Server) registerNoticeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/notice", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Confirm int64 `json:"confirm"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				s.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			s.notices.confirm(body.Confirm)
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"notice": s.notices.next(false)})
	})
}
