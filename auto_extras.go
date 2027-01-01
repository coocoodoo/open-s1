package main

import (
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// Small things that happen by themselves around a print: the light goes on for it and off some time
// after it, and the air filter runs for filaments that smell. All of them are off until somebody
// wants them.

const (
	filterOff    = "off"
	filterAfter  = "after"  // only once the print has ended, so that no warm air is taken from a part that may warp
	filterDuring = "during" // slowly while it prints as well

	filterSlow    = 0.4              // of full speed, while it prints
	filterRunOn   = 10 * time.Minute // at full speed, after the print
	filterStartIn = 5 * time.Second  // the end of a file switches the fans off; this comes after it
	filterFan     = "fan_generic air_filter_fan"
)

var lightOffSteps = []int{0, 5, 15, 30, 60} // minutes, as the touchscreen offers them; 0 = never

func filterMode(v string) string {
	switch v {
	case filterAfter, filterDuring:
		return v
	}
	return filterOff
}

// smells says that a filament gives off something that is better not breathed in.
func smells(kind string) bool {
	for _, m := range []string{"ABS", "ASA", "HIPS", "PC", "PA", "NYLON", "PS"} {
		if madeOf(kind, m) {
			return true
		}
	}
	return false
}

type extraWatch struct {
	mu        sync.Mutex
	next      bool // the print that is being prepared smells
	seen      bool // a print has been looked at since the start of the program
	active    bool
	smelly    bool
	slowDone  bool      // the filter was switched on for this print
	ended     time.Time // when the last print ended; zero when nothing is left to do about it
	lightDue  bool      // the light has to go off after that print
	filterOn  bool      // it runs after a print, because of this program
	lastTouch time.Time // somebody was at the screen or at the web page
}

// touched notes that somebody is using the printer.
func (e *extraWatch) touched(now time.Time) {
	e.mu.Lock()
	e.lastTouch = now
	e.mu.Unlock()
}

// printBegins is called when a print is prepared.
func (s *OpenS1Server) extrasForPrint(spools map[int]jobSpool) {
	smelly := false
	for _, sp := range spools {
		smelly = smelly || smells(sp.Type)
	}
	e := &s.extras
	e.mu.Lock()
	e.next = smelly
	e.mu.Unlock()
	if s.settings.Get().LightOnPrint && !lightIsOn() {
		inBackground(func() {
			if err := s.SetLight(true); err != nil {
				log.Printf("[extras] the light did not go on: %v", err)
			}
		})
	}
}

// lightIsOn is replaced in tests.
var lightIsOn = GetChamberLED

func (s *OpenS1Server) filterSpeed(st map[string]any) float64 {
	m, _ := st[filterFan].(map[string]any)
	return toFloat(m["speed"])
}

func (s *OpenS1Server) runFilter(speed float64) {
	inBackground(func() {
		if err := s.klipper.RunGcode(fmt.Sprintf("SET_FAN_SPEED FAN=air_filter_fan SPEED=%.2f", speed)); err != nil {
			log.Printf("[extras] air filter: %v", err)
		}
	})
}

// tickExtras runs once a second.
func (s *OpenS1Server) tickExtras(now time.Time) {
	st := s.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	if len(ps) == 0 {
		return
	}
	sd, _ := st["virtual_sdcard"].(map[string]any)
	cfg := s.settings.Get()
	mode := filterMode(cfg.AirFilter)
	active := s.activePrintState() != "" && !ownJob(toString(ps["filename"]))
	speed := s.filterSpeed(st)
	started, _ := s.partStarted(ps, sd)

	e := &s.extras
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.seen {
		e.seen = true
		if !active && mode != filterOff && speed > 0 {
			// Open S1 was started anew while the filter ran after a print: it must not run for ever.
			e.filterOn, e.ended = true, now
		}
	}
	switch {
	case active && !e.active:
		e.smelly, e.slowDone = e.next, false
		if e.filterOn { // still from the print before
			e.filterOn = false
			if !(e.smelly && mode == filterDuring) {
				s.runFilter(0)
			}
		}
		e.ended, e.lightDue = time.Time{}, false
	case !active && e.active:
		e.ended, e.lightDue, e.next = now, cfg.LightOffMinutes > 0, false
	}
	e.active = active

	if active {
		if e.smelly && mode == filterDuring && started && !e.slowDone {
			e.slowDone = true
			if speed == 0 { // the file may run it by itself
				s.runFilter(filterSlow)
			}
		}
		return
	}
	if e.ended.IsZero() {
		return
	}
	since := now.Sub(e.ended)
	if e.smelly && mode != filterOff && !e.filterOn && since >= filterStartIn && since < filterRunOn {
		e.filterOn, e.smelly = true, false
		s.runFilter(1)
	}
	if e.filterOn && since >= filterRunOn {
		e.filterOn = false
		s.runFilter(0)
	}
	if e.lightDue {
		from := e.ended
		if e.lastTouch.After(from) {
			from = e.lastTouch
		}
		if cfg.LightOffMinutes <= 0 {
			e.lightDue = false
		} else if now.Sub(from) >= time.Duration(cfg.LightOffMinutes)*time.Minute && s.prep.snapshot()["active"] != true {
			e.lightDue = false
			if lightIsOn() {
				log.Printf("[extras] the light goes off, %d minutes after the print", cfg.LightOffMinutes)
				inBackground(func() { _ = s.SetLight(false) })
			}
		}
	}
	if !e.filterOn && !e.lightDue && !(e.smelly && mode != filterOff) {
		e.ended = time.Time{}
	}
}

// =============================================================================
// Drying before a print
// =============================================================================

// dryTemp is how warm the dryer may get for a filament. What is not known is taken for PLA, which
// goes soft first.
func dryTemp(kind string) int {
	switch {
	case madeOf(kind, "PLA"), kind == "", kind == "?":
		return 45
	case madeOf(kind, "TPU"):
		return 50
	case madeOf(kind, "PETG"), madeOf(kind, "ABS"), madeOf(kind, "ASA"), madeOf(kind, "PC"), madeOf(kind, "PA"), madeOf(kind, "NYLON"), madeOf(kind, "PET"):
		return 55
	}
	return 45
}

// dryPlan says how warm each ACE that a print takes filament from has to be. All spools in an ACE are
// dried together, so the one that takes the least heat decides.
func dryPlan(slots []AceSlot, used []int) map[int]int {
	out := map[int]int{}
	for _, u := range used {
		out[u/4] = 100
	}
	for _, s := range slots {
		if t, ok := out[s.Index/4]; ok && s.Status != "empty" && s.Status != "" {
			out[s.Index/4] = min(t, dryTemp(s.Type))
		}
	}
	for id, t := range out {
		if t == 100 {
			delete(out, id)
		}
	}
	return out
}

func dryPlanText(plan map[int]int, count int) string {
	ids := make([]int, 0, len(plan))
	for id := range plan {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	var parts []string
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("%s at %d°C", boxName(id, count), plan[id]))
	}
	return strings.Join(parts, ", ")
}

// startDryers begins; the time is what is left until the print.
func (s *OpenS1Server) startDryers(plan map[int]int, d time.Duration) error {
	minutes := int(math.Ceil(d.Minutes()))
	for id, temp := range plan {
		if _, err := s.klipper.StartACEDrying(id, temp, max(minutes, 1), 7000); err != nil {
			return err
		}
	}
	return nil
}

func (s *OpenS1Server) stopDryers(plan map[int]int) {
	boxes := aceBoxes(s.klipper.GetStatusSnapshot())
	for id := range plan {
		for _, b := range boxes {
			if on, _, _ := boxDrying(b); b.ID == id && on {
				if _, err := s.klipper.StopACEDrying(id); err != nil {
					log.Printf("[extras] the dryer did not stop: %v", err)
				}
			}
		}
	}
	s.watch.mu.Lock() // it was meant to end now, that is no news
	for id := range plan {
		delete(s.watch.drying, id)
	}
	s.watch.mu.Unlock()
}
