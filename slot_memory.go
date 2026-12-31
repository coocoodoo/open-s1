package main

import (
	"encoding/json"
	"log"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// Each motion engine keeps its own list of what is in the slots, and after the printer was switched
// off and on it is always Anycubic's that runs. So Open S1 remembers what the user entered, and
// tells the engine that does not know it yet.

type slotNote struct {
	Type  string `json:"type,omitempty"`
	Color [3]int `json:"color"`
	Tag   bool   `json:"tag,omitempty"` // back to what the ACE reads from the spool
}

type slotMemory struct {
	mu   sync.Mutex
	path string
	data struct {
		Engine string              `json:"engine"` // the engine that knows all of these: "open" or "stock"
		Slots  map[string]slotNote `json:"slots"`  // by AceSlot.Index
	}
}

func newSlotMemory(dir string) *slotMemory {
	m := &slotMemory{path: filepath.Join(dir, "slots.json")}
	loadSaved(m.path, &m.data)
	if m.data.Slots == nil {
		m.data.Slots = map[string]slotNote{}
	}
	return m
}

// saveLocked writes the file; the caller holds the lock.
func (m *slotMemory) saveLocked() {
	b, err := json.MarshalIndent(m.data, "", " ")
	if err == nil {
		err = writeFileAtomic(m.path, b)
	}
	if err != nil {
		log.Printf("[slots] not saved: %v", err)
	}
}

// note remembers what the running engine was told about a slot.
func (m *slotMemory) note(slot int, n slotNote, running string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.data.Slots) == 0 {
		m.data.Engine = running
	}
	m.data.Slots[strconv.Itoa(slot)] = n
	m.saveLocked()
}

// tellSlots gives an engine that has started in place of the other one what the user entered. It is
// called every few seconds and does nothing while the engine that runs knows everything.
func (s *OpenS1Server) tellSlots() {
	m := s.slots
	if m == nil || s.klipper == nil {
		return
	}
	running := s.whichEngine()
	m.mu.Lock()
	due := running != "none" && running != m.data.Engine && len(m.data.Slots) > 0
	notes := make(map[string]slotNote, len(m.data.Slots))
	for k, v := range m.data.Slots {
		notes[k] = v
	}
	m.mu.Unlock()
	s.engine.mu.Lock()
	switching := s.engine.switching
	s.engine.mu.Unlock()
	if !due || switching || s.activePrintState() != "" {
		return
	}
	raw, err := s.klipper.Call("info", nil, 2*time.Second)
	var info struct {
		State string `json:"state"`
	}
	if err != nil || json.Unmarshal(raw, &info) != nil || info.State != "ready" {
		return // later
	}
	st := s.poll() // what is known of the slots may still be from the other engine
	if slots, _, _ := hubState(st); len(slots) == 0 {
		return // the ACE has not answered yet, or there is none
	}
	for k, n := range notes {
		slot, err := strconv.Atoi(k)
		if err != nil {
			continue
		}
		now, ok := findSlot(st, slot)
		switch {
		case !ok || !n.Tag && now.Type == n.Type && now.Color == n.Color:
			continue
		case n.Tag:
			err = s.sendSpoolTag(slot)
		default:
			err = s.sendSlot(slot, n.Type, n.Color)
		}
		if err != nil {
			log.Printf("[slots] slot %d: %v", slot+1, err)
			return // all of them again, the next time
		}
		log.Printf("[slots] the %s engine was told what is in slot %d", running, slot+1)
	}
	m.mu.Lock()
	m.data.Engine = running
	m.saveLocked()
	m.mu.Unlock()
	s.klipper.pollOnce()
}
