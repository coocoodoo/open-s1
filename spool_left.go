package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// How much is left on each spool. Nothing in the printer weighs them, so the user says once how much
// there is, and Open S1 takes off what is printed: the engine reports how much filament the print
// file has used, and which slot is in the nozzle.

const (
	fullSpool    = 1000.0 // g, what a new spool of nearly every brand has
	mostOnSpool  = 5000.0 // g
	purgeAtLoad  = 110.0  // mm that go down the chute when a filament is loaded for a print; the file does not count it
	spoolSaving  = time.Minute
	emptyLooks   = 3   // seconds in a row a slot has to be empty
	nearlyGone   = 60. // g; a slot that is empty with no more than this on the books has run out
	spoolReserve = 3.  // g that stay in the tube or on the core
	holderSpool  = "ext"
)

type spoolBook struct {
	mu     sync.Mutex
	saver  saver
	path   string
	loaded string // what was in the nozzle at the last look: "" is not known
	gone   map[string]int
	saved  time.Time
	dirty  bool
	data   spoolData
}

type spoolData struct {
	Left map[string]float64 `json:"left"` // g by AceSlot.Index, and "ext" for the spool on the holder
	// The print that is being counted, and how much of it is off the books already.
	Job string  `json:"job,omitempty"`
	MM  float64 `json:"mm,omitempty"`
}

func newSpoolBook(dir string) *spoolBook {
	b := &spoolBook{path: filepath.Join(dir, "spools.json"), gone: map[string]int{}}
	loadSaved(b.path, &b.data)
	if b.data.Left == nil {
		b.data.Left = map[string]float64{}
	}
	return b
}

func (b *spoolBook) saveLocked() {
	b.dirty, b.saved = false, time.Now()
	b.saver.save(func() {
		// The caller holds the lock only when saves are not made in the background.
		if saveInBackground {
			b.mu.Lock()
			defer b.mu.Unlock()
		}
		raw, err := json.MarshalIndent(b.data, "", " ")
		if err == nil {
			err = writeFileAtomic(b.path, raw)
		}
		if err != nil {
			log.Printf("[spools] not saved: %v", err)
		}
	})
}

