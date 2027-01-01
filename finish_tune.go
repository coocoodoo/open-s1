package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"
)

// A tune on the motors when a print is done.
//
// A stepper motor hums at the rate of its steps, so a move at the right speed
// is a note: speed (mm/s) = pitch (Hz) x the distance of one full step. The
// head plays by going left and right at the very front, above the print, and
// then goes back to where it parked. It never goes down.
//
// It does not play where it parks: that is the waste chute at the back, and
// the brush and the lever that clears the filament away stand right beside it
// (seen by the user: the head ran into the lever on every note).
//
// The melodies are old enough to belong to everyone; the note lists are ours.

type finishTune struct {
	Key   string  `json:"key"`
	Title string  `json:"title"`
	beat  float64 // seconds
	score string  // "E4 F4:2 R:.5": note or R for a rest, then the beats (1 when left out)
}

var finishTunes = []finishTune{
	{Key: "ode", Title: "Ode to Joy (Beethoven)", beat: 0.40, score: `
		E4 E4 F4 G4 G4 F4 E4 D4 C4 C4 D4 E4 E4:1.5 D4:.5 D4:2
		E4 E4 F4 G4 G4 F4 E4 D4 C4 C4 D4 E4 D4:1.5 C4:.5 C4:2
		D4 D4 E4 C4 D4 E4:.5 F4:.5 E4 C4 D4 E4:.5 F4:.5 E4 D4 C4 D4 G3:2
		E4 E4 F4 G4 G4 F4 E4 D4 C4 C4 D4 E4 D4:1.5 C4:.5 C4:2`},
	{Key: "elise", Title: "Für Elise (Beethoven)", beat: 0.19, score: `
		E5 D#5 E5 D#5 E5 B4 D5 C5 A4:2 R C4 E4 A4 B4:2 R E4 G#4 B4 C5:2 R E4 E5 D#5
		E5 D#5 E5 B4 D5 C5 A4:2 R C4 E4 A4 B4:2 R E4 C5 B4 A4:3 R E5 D#5
		E5 D#5 E5 B4 D5 C5 A4:2 R C4 E4 A4 B4:2 R E4 G#4 B4 C5:2 R E4 E5 D#5
		E5 D#5 E5 B4 D5 C5 A4:2 R C4 E4 A4 B4:2 R E4 C5 B4 A4:2 R B4 C5 D5
		E5:3 G4 F5 E5 D5:3 F4 E5 D5 C5:3 E4 D5 C5 B4:2 R E4 E5 R E5 D#5
		E5 D#5 E5 B4 D5 C5 A4:2 R C4 E4 A4 B4:2 R E4 C5 B4 A4:4`},
	{Key: "bells", Title: "Jingle Bells (Pierpont)", beat: 0.34, score: `
		E4 E4 E4:2 E4 E4 E4:2 E4 G4 C4:1.5 D4:.5 E4:3 R
		F4 F4 F4:1.5 F4:.5 F4 E4 E4 E4:.5 E4:.5 E4 D4 D4 E4 D4:2 G4:2
		E4 E4 E4:2 E4 E4 E4:2 E4 G4 C4:1.5 D4:.5 E4:3 R
		F4 F4 F4:1.5 F4:.5 F4 E4 E4 E4:.5 E4:.5 G4 G4 F4 D4 C4:3 R`},
}

// tuneShortTitle is a tune's title without its composer, for a narrow place.
func tuneShortTitle(key string) string {
	t, ok := tuneByKey(key)
	if !ok {
		t = finishTunes[0]
	}
	title, _, _ := strings.Cut(t.Title, " (")
	return title
}

// nextTuneKey steps through the tunes, around from the last to the first.
func nextTuneKey(key string) string {
	for i, t := range finishTunes {
		if t.Key == key {
			return finishTunes[(i+1)%len(finishTunes)].Key
		}
	}
	return finishTunes[0].Key
}

