package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// A pause before a chosen layer, to change the colour or to put in a magnet or a nut.
//
// The open engine takes the list and stops between the two lines of the file where the layer begins.
// Anycubic's engine knows nothing of it: there Open S1 watches the layer and asks for a pause, which
// comes after the moves that are planned already, some seconds into the layer.
//
// Files can have pauses of their own (OrcaSlicer: right click on the layer slider, "Add pause").
// Anycubic's engine drops these lines without a word. So they are replaced when a file is prepared:
// a mark, and a short wait in which Open S1 finds the mark and asks for the pause.

const (
	pauseMark     = ";OPENS1_PAUSE"
	pauseWaitLine = "G4 P9000 ;OPENS1_WAIT" // the open engine leaves lines with this mark out
	mostPauses    = 50
)

var pauseWords = map[string]bool{"PAUSE": true, "M600": true, "M601": true, "M0": true, "M1": true, "M226": true}

type pausePlan struct {
	mu      sync.Mutex
	saver   saver
	path    string
	data    pauseData
	started bool // the print of this list has been seen running
	near    bool // somebody looks often, because the layer is close
	waits   int  // looks at a layer that was reached while the print had not stopped yet
	why     string
}

type pauseData struct {
	File   string  `json:"file"`
	Layers []int   `json:"layers"` // still to come
	Marks  []int64 `json:"marks"`  // where the file itself wants to pause, in bytes; still to come
	// The first layer check stops the print before layer 2. Own: the user wanted a pause there, too.
	Check bool `json:"check,omitempty"`
	Own   bool `json:"own,omitempty"`
	// The print stands still only for that look. Kept in the file: after a restart of Open S1 somebody
	// has to finish it, or the print would wait for ever.
	Looking bool `json:"looking,omitempty"`
}

func newPausePlan(dir string) *pausePlan {
	p := &pausePlan{path: filepath.Join(dir, "pauses.json")}
	loadSaved(p.path, &p.data)
	return p
}

func (p *pausePlan) saveLocked() {
	data := p.data
	p.saver.save(func() {
		if saveInBackground {
			p.mu.Lock()
			data = p.data
			p.mu.Unlock()
		}
		raw, err := json.Marshal(data)
		if err == nil {
			err = writeFileAtomic(p.path, raw)
		}
		if err != nil {
			log.Printf("[pause] not saved: %v", err)
		}
	})
}