// all lists the spools whose amount is known.
func (b *spoolBook) all() map[string]float64 {
	out := map[string]float64{}
	if b == nil {
		return out
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, v := range b.data.Left {
		out[k] = math.Round(v)
	}
	return out
}

func (b *spoolBook) left(key string) (float64, bool) {
	if b == nil {
		return 0, false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.data.Left[key]
	return v, ok
}

// set enters what is on a spool; a negative amount means that nobody knows.
func (b *spoolBook) set(key string, grams float64) error {
	if n, err := strconv.Atoi(key); key != holderSpool && (err != nil || n < 0 || n > 15) {
		return errors.New("there is no such slot")
	}
	if math.IsNaN(grams) || grams > mostOnSpool {
		return fmt.Errorf("a spool holds up to %.0f g", mostOnSpool)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if grams < 0 {
		delete(b.data.Left, key)
	} else {
		b.data.Left[key] = grams
	}
	b.saveLocked()
	return nil
}

// density in g/cm3.
func density(kind string) float64 {
	switch baseMaterial(kind) {
	case "ABS", "HIPS":
		return 1.04
	case "ASA":
		return 1.07
	case "PETG", "PCTG", "PET":
		return 1.27
	case "TPU":
		return 1.21
	case "PC":
		return 1.20
	case "PA", "NYLON", "PA6", "PA12", "PAHT":
		return 1.13
	case "PP":
		return 0.91
	}
	return 1.24
}

func gramsOf(mm float64, kind string) float64 {
	return mm * math.Pi / 4 * 1.75 * 1.75 / 1000 * density(kind)
}

// tickSpools runs once a second.
func (s *OpenS1Server) tickSpools(now time.Time) {
	b := s.spools
	if b == nil {
		return
	}
	st := s.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	if len(ps) == 0 {
		return
	}
	slots, ace := aceSlots(st)
	loaded, kind := "", ""
	if !ace {
		loaded = holderSpool
	}
	for _, sl := range slots {
		if sl.Loaded {
			loaded, kind = strconv.Itoa(sl.Index), sl.Type
		}
	}
	file, used, printing := toString(ps["filename"]), toFloat(ps["filament_used"]), s.activePrintState() != ""

	b.mu.Lock()
	defer b.mu.Unlock()
	take := func(key string, grams float64) {
		if left, known := b.data.Left[key]; known && grams > 0 {
			b.data.Left[key], b.dirty = math.Max(0, left-grams), true
		}
	}
	if printing && file != "" && (file != b.data.Job || used < b.data.MM-1) {
		b.data.Job, b.data.MM, b.dirty = file, 0, true
	}
	if file != "" && file == b.data.Job && loaded != "" && used > b.data.MM {
		take(loaded, gramsOf(used-b.data.MM, kind))
		b.data.MM = used
	}
	if loaded != "" {
		if printing && b.loaded != "" && loaded != b.loaded {
			take(loaded, gramsOf(purgeAtLoad, kind))
		}
		b.loaded = loaded
	}
	for _, sl := range slots {
		key := strconv.Itoa(sl.Index)
		if sl.Status != "empty" {
			delete(b.gone, key)
			continue
		}
		left, known := b.data.Left[key]
		if b.gone[key]++; known && b.gone[key] == emptyLooks && (printing || left <= nearlyGone) {
			// It ran out. A spool that was taken out while there is more on it may come back.
			delete(b.data.Left, key)
			b.dirty = true
		}
	}
	if b.dirty && (!printing || now.Sub(b.saved) >= spoolSaving) {
		b.saveLocked()
	}
}

// needs is how many g of one filament the slicer counted; 0 when the file does not say.
func (a *GcodeAnalysis) needs(tool int) float64 {
	list, tools := a.FilamentGrams, a.Tools
	if len(tools) == 0 {
		tools = []int{0}
	}
	if len(list) == len(tools) { // one number for each filament in use
		order := append([]int(nil), tools...)
		sort.Ints(order)
		for i, t := range order {
			if t == tool {
				return list[i]
			}
		}
	}
	if tool >= 0 && tool < len(list) {
		return list[tool]
	}
	return 0
}

// shortSpools says, for people, where a print needs more than there is.
func (s *OpenS1Server) shortSpools(a *GcodeAnalysis, slots []AceSlot, mapping map[int]int, ace bool) []string {
	need := map[string]float64{}
	tools := a.Tools
	if len(tools) == 0 {
		tools = []int{0}
	}
	for _, t := range tools {
		key := holderSpool
		if ace {
			slot, ok := mapping[t]
			if !ok {
				continue
			}
			key = strconv.Itoa(slot)
		}
		need[key] += a.needs(t)
	}
	keys := make([]string, 0, len(need))
	for k := range need {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []string{}
	for _, k := range keys {
		left, known := s.spools.left(k)
		if !known || need[k] <= 0 || need[k]+spoolReserve <= left {
			continue
		}
		if k == holderSpool {
			out = append(out, fmt.Sprintf("About %.0f g are left on the spool, and this print needs %.0f g.", left, need[k]))
			continue
		}
		n, _ := strconv.Atoi(k)
		text := fmt.Sprintf("Slot %d has about %.0f g left, and this print needs %.0f g.", n+1, left, need[k])
		if next := s.refillSlot(slots, n, mapping); next >= 0 {
			text += fmt.Sprintf(" It goes on with slot %d then.", next+1)
		}
		out = append(out, text)
	}
	return out
}

// refillSlot finds the slot the engine would go on with when this one runs out; -1 for none.
func (s *OpenS1Server) refillSlot(slots []AceSlot, empty int, mapping map[int]int) int {
	if on, known := hubSays(s.klipper.GetStatusSnapshot(), "auto_refill"); !known || !on {
		return -1
	}
	var want *AceSlot
	for i := range slots {
		if slots[i].Index == empty {
			want = &slots[i]
		}
	}
	if want == nil || want.Type == "" {
		return -1
	}
	for _, sl := range slots {
		if sl.Index != empty && sl.Status != "empty" && sl.Status != "" && strings.EqualFold(sl.Type, want.Type) && colorDistance(sl.Color, want.Color) < 12 {
			return sl.Index
		}
	}
	return -1
}

// spoolCheck keeps what shortSpools found about the file on the touchscreen: reading through a big
// file takes seconds, and the screen must not wait for it.
type spoolCheck struct {
	mu       sync.Mutex
	key      string
	analysis *GcodeAnalysis
}

// spoolWarning is shortSpools for a file of the printer; "" while the file is still being read.
func (s *OpenS1Server) spoolWarning(rel string) string {
	if s.spools == nil || len(s.spools.all()) == 0 {
		return ""
	}
	full, clean, err := s.safeGcodePath(rel)
	if err != nil {
		return ""
	}
	key := fmt.Sprintf("%s %d", clean, fileSize(full))
	c := &s.spoolCheck
	c.mu.Lock()
	a := c.analysis
	if c.key != key {
		c.key, c.analysis, a = key, nil, nil
		go func() {
			got, err := AnalyzeGcode(full, loadSDWhitelist(s.printerCfg))
			if err != nil {
				return
			}
			c.mu.Lock()
			if c.key == key {
				c.analysis = got
			}
			c.mu.Unlock()
		}()
	}
	c.mu.Unlock()
	if a == nil {
		return ""
	}
	slots, ace := aceSlots(s.klipper.GetStatusSnapshot())
	var mapping map[int]int
	if ace {
		if mapping, err = MapToolsToSlots(a, slots, nil); err != nil {
			return ""
		}
	}
	return strings.Join(s.shortSpools(a, slots, mapping, ace), " ")
}

func (s *OpenS1Server) registerSpoolRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/ace/spools", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Slot string   `json:"slot"` // "0" to "15", or "ext" for the holder
				Left *float64 `json:"left"` // g; null when it is not known
			}
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body) != nil {
				s.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			grams := -1.0
			if body.Left != nil {
				if grams = *body.Left; grams < 0 {
					s.writeError(w, http.StatusBadRequest, "there cannot be less than nothing on a spool")
					return
				}
			}
			if err := s.spools.set(body.Slot, grams); err != nil {
				s.writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"left": s.spools.all(), "full": fullSpool})
	})
}