func tuneByKey(key string) (finishTune, bool) {
	for _, t := range finishTunes {
		if t.Key == key {
			return t, true
		}
	}
	return finishTune{}, false
}

type tuneNote struct {
	hz      float64 // 0 is a rest
	seconds float64
}

// notePitch gives the pitch of a name like "A4" or "D#5" in Hz.
func notePitch(name string) (float64, error) {
	semis := map[byte]int{'C': 0, 'D': 2, 'E': 4, 'F': 5, 'G': 7, 'A': 9, 'B': 11}
	if len(name) < 2 {
		return 0, fmt.Errorf("no such note: %q", name)
	}
	n, ok := semis[name[0]]
	rest := name[1:]
	if !ok {
		return 0, fmt.Errorf("no such note: %q", name)
	}
	if rest[0] == '#' {
		n, rest = n+1, rest[1:]
	}
	var octave int
	if _, err := fmt.Sscanf(rest, "%d", &octave); err != nil || len(rest) != 1 {
		return 0, fmt.Errorf("no such note: %q", name)
	}
	midi := 12*(octave+1) + n
	return 440 * math.Pow(2, float64(midi-69)/12), nil
}

func (t finishTune) notes() ([]tuneNote, error) {
	var out []tuneNote
	for _, tok := range strings.Fields(t.score) {
		name, beats := tok, 1.0
		if i := strings.IndexByte(tok, ':'); i >= 0 {
			name = tok[:i]
			if _, err := fmt.Sscanf(tok[i+1:], "%g", &beats); err != nil || beats <= 0 {
				return nil, fmt.Errorf("no such length: %q", tok)
			}
		}
		n := tuneNote{seconds: beats * t.beat}
		if name != "R" {
			hz, err := notePitch(name)
			if err != nil {
				return nil, err
			}
			n.hz = hz
		}
		out = append(out, n)
	}
	return out, nil
}

// Where and how the head plays.
const (
	tuneFullStep = 0.4   // mm of travel for one cycle of the hum: two full steps of 0.2 mm (40 mm a turn, 200 steps); tried by ear on the printer, one full step was an octave too low and too quiet
	tuneClear    = 10.0  // mm the nozzle plays above the highest point of the print
	tuneClearMin = 5.0   // mm: with less room than this above the print there is no tune
	tuneXMin     = 40.0  // the strip the head plays in
	tuneXMax     = 225.0 //
	tuneFront    = 5.0   // mm: Y where it plays. The cutter's stop is at the front too, but from X 259 on
	tuneOutOfWay = 240.0 // mm: Y in front of the chute, the brush and the lever
	tuneAccel    = 20000 // mm/s2: a note has to be at its speed at once
	tuneMinSpeed = 4.0   // mm/s
	tuneMaxSpeed = 300.0 // mm/s
)

// tuneMoves turns the notes into moves along X, starting at x. A note goes the
// other way than the one before, which also sets it apart from its neighbour;
// where the strip ends it goes on the same way after a short breath.
func tuneMoves(notes []tuneNote, x, mmPerCycle float64) []string {
	var out []string
	dir := 1.0
	if x > (tuneXMin+tuneXMax)/2 {
		dir = -1
	}
	for _, n := range notes {
		if n.hz == 0 {
			out = append(out, fmt.Sprintf("G4 P%d", int(n.seconds*1000)))
			continue
		}
		speed := clampF(n.hz*mmPerCycle, tuneMinSpeed, tuneMaxSpeed)
		dist := speed * n.seconds
		room := func(d float64) float64 {
			if d > 0 {
				return tuneXMax - x
			}
			return x - tuneXMin
		}
		next := -dir
		if room(next) < dist {
			if room(dir) >= dist || room(dir) > room(next) {
				next = dir
				out = append(out, "G4 P25")
			}
		}
		dist = math.Min(dist, room(next))
		dir = next
		x += dir * dist
		out = append(out, fmt.Sprintf("G1 X%.2f F%.0f", x, speed*60))
	}
	return out
}

var errTuneNoRoom = errors.New("there is not enough room above the print for a tune")

