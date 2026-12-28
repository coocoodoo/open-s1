package main

import (
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// What the printer has learned: per filament how the pressure in the nozzle behaves and how much
// plastic it needs, when vibration was last measured, and which part of the bed was measured last.
// The engine forgets its flow results at the start of every print.

type FilamentCal struct {
	Key      string    `json:"key"`
	Type     string    `json:"type"`
	Color    [3]int    `json:"color"`
	Nozzle   float64   `json:"nozzle"`
	Temp     int       `json:"temp"`
	External bool      `json:"external,omitempty"` // from the spool holder, whatever its colour
	K        float64   `json:"k"`                  // pressure advance in use; 0 = not measured
	Values   []float64 `json:"values,omitempty"`   // the measurements it is based on
	KAt      int64     `json:"k_at,omitempty"`
	Flow     float64   `json:"flow"` // amount of plastic from the guided test, 1 = calculated amount; 0 = not tested
	FlowAt   int64     `json:"flow_at,omitempty"`
}

type ShaperCal struct {
	At    int64   `json:"at,omitempty"`
	Hours float64 `json:"hours"` // print hours at that time
	X     string  `json:"x,omitempty"`
	Y     string  `json:"y,omitempty"`
}

type calData struct {
	Filaments  map[string]*FilamentCal `json:"filaments"`
	Shaper     ShaperCal               `json:"shaper"`
	MeshArea   *meshArea               `json:"mesh_area,omitempty"`   // nil: the whole bed was measured last
	Map        *bedMapNote             `json:"map,omitempty"`         // the bed map Open S1 measured, see keepBedMap
	DynamicOff bool                    `json:"dynamic_off,omitempty"` // Open S1 turned enable_dyna_PA off
	Test       *FlowTest               `json:"test,omitempty"`        // flow test waiting for the user's choice
	Layer      *LayerTest              `json:"layer,omitempty"`       // first layer test waiting for the user's choice
	Ghost      *GhostTest              `json:"ghost,omitempty"`       // ghosting test waiting for the user's choice
	OuterAccel int                     `json:"outer_accel,omitempty"` // chosen in the last ghosting test, for the slicer
	NozzleTemp float64                 `json:"nozzle_temp,omitempty"` // at which the plastic in the nozzle was printed
	Presses    int                     `json:"presses,omitempty"`     // how often the nozzle was pressed clean
	Job        *savedJob               `json:"job,omitempty"`         // the print that is running
}

type savedJob struct {
	File   string           `json:"file"`
	Spools map[int]jobSpool `json:"spools"`
	KeepK  bool             `json:"keep_k"`
}

type CalMemory struct {
	mu     sync.Mutex
	saveMu sync.Mutex // one save at a time, each with the newest data; never held while mu is wanted by a reader
	saver  saver
	path   string
	data   calData
}

func NewCalMemory(dir string) *CalMemory {
	m := &CalMemory{path: filepath.Join(dir, "calibration.json")}
	if !loadSaved(m.path, &m.data) {
		m.data = calData{}
	}
	if m.data.Filaments == nil {
		m.data.Filaments = map[string]*FilamentCal{}
	}
	return m
}

// update changes the data and writes it to disk.
func (m *CalMemory) update(fn func(d *calData)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	fn(&m.data)
	m.mu.Unlock()
	// Writing waits for the flash, for seconds when a big file is being stored. The touchscreen
	// reads these values for every picture, so it must not wait for that.
	m.saver.save(func() {
		m.saveMu.Lock()
		defer m.saveMu.Unlock()
		m.mu.Lock()
		b, err := json.MarshalIndent(m.data, "", " ")
		m.mu.Unlock()
		if err == nil {
			_ = writeFileAtomic(m.path, b)
		}
	})
}

func (m *CalMemory) read(fn func(d *calData)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	fn(&m.data)
}

func (m *CalMemory) filament(key string) (f FilamentCal, ok bool) {
	m.read(func(d *calData) {
		if p := d.Filaments[key]; p != nil && key != "" {
			f, ok = *p, true
		}
	})
	return f, ok
}

func (m *CalMemory) list() []FilamentCal {
	out := []FilamentCal{}
	m.read(func(d *calData) {
		for _, f := range d.Filaments {
			out = append(out, *f)
		}
	})
	sort.Slice(out, func(i, j int) bool { return max(out[i].KAt, out[i].FlowAt) > max(out[j].KAt, out[j].FlowAt) })
	return out
}

func (m *CalMemory) forget(key string) {
	m.update(func(d *calData) { delete(d.Filaments, key) })
}

// spool is what identifies a filament: material and colour, for one nozzle and temperature. The
// printer does not know the colour on the external spool, so there is one entry per material.
type spool struct {
	Type     string
	Color    [3]int
	Nozzle   float64
	Temp     float64
	External bool
}

func (s spool) key() string {
	if s.Type == "" || s.Nozzle <= 0 || s.Temp < 170 {
		return "" // not enough to recognise it again
	}
	color := fmt.Sprintf("%02x%02x%02x", s.Color[0]&255, s.Color[1]&255, s.Color[2]&255)
	if s.External {
		color = "external"
	}
	return fmt.Sprintf("%s|%s|%.2f|%d", strings.ToUpper(s.Type), color, s.Nozzle, s.temp())
}

func (s spool) temp() int { return int(math.Round(s.Temp/10)) * 10 }

func (d *calData) entry(s spool) *FilamentCal {
	k := s.key()
	f := d.Filaments[k]
	if f == nil {
		f = &FilamentCal{Key: k, Type: s.Type, Color: s.Color, Nozzle: s.Nozzle, Temp: s.temp(), External: s.External}
		d.Filaments[k] = f
	}
	return f
}

// setK stores a value that was measured at least twice with the same outcome.
func (m *CalMemory) setK(s spool, k float64, values []float64) {
	if s.key() == "" {
		return
	}
	m.update(func(d *calData) {
		f := d.entry(s)
		f.K, f.KAt, f.Values = k, time.Now().Unix(), append([]float64{}, values...)
	})
}

// measureAgain drops the pressure value, so that the next print measures it.
func (m *CalMemory) measureAgain(key string) {
	m.update(func(d *calData) {
		if f := d.Filaments[key]; f != nil {
			f.K, f.KAt, f.Values = 0, 0, nil
		}
	})
}

func (m *CalMemory) setFlow(s spool, flow float64) {
	m.update(func(d *calData) {
		f := d.entry(s)
		f.Flow, f.FlowAt = math.Round(flow*1000)/1000, time.Now().Unix()
	})
}

// savedConfig reads a section the way the engine does: printer.cfg, then the calibration results
// it keeps in a second file next to it.
func (s *OpenS1Server) savedConfig(section string) map[string]string {
	out := map[string]string{}
	for k, v := range cfgSection(s.printerCfg, section) {
		out[k] = v
	}
	// The screen asks for this with every picture, so the files are not read each time.
	mutable := filepath.Join(filepath.Dir(s.printerCfg), "printer_mutable.cfg")
	v, ok := smallFiles.parsed(mutable, "json", func(text string) any {
		var doc map[string]map[string]any
		if json.Unmarshal([]byte(text), &doc) != nil {
			return nil
		}
		if doc == nil {
			doc = map[string]map[string]any{}
		}
		return doc
	})
	if !ok {
		return out
	}
	if doc, isJSON := v.(map[string]map[string]any); isJSON {
		for k, v := range doc[section] {
			out[strings.ToLower(k)] = toString(v)
		}
		return out
	}
	for k, v := range cfgSection(mutable, section) {
		out[k] = v
	}
	return out
}
