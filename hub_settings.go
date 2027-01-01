package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"regexp"
	"sync"
	"time"
)

// Automatic refill and the watch for a stuck spool are settings of the engine, and each engine keeps
// its own. Open S1 has the switches. Before 1.5.0 it told the engine only when somebody moved a
// switch: the refill showed "on" from the first day, and the engine had never heard of it.

const hubTellTries = 3 // for each start of an engine; then the engine does not take it

type hubTold struct {
	mu     sync.Mutex
	engine string
	tries  int
	last   time.Time

	purgeOf    string  // the engine whose purge amount is known
	purge      float64 // what it flushes
	purgeTries int
	purgeAsked time.Time
}

// hubSwitches are the engine's names of the switches, and where Open S1 keeps them.
func hubSwitches(cfg OpenS1Settings) map[string]bool {
	return map[string]bool{"auto_refill": cfg.AceAutoRefill, "stuck_detect": cfg.AceClogDetect}
}

// hubSays is what the engine reports about one of them. An engine that does not have it is not known.
func hubSays(st map[string]any, name string) (on bool, known bool) {
	hub, _ := st["filament_hub"].(map[string]any)
	v, known := hub[name]
	return toFloat(v) != 0, known
}

// engineLooksAfter says whether the engine has one of the abilities it lists, such as "stuck". Only
// the open engine has a list.
func engineLooksAfter(st map[string]any, what string) bool {
	hub, _ := st["filament_hub"].(map[string]any)
	list, _ := hub["features"].([]any)
	for _, v := range list {
		if toString(v) == what {
			return true
		}
	}
	return false
}

// tellHub gives the engine that runs the settings it does not have yet. It is called every few
// seconds and nearly always finds nothing to do.
func (s *OpenS1Server) tellHub() {
	running := s.whichEngine()
	if running == "none" || s.klipper == nil || s.activePrintState() != "" {
		return
	}
	st := s.klipper.GetStatusSnapshot()
	s.agreePurge(running, st)
	params := map[string]any{}
	for name, want := range hubSwitches(s.settings.Get()) {
		if on, known := hubSays(st, name); known && on != want {
			params[name] = boolInt(want)
		}
	}
	t := &s.hubTold
	t.mu.Lock()
	if t.engine != running {
		t.engine, t.tries, t.purgeTries = running, 0, 0
	}
	if len(params) == 0 {
		t.tries = 0
	}
	due := len(params) > 0 && t.tries < hubTellTries && time.Since(t.last) > 4*time.Second
	if due {
		t.tries, t.last = t.tries+1, time.Now()
	}
	t.mu.Unlock()
	if !due {
		return
	}
	if slots, _, _ := hubState(st); len(slots) == 0 {
		return // no ACE, or none that has answered yet
	}
	text, _ := json.Marshal(params)
	if _, err := s.setHubConfig(params); err != nil {
		log.Printf("[ace] the %s engine did not take %s: %v", running, text, err)
		return
	}
	log.Printf("[ace] the %s engine was told %s", running, text)
}

// agreePurge keeps the amount that is flushed at a colour change the same on the screens and in the
// engine. An engine reads it from its own configuration when it starts, so at first that number
// counts. When it is changed later, wherever that was, the engine is told.
func (s *OpenS1Server) agreePurge(running string, st map[string]any) {
	if slots, _, _ := hubState(st); len(slots) == 0 {
		return
	}
	t, want := &s.hubTold, s.settings.Get().AceFlushMultiplier
	t.mu.Lock()
	known := t.purgeOf == running
	if known && math.Abs(t.purge-want) < 0.005 || time.Since(t.purgeAsked) < 4*time.Second || t.purgeTries >= hubTellTries {
		t.mu.Unlock()
		return
	}
	t.purgeAsked, t.purgeTries = time.Now(), t.purgeTries+1
	t.mu.Unlock()

	if known {
		if err := s.setPurge(want); err != nil {
			log.Printf("[ace] the %s engine did not take the purge amount %.2f: %v", running, want, err)
		}
		return
	}
	raw, err := s.klipper.Call("filament_hub/get_config", nil, 3*time.Second)
	if err != nil {
		return
	}
	var cfg map[string]any
	if json.Unmarshal(raw, &cfg) != nil {
		return
	}
	v := toFloat(cfg["flush_multiplier"])
	if v <= 0 {
		return // it has no such setting
	}
	if math.Abs(v-want) >= 0.005 {
		s.settings.Update(func(c *OpenS1Settings) { c.AceFlushMultiplier = v })
		log.Printf("[ace] the %s engine flushes %.2f at a colour change, not %.2f", running, v, want)
	}
	s.notePurge(running, v)
}

func (s *OpenS1Server) notePurge(running string, v float64) {
	t := &s.hubTold
	t.mu.Lock()
	t.purgeOf, t.purge, t.purgeTries = running, v, 0
	t.mu.Unlock()
}

// setPurge tells the engine, and writes it down in printer.cfg for its next start.
func (s *OpenS1Server) setPurge(v float64) error {
	if _, err := s.setHubConfig(map[string]any{"flush_multiplier": v}); err != nil {
		return err
	}
	s.notePurge(s.whichEngine(), v)
	b, err := os.ReadFile(s.printerCfg)
	if err != nil {
		return nil // nothing to write it into
	}
	if patched := flushLine.ReplaceAll(b, []byte(fmt.Sprintf("${1}%.2f", v))); !bytes.Equal(patched, b) {
		if err := writeFileAtomic(s.printerCfg, patched); err != nil {
			return fmt.Errorf("printer.cfg: %w", err)
		}
	}
	return nil
}

var flushLine = regexp.MustCompile(`(?m)^(\s*flush_multiplier\s*[:=]\s*)([0-9.]+)`)