// tuneScript is the whole tune as one script for the engine, from where the
// head stands. It ends where it began, except for the height, and with the
// settings it found. top is the highest point the nozzle reached in the print
// that may still stand on the bed: the head crosses the plate and plays
// tuneClear above it, and not at all when the printer is too low for
// tuneClearMin. It never goes down.
func tuneScript(t finishTune, st map[string]any, mmPerCycle, top float64) (string, error) {
	th, _ := st["toolhead"].(map[string]any)
	homed := toString(th["homed_axes"])
	pos, _ := th["position"].([]any)
	limit, _ := th["axis_maximum"].([]any)
	if !strings.Contains(homed, "x") || !strings.Contains(homed, "y") || !strings.Contains(homed, "z") || len(pos) < 3 || len(limit) < 3 {
		return "", errors.New("the printer has to be homed for a tune")
	}
	notes, err := t.notes()
	if err != nil {
		return "", err
	}
	fromX, fromY, z := toFloat(pos[0]), toFloat(pos[1]), toFloat(pos[2])
	x := clampF(fromX, tuneXMin, tuneXMax)
	accel := toFloat(th["max_accel"])
	if accel <= 0 {
		accel = 5000
	}
	lines := []string{"SAVE_GCODE_STATE NAME=opens1_tune", "G90"}
	play := math.Max(z, math.Min(top+tuneClear, toFloat(limit[2])-5))
	if play < top+tuneClearMin {
		return "", errTuneNoRoom
	}
	if play > z+0.05 {
		lines = append(lines, fmt.Sprintf("G1 Z%.2f F900", play))
	}
	// Up is done before anything goes sideways. Out of the chute and back into it the way is
	// straight along Y, as in the printer's own macros: sideways there are the brush and the lever.
	lines = append(lines, "M400")
	behind := fromY > tuneOutOfWay
	if behind {
		lines = append(lines, fmt.Sprintf("G1 Y%.2f F6000", tuneOutOfWay))
	}
	lines = append(lines, fmt.Sprintf("G1 X%.2f Y%.2f F9000", x, tuneFront), "M400", fmt.Sprintf("M204 S%d", tuneAccel))
	lines = append(lines, tuneMoves(notes, x, mmPerCycle)...)
	lines = append(lines, "M400", fmt.Sprintf("M204 S%.0f", accel))
	if behind {
		lines = append(lines, fmt.Sprintf("G1 X%.2f Y%.2f F9000", fromX, tuneOutOfWay))
	}
	lines = append(lines, fmt.Sprintf("G1 X%.2f Y%.2f F6000", fromX, fromY), "M400")
	lines = append(lines, fmt.Sprintf("M204 S%.0f", accel), "RESTORE_GCODE_STATE NAME=opens1_tune")
	return strings.Join(lines, "\n"), nil
}

type tuneWatch struct {
	mu      sync.Mutex
	last    string    // the engine's print state at the last look
	pending bool      // a print ended well, the tune waits for the printer to be free
	top     float64   // mm: the highest the nozzle was seen in the last print, 0 when it was not watched from its start
	watched bool      // that print was seen from its start
	since   time.Time //
	playing bool
	played  int // the print that has had its tune already, see tuneAtEnd and printRun
	waited  int // looks at "standby", which the engine shows before it says how the print ended
}

// printRun counts the prints, from 1. The engine's state alone does not tell a new print from one that
// heats once more.
func (s *OpenS1Server) printRun() int {
	s.clock.mu.Lock()
	defer s.clock.mu.Unlock()
	return s.clock.run + 1
}

// tuneIsDue says whether the print that ends now still has to get its tune.
func (s *OpenS1Server) tuneIsDue() bool {
	w, run := &s.tune, s.printRun()
	w.mu.Lock()
	defer w.mu.Unlock()
	return s.settings.Get().FinishTune && w.watched && w.top > 0 && w.played != run && !w.playing
}