func cleanLayers(in []int, above int) []int {
	seen, out := map[int]bool{}, []int{}
	for _, n := range in {
		if n > above && n > 1 && n < 100000 && !seen[n] && len(out) < mostPauses {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Ints(out)
	return out
}

// begin is called for every print that starts.
func (p *pausePlan) begin(file string, layers []int, marks []int64, check bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.data = pauseData{File: file, Layers: cleanLayers(layers, 0), Marks: marks, Check: check, Own: slices.Contains(layers, 2)}
	if check {
		p.data.Layers = cleanLayers(append(p.data.Layers, 2), 0)
	}
	p.started, p.why = false, ""
	p.saveLocked()
}

func (p *pausePlan) list() (file string, layers []int) {
	if p == nil {
		return "", []int{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.data.File, append([]int{}, p.data.Layers...)
}

// shown is the list without the stop for the first layer check, which nobody has asked for.
func (p *pausePlan) shown() (file string, layers []int) {
	file, layers = p.list()
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.data.Check && !p.data.Own && len(layers) > 0 && layers[0] == 2 {
		layers = layers[1:]
	}
	return
}

func (p *pausePlan) lookOver() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.data.Looking {
		p.data.Looking = false
		p.saveLocked()
	}
}

func (p *pausePlan) setWhy(why string) {
	p.mu.Lock()
	p.why = why
	p.mu.Unlock()
}

func samePrintFile(a, b string) bool {
	norm := func(s string) string { return strings.ToLower(strings.TrimPrefix(filepath.ToSlash(s), "/")) }
	return a != "" && norm(a) == norm(b)
}

// setPauses changes the list of the print that runs.
func (s *OpenS1Server) setPauses(layers []int) error {
	j := s.jobStatus()
	if !j.Active || j.Task {
		return errors.New("nothing is printing")
	}
	for _, n := range layers {
		if j.Layers > 0 && n > j.Layers {
			return fmt.Errorf("this print has %d layers", j.Layers)
		}
		if n <= j.Layer {
			return fmt.Errorf("layer %d has begun already", n)
		}
		if n < 2 {
			return errors.New("the first pause can come before layer 2")
		}
	}
	p := s.pauses
	p.mu.Lock()
	if !samePrintFile(p.data.File, j.File) {
		p.data = pauseData{File: j.File}
		p.started = false
	}
	p.data.Own = slices.Contains(layers, 2)
	if p.data.Check && j.Layer < 2 {
		layers = append(slices.Clone(layers), 2)
	}
	p.data.Layers = cleanLayers(layers, j.Layer)
	p.saveLocked()
	p.mu.Unlock()
	if j.State != "preparing" {
		return s.tellPauses()
	}
	return nil
}

// tellPauses gives the open engine the list when it has another one.
func (s *OpenS1Server) tellPauses() error {
	st := s.klipper.GetStatusSnapshot()
	if !engineLooksAfter(st, "pause_at") {
		return nil
	}
	sd, _ := st["virtual_sdcard"].(map[string]any)
	now := int(toFloat(sd["current_layer"]))
	_, layers := s.pauses.list()
	layers = cleanLayers(layers, now)
	var has []int
	list, _ := sd["pause_layers"].([]any)
	for _, v := range list {
		has = append(has, int(toFloat(v)))
	}
	if fmt.Sprint(cleanLayers(has, now)) == fmt.Sprint(layers) {
		return nil
	}
	_, err := s.klipper.Call("s1/pause_at", map[string]any{"layers": layers}, 5*time.Second)
	if err != nil {
		return errors.New(ExplainEngineError(err))
	}
	return nil
}

// tickPauses runs once a second.
func (s *OpenS1Server) tickPauses() {
	p := s.pauses
	if p == nil {
		return
	}
	st := s.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	sd, _ := st["virtual_sdcard"].(map[string]any)
	state, file := s.activePrintState(), toString(ps["filename"])
	p.mu.Lock()
	mine := samePrintFile(p.data.File, file)
	if state == "" || !mine {
		if p.started { // it is over
			p.data, p.started, p.why = pauseData{}, false, ""
			p.saveLocked()
		}
		p.mu.Unlock()
		return
	}
	p.started = true
	if state == "printing" {
		p.why = ""
	}
	look, own := state == "paused" && p.data.Looking, p.data.Own
	p.mu.Unlock()
	if look { // does nothing when it is being looked at already
		go s.checkFirstLayer(own)
	}

	if engineLooksAfter(st, "pause_at") {
		s.reachedLayer(int(toFloat(sd["current_layer"])), state == "paused")
		if state == "printing" {
			inBackground(func() {
				if err := s.tellPauses(); err != nil {
					log.Printf("[pause] %v", err)
				}
			})
		}
		return
	}
	if state != "printing" {
		return
	}
	if !s.pauseIfDue(sd) {
		p.mu.Lock()
		layer := int(toFloat(sd["current_layer"]))
		soon := !p.near && (len(p.data.Layers) > 0 && p.data.Layers[0] == layer+1)
		if soon {
			p.near = true
		}
		p.mu.Unlock()
		if soon {
			go s.watchClosely()
		}
	}
}

// reachedLayer takes the layers off the list that the engine has paused before.
func (s *OpenS1Server) reachedLayer(layer int, paused bool) {
	p := s.pauses
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.data.Layers) == 0 || p.data.Layers[0] > layer {
		return
	}
	now := p.data.Layers[len(cleanBelow(p.data.Layers, layer))-1] == layer
	if now && !paused && p.waits < stopsWithin {
		// The engine says the next layer as soon as it reads it, and stands still some seconds later.
		// Seen on the printer on 2026-12-31: the layer was crossed off, and when the print stood for
		// the camera nobody looked, no screen said why, and it did not go on by itself.
		p.waits++
		return
	}
	p.waits = 0
	switch {
	case !paused || !now:
	case layer == 2 && p.data.Check:
		p.why, p.data.Looking = checkingText, true
		s.klipper.pauseAsked.Store(time.Now().UnixNano())
		go s.checkFirstLayer(p.data.Own)
	default:
		p.why = fmt.Sprintf("Paused before layer %d, as you asked.", layer)
		s.notify.push(Notice{Title: "The print is paused", Text: plainName(p.data.File) + " waits before layer " + fmt.Sprint(layer) + ", as you asked.", Print: true})
		s.klipper.pauseAsked.Store(time.Now().UnixNano()) // this message is enough
	}
	p.data.Layers = cleanLayers(p.data.Layers, layer)
	p.saveLocked()
}

const stopsWithin = 60 // seconds

func cleanBelow(layers []int, upTo int) []int {
	n := 0
	for n < len(layers) && layers[n] <= upTo {
		n++
	}
	return layers[:n]
}

// pauseIfDue asks Anycubic's engine for the pause when its layer or its mark is reached.
func (s *OpenS1Server) pauseIfDue(sd map[string]any) bool {
	layer, at := int(toFloat(sd["current_layer"])), int64(toFloat(sd["file_position"]))
	p := s.pauses
	p.mu.Lock()
	due, check, why := false, false, ""
	if len(p.data.Layers) > 0 && p.data.Layers[0] <= layer {
		due, why = true, fmt.Sprintf("Paused at layer %d, as you asked.", layer)
		if check = p.data.Check && p.data.Layers[0] == 2 && layer == 2; check {
			why = checkingText
		} else if p.data.Check && p.data.Layers[0] == 2 && !p.data.Own { // too late for a look
			due = len(cleanBelow(p.data.Layers, layer)) > 1
		}
		p.data.Layers = cleanLayers(p.data.Layers, layer)
	}
	for len(p.data.Marks) > 0 && p.data.Marks[0] <= at {
		due, check, why = true, false, "The print file asked for a pause here."
		p.data.Marks = p.data.Marks[1:]
	}
	if due {
		p.why, p.data.Looking = why, check
		p.saveLocked()
	}
	file, own := p.data.File, p.data.Own
	p.mu.Unlock()
	if !due {
		return false
	}
	log.Printf("[pause] %s", why)
	inBackground(func() {
		if err := s.klipper.RunGcode("PAUSE"); err != nil {
			log.Printf("[pause] %v", err)
			s.pauses.lookOver()
			if !check {
				s.notices.add(Notice{Title: "The print did not pause", Text: sentence(ExplainEngineError(err)), Print: true})
			}
			return
		}
		if check {
			go s.checkFirstLayer(own)
			return
		}
		s.pauses.setWhy(why)
		s.notify.push(Notice{Title: "The print is paused", Text: plainName(file) + " waits for you. " + why, Print: true})
	})
	return true
}

const checkingText = "Looking at the first layer. It goes on by itself."

var closeLook = 250 * time.Millisecond

// watchClosely looks at the layer four times a second while the next one is the one to pause at.
func (s *OpenS1Server) watchClosely() {
	p := s.pauses
	defer func() {
		p.mu.Lock()
		p.near = false
		p.mu.Unlock()
	}()
	for s.activePrintState() == "printing" {
		raw, err := s.klipper.Call("objects/query", map[string]any{"objects": map[string]any{"virtual_sdcard": nil}}, 3*time.Second)
		var out struct {
			Status map[string]map[string]any `json:"status"`
		}
		if err == nil && json.Unmarshal(raw, &out) == nil {
			if s.pauseIfDue(out.Status["virtual_sdcard"]) {
				return
			}
		}
		_, layers := p.list()
		if len(layers) == 0 {
			return
		}
		time.Sleep(closeLook)
	}
}

// pauseReason says why the print stands still, as far as anybody knows.
func (s *OpenS1Server) pauseReason(st map[string]any) string {
	if s.pauses != nil {
		s.pauses.mu.Lock()
		why := s.pauses.why
		s.pauses.mu.Unlock()
		if why != "" {
			return why
		}
	}
	ps, _ := st["print_stats"].(map[string]any)
	text := toString(ps["message"])
	if text == "" {
		hub, _ := st["filament_hub"].(map[string]any)
		text = toString(hub["last_error"]) // the open engine
	}
	if text == "" {
		return ""
	}
	return sentence(explainEngineText(text))
}

func (s *OpenS1Server) registerPauseRoutes(mux *http.ServeMux) {
	// GET gives the layers the running print will pause before, POST {"layers":[12,40]} sets them.
	mux.HandleFunc("/opens1/pause_at", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Layers []int `json:"layers"`
			}
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&body) != nil {
				s.writeError(w, http.StatusBadRequest, "say the layers as numbers")
				return
			}
			if err := s.setPauses(body.Layers); err != nil {
				s.writeError(w, http.StatusConflict, sentence(err.Error()))
				return
			}
		}
		file, layers := s.pauses.shown()
		s.writeJSON(w, http.StatusOK, map[string]any{"file": file, "layers": layers,
			"exact": engineLooksAfter(s.klipper.GetStatusSnapshot(), "pause_at")})
	})
}
