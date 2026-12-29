package main

import (
	"fmt"
	"log"
	"time"
)

// Heaters that somebody switched on and forgot. The engine has no timer for that: a bed that was
// preheated for a print that never came stayed hot until the printer was switched off, at 100 C
// for ABS. After a time without any job they are switched off, with a message that says so.
// Never during a print, a pause or any job, and changing a temperature starts the time anew.

var idleHeatSteps = []int{0, 30, 60, 120, 240} // minutes, as the touchscreen offers them; 0 = never

type idleHeat struct {
	since time.Time // since when the heaters have been on without a job; only the seconds loop uses it
	what  string    // the temperatures asked for then
}

func (s *OpenS1Server) tickIdleHeat(now time.Time) {
	limit := time.Duration(s.settings.Get().IdleHeatMinutes) * time.Minute
	st := s.klipper.GetStatusSnapshot()
	ext, _ := st["extruder"].(map[string]any)
	bed, _ := st["heater_bed"].(map[string]any)
	nozzle, plate := toFloat(ext["target"]), toFloat(bed["target"])
	h := &s.idleHeat
	busy := s.activePrintState() != "" || s.prep.snapshot()["active"] == true || s.resuming()
	if limit <= 0 || busy || (nozzle <= 0 && plate <= 0) {
		h.since = time.Time{}
		return
	}
	what := fmt.Sprintf("%.0f/%.0f", nozzle, plate)
	if h.since.IsZero() || what != h.what { // a new temperature: somebody is at the printer
		h.since, h.what = now, what
		return
	}
	if now.Sub(h.since) < limit {
		return
	}
	h.since = time.Time{}
	long := fmt.Sprintf("%d minutes", int(limit/time.Minute))
	if limit/time.Minute == 1 {
		long = "1 minute"
	}
	log.Printf("[heat] nozzle %.0f and bed %.0f were on for %s without a job: switched off", nozzle, plate, long)
	inBackground(func() {
		if err := s.klipper.RunGcode("M104 S0\nM140 S0"); err != nil {
			log.Printf("[heat] could not switch the heaters off: %v", err)
			return
		}
		s.notices.add(Notice{Title: "Heaters switched off", OK: true,
			Text: fmt.Sprintf("They were on for %s without a print, so the printer switched them off. The time can be changed on the touchscreen under Control, Preheat.", long)})
	})
}