func (s *OpenS1Server) tuneRuns() bool {
	s.tune.mu.Lock()
	defer s.tune.mu.Unlock()
	return s.tune.playing
}

// tuneAtEnd plays the tune while the print waits at its very end, see endWaitGcode: the part is done,
// and the engine still knows where the plate is. loaded says that there is filament in the nozzle.
func (s *OpenS1Server) tuneAtEnd(loaded bool) {
	if !s.tuneIsDue() {
		return
	}
	w, run := &s.tune, s.printRun()
	w.mu.Lock()
	w.playing, w.played = true, run
	top := w.top
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.playing = false
		w.mu.Unlock()
	}()
	cfg := s.settings.Get()
	t, ok := tuneByKey(cfg.FinishTuneName)
	st := s.poll()
	if state := s.activePrintState(); !ok || state == "" || strings.HasPrefix(state, "cancel") || strings.HasPrefix(state, "paus") {
		return
	}
	script, err := tuneScript(t, st, tuneFullStep, top)
	if err != nil {
		log.Printf("[tune] not played: %v", err)
		return
	}
	pull := func(mm, speed int) string { // nothing may drip on the part on the way
		if !loaded {
			return ""
		}
		return fmt.Sprintf("SAVE_GCODE_STATE NAME=opens1_tune_pull\nM83\nG1 E%d F%d\nRESTORE_GCODE_STATE NAME=opens1_tune_pull\n", mm, speed)
	}
	log.Printf("[tune] playing %q above a print of %.1f mm", t.Key, top)
	if err := s.klipper.RunGcode(pull(-4, 1800) + script + "\n" + pull(4, 300)); err != nil {
		log.Printf("[tune] cut short: %v", err)
		if end := s.klipper.RunGcode(tuneCleanUp(script)); end != nil {
			log.Printf("[tune] after a tune that was cut short: %v", end)
		}
	}
}

// playTune plays now. It refuses while the printer does anything else.
func (s *OpenS1Server) playTune(key string, mmPerCycle float64) error {
	t, ok := tuneByKey(key)
	if !ok {
		return fmt.Errorf("no such tune: %q", key)
	}
	if why := s.busyReason(); why != "" {
		return errors.New(why)
	}
	w := &s.tune
	w.mu.Lock()
	if w.playing {
		w.mu.Unlock()
		return errors.New("a tune is playing")
	}
	w.playing = true
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.playing = false
		w.mu.Unlock()
	}()
	st := s.klipper.GetStatusSnapshot()
	w.mu.Lock()
	top := w.top // of the last print, which may still stand on the bed
	w.mu.Unlock()
	if top == 0 { // nothing known: something tall may stand on the plate that has to be crossed
		th, _ := st["toolhead"].(map[string]any)
		if limit, _ := th["axis_maximum"].([]any); len(limit) >= 3 {
			top = toFloat(limit[2]) - 5 - tuneClear // as high as it goes
		}
	}
	script, err := tuneScript(t, st, mmPerCycle, top)
	if err != nil {
		return err
	}
	log.Printf("[tune] playing %q above a print of %.1f mm", key, top)
	if err := s.klipper.RunGcode(script); err != nil {
		// Cut short, by a stop or an error: the acceleration of a print and the saved modes come
		// back all the same. These are the script's own last two lines.
		if end := s.klipper.RunGcode(tuneCleanUp(script)); end != nil {
			log.Printf("[tune] after a tune that was cut short: %v", end)
		}
		return err
	}
	return nil
}

// tuneCleanUp is what a tune's script ends with: the acceleration as it was, and the saved modes.
func tuneCleanUp(script string) string {
	lines := strings.Split(script, "\n")
	return strings.Join(lines[max(len(lines)-2, 0):], "\n")
}

// tickTune plays the chosen tune once after a print that ended well, as soon
// as the printer has nothing else to do, if it was not played at the end of the print file already.
// Never after a cancelled or failed print, and not after Open S1's own jobs.
func (s *OpenS1Server) tickTune(now time.Time) {
	cfg := s.settings.Get()
	st := s.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	th, _ := st["toolhead"].(map[string]any)
	state, file := toString(ps["state"]), toString(ps["filename"])
	w, run := &s.tune, s.printRun()
	w.mu.Lock()
	if state == "standby" && (w.last == "printing" || w.last == "paused") && w.waited < endingTicks {
		w.waited++
		w.mu.Unlock()
		return
	}
	w.waited = 0
	if state != w.last {
		was := w.last
		w.last = state
		switch {
		case state == "printing" && was != "paused": // a new print: what is known of the old one no longer counts
			// Seen from its start only if Open S1 looked at the printer before it began.
			w.top, w.watched, w.pending = 0, was != "", false
		case state == "complete" && (was == "printing" || was == "paused") && cfg.FinishTune && file != "" && !ownJob(file):
			if w.played == run {
				break
			}
			if w.watched && w.top > 0 {
				w.pending, w.since = true, now
			} else {
				log.Printf("[tune] not played: the print was not watched from its start, so its height is not known")
			}
		case state != "complete":
			w.pending = false
		}
	}
	if state == "printing" || state == "paused" {
		w.top = tuneTop(w.top, th)
	}
	if !w.pending || w.playing || now.Sub(w.since) < 3*time.Second {
		w.mu.Unlock()
		return
	}
	if now.Sub(w.since) > 10*time.Minute { // too late to be the end of that print
		w.pending = false
		w.mu.Unlock()
		return
	}
	w.mu.Unlock()
	s.slack.mu.Lock()
	unloading := s.slack.unloading
	s.slack.mu.Unlock()
	if unloading || s.busyReason() != "" {
		return
	}
	w.mu.Lock()
	w.pending = false
	w.mu.Unlock()
	go func() {
		if err := s.playTune(cfg.FinishTuneName, tuneFullStep); err != nil {
			log.Printf("[tune] not played: %v", err)
		}
	}()
}

// tuneTop is the highest the nozzle was in a print so far, with one more look at the toolhead.
// While the printer homes Z it claims a height far above its own top, because it starts the search
// for the plate from there. A print homes at its start, so that height came in as the height of the
// print and there was never room for a tune (seen on the printer on 2026-12-29: no tune after a
// 20 mm cube). A height the printer cannot reach is not one the nozzle was at.
func tuneTop(top float64, toolhead map[string]any) float64 {
	pos, _ := toolhead["position"].([]any)
	if len(pos) < 3 {
		return top
	}
	z := toFloat(pos[2])
	if limit, _ := toolhead["axis_maximum"].([]any); len(limit) >= 3 && z > toFloat(limit[2]) {
		return top
	}
	return math.Max(top, z)
}

func (s *OpenS1Server) registerTuneRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/tune", func(w http.ResponseWriter, r *http.Request) {
		cfg := s.settings.Get()
		s.writeJSON(w, http.StatusOK, map[string]any{"tunes": finishTunes, "enabled": cfg.FinishTune, "name": cfg.FinishTuneName})
	})
	mux.HandleFunc("/opens1/tune/play", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		var body struct {
			Name       string  `json:"name"`
			MMPerCycle float64 `json:"mm_per_cycle"` // for trying another octave; 0 is the usual one
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Name == "" {
			body.Name = s.settings.Get().FinishTuneName
		}
		mm := tuneFullStep
		if body.MMPerCycle > 0 {
			mm = clampF(body.MMPerCycle, 0.01, 1)
		}
		if _, ok := tuneByKey(body.Name); !ok {
			s.writeError(w, http.StatusBadRequest, "no such tune")
			return
		}
		if why := s.busyReason(); why != "" {
			s.writeError(w, http.StatusConflict, why)
			return
		}
		go func() {
			if err := s.playTune(body.Name, mm); err != nil {
				log.Printf("[tune] not played: %v", err)
			}
		}()
		s.writeJSON(w, http.StatusOK, map[string]any{"result": "ok"})
	})
}
