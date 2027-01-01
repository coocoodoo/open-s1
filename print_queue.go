package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// The waiting list, and a print that starts later.
//
// Nobody but a person can take a print off the plate. So the next print of the list only ever starts
// when somebody says that the plate is empty, and a print for later is asked about when it is
// planned: it is dropped as soon as anything else was printed in the meantime.

const (
	queueLongest  = 50
	laterLongest  = 7 * 24 * time.Hour
	laterPatience = 30 * time.Minute // a printer that is busy at the time may take this long to finish
	laterTooLate  = 15 * time.Minute // and one that was switched off must not begin hours afterwards
	dryLongest    = 12               // hours
)

type queuedPrint struct {
	ID          int64       `json:"id"`
	File        string      `json:"file"`
	Slots       map[int]int `json:"slots,omitempty"`
	Calibration string      `json:"calibration,omitempty"`
	PauseAt     []int       `json:"pause_at,omitempty"`
	Added       int64       `json:"added"`
}

func (q queuedPrint) options() PrintOptions {
	return PrintOptions{Slots: q.Slots, Calibration: q.Calibration, PauseAt: q.PauseAt}
}

type laterPrint struct {
	queuedPrint
	At       int64       `json:"at"` // Unix seconds, by the printer's clock
	DryHours int         `json:"dry_hours,omitempty"`
	Dry      map[int]int `json:"dry,omitempty"` // how warm, by ACE
	Drying   bool        `json:"drying,omitempty"`
	Size     int64       `json:"size"` // of the file, which must still be the same one
	Changed  int64       `json:"changed"`

	due   time.Time // by the clock that nobody can set; zero after a restart
	tried time.Time // since when it waits for the printer to be free
}

type printList struct {
	mu   sync.Mutex
	path string
	data struct {
		Last  int64         `json:"last"`
		Items []queuedPrint `json:"items"`
		Later *laterPrint   `json:"later,omitempty"`
	}
	starting int64 // the item that is being prepared now
	since    time.Time
}

func newPrintList(dir string) *printList {
	l := &printList{path: filepath.Join(dir, "queue.json")}
	loadSaved(l.path, &l.data)
	return l
}

func (l *printList) saveLocked() {
	b, err := json.MarshalIndent(l.data, "", " ")
	if err == nil {
		err = writeFileAtomic(l.path, b)
	}
	if err != nil {
		log.Printf("[queue] not saved: %v", err)
	}
}

func (l *printList) items() []queuedPrint {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.data.Items)
}

// next is the first one of the list whose file is still there.
func (s *OpenS1Server) nextInList() *queuedPrint {
	for _, q := range s.queue.items() {
		if full, _, err := s.safeGcodePath(q.File); err == nil && fileExists(full) {
			return &q
		}
	}
	return nil
}

func (l *printList) later() *laterPrint {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.data.Later == nil {
		return nil
	}
	c := *l.data.Later
	return &c
}

// checkQueued says whether a file can be printed at all, as far as that can be known now.
func (s *OpenS1Server) checkQueued(file string) (full, clean string, err error) {
	full, clean, err = s.safeGcodePath(file)
	if err != nil {
		return "", "", err
	}
	if !fileExists(full) {
		return "", "", fmt.Errorf("this file is not on the printer: %s", clean)
	}
	return full, clean, nil
}

func (s *OpenS1Server) queueAdd(q queuedPrint) error {
	_, clean, err := s.checkQueued(q.File)
	if err != nil {
		return err
	}
	l := s.queue
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.data.Items) >= queueLongest {
		return fmt.Errorf("the list is full: %d prints", queueLongest)
	}
	l.data.Last++
	q.ID, q.File, q.Added = l.data.Last, clean, time.Now().Unix()
	l.data.Items = append(l.data.Items, q)
	l.saveLocked()
	return nil
}

func (l *printList) remove(id int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.data.Items = slices.DeleteFunc(l.data.Items, func(q queuedPrint) bool { return q.ID == id })
	l.saveLocked()
}

// move puts an item at another place, 0 being the front.
func (l *printList) move(id int64, to int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	i := slices.IndexFunc(l.data.Items, func(q queuedPrint) bool { return q.ID == id })
	if i < 0 {
		return
	}
	q := l.data.Items[i]
	l.data.Items = slices.Delete(l.data.Items, i, i+1)
	l.data.Items = slices.Insert(l.data.Items, min(max(to, 0), len(l.data.Items)), q)
	l.saveLocked()
}

// startQueued begins one of the list, 0 for the next one. It leaves the list once it really prints.
func (s *OpenS1Server) startQueued(id int64) error {
	var q *queuedPrint
	if id == 0 {
		q = s.nextInList()
	} else {
		for _, one := range s.queue.items() {
			if one.ID == id {
				q = &one
			}
		}
	}
	if q == nil {
		return errors.New("there is nothing to print in the list")
	}
	if _, _, err := s.checkQueued(q.File); err != nil {
		return err
	}
	l := s.queue
	l.mu.Lock()
	l.starting, l.since = q.ID, time.Now()
	l.mu.Unlock()
	err := s.startPrintFile(q.File, q.options())
	if err != nil {
		l.mu.Lock()
		l.starting = 0
		l.mu.Unlock()
	}
	return err
}

// planLater keeps a print for later. The plate has to be empty now, and nothing may be printed on it
// until then.
func (s *OpenS1Server) planLater(q queuedPrint, in time.Duration, dryHours int) error {
	full, clean, err := s.checkQueued(q.File)
	if err != nil {
		return err
	}
	if s.activePrintState() != "" || s.prep.snapshot()["active"] == true && s.prep.snapshot()["task"] != true {
		return errors.New("a print is running. Plan the next one when the plate is empty")
	}
	dryHours = min(max(dryHours, 0), dryLongest)
	in = max(in, time.Duration(dryHours)*time.Hour)
	if in < time.Minute {
		return errors.New("that time is over already")
	}
	if in > laterLongest {
		return errors.New("a print can be planned up to a week ahead")
	}
	st, err := os.Stat(full)
	if err != nil {
		return err
	}
	// What would keep it from starting is better said now than in the middle of the night.
	a, err := AnalyzeGcode(full, loadSDWhitelist(s.printerCfg))
	if err != nil {
		return err
	}
	if err := a.unloadProblem(); err != nil {
		return err
	}
	slots, ace := aceSlots(s.klipper.GetStatusSnapshot())
	p := &laterPrint{DryHours: dryHours, Size: st.Size(), Changed: st.ModTime().Unix()}
	if ace {
		mapping, err := MapToolsToSlots(a, slots, q.Slots)
		if err != nil {
			return err
		}
		if dryHours > 0 {
			var used []int
			for _, slot := range mapping {
				used = append(used, slot)
			}
			p.Dry = dryPlan(slots, used)
		}
	} else if dryHours > 0 {
		return errors.New("drying needs the ACE Pro, and none answers")
	}
	now := time.Now()
	q.File, q.Added = clean, now.Unix()
	p.queuedPrint, p.due, p.At = q, now.Add(in), now.Add(in).Unix()
	l := s.queue
	l.mu.Lock()
	old := l.data.Later
	l.data.Last++
	p.ID = l.data.Last
	l.data.Later = p
	l.saveLocked()
	l.mu.Unlock()
	if old != nil && old.Drying {
		s.stopDryers(old.Dry)
	}
	log.Printf("[queue] %s is to start in %s, dried for %d h before", clean, in.Round(time.Minute), dryHours)
	return nil
}

// dropLater forgets the print for later. why is empty when the user wanted it.
func (s *OpenS1Server) dropLater(id int64, why string) {
	l := s.queue
	if l == nil {
		return
	}
	l.mu.Lock()
	p := l.data.Later
	if p == nil || id != 0 && p.ID != id {
		l.mu.Unlock()
		return
	}
	l.data.Later = nil
	l.saveLocked()
	l.mu.Unlock()
	if p.Drying {
		s.stopDryers(p.Dry)
	}
	if why != "" {
		s.notices.add(Notice{Title: "The planned print will not start", Text: plainName(p.File) + ": " + why})
	}
}

// otherPrint is called when a print begins: the plate is not empty any more.
func (s *OpenS1Server) otherPrint() {
	if p := s.queue.later(); p != nil {
		s.dropLater(p.ID, "another print was started in the meantime, so the plate may not be empty.")
	}
}

// left says how long it is until the planned print; ok is false while the printer's clock is not
// set after a restart.
func (l *printList) left(p *laterPrint, now time.Time) (d time.Duration, ok bool) {
	if !p.due.IsZero() {
		return p.due.Sub(now), true
	}
	if now.Before(clockIsSet) && p.At > now.Add(laterLongest).Unix() {
		return 0, false
	}
	return time.Unix(p.At, 0).Sub(now), true
}

// tickQueue runs once a second.
func (s *OpenS1Server) tickQueue(now time.Time) {
	l := s.queue
	if l == nil {
		return
	}
	st := s.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	active, file := s.activePrintState() != "", toString(ps["filename"])
	preparing := s.prep.snapshot()["active"] == true

	l.mu.Lock()
	if l.starting != 0 {
		i := slices.IndexFunc(l.data.Items, func(q queuedPrint) bool { return q.ID == l.starting })
		switch {
		case i < 0:
			l.starting = 0
		case active && !preparing && samePrintFile(l.data.Items[i].File, file):
			l.data.Items = slices.Delete(l.data.Items, i, i+1)
			l.starting = 0
			l.saveLocked()
		case !preparing && !active && now.Sub(l.since) > 20*time.Second:
			l.starting = 0 // it did not start and stays in the list
		}
	}
	l.mu.Unlock()

	p := l.later()
	if p == nil {
		return
	}
	if active && !ownJob(file) {
		s.otherPrint()
		return
	}
	left, ok := l.left(p, now)
	if !ok {
		return
	}
	if p.due.IsZero() && left < -laterTooLate {
		s.dropLater(p.ID, "the printer was switched off at that time.")
		return
	}
	if p.DryHours > 0 && !p.Drying && left > time.Minute && left <= time.Duration(p.DryHours)*time.Hour+time.Second && !active && len(aceBoxes(st)) > 0 {
		l.mu.Lock()
		first := l.data.Later != nil && l.data.Later.ID == p.ID && !l.data.Later.Drying
		if first {
			l.data.Later.Drying = true
			l.saveLocked()
		}
		l.mu.Unlock()
		if first {
			inBackground(func() {
				if err := s.startDryers(p.Dry, left); err != nil {
					s.notices.add(Notice{Title: "The filament is not dried", Text: fmt.Sprintf("The dryer did not start before %s (%s). The print starts at its time all the same.", plainName(p.File), ExplainEngineError(err))})
				}
			})
		}
		return
	}
	if left > 0 {
		return
	}
	why := s.busyReason()
	if why == "" && toString(s.klipper.GetInfo()["state"]) == "shutdown" {
		why = "the motion system has stopped"
	}
	if why != "" {
		l.mu.Lock()
		if l.data.Later != nil && l.data.Later.ID == p.ID && l.data.Later.tried.IsZero() {
			l.data.Later.tried = now
		}
		l.mu.Unlock()
		if !p.tried.IsZero() && now.Sub(p.tried) > laterPatience {
			s.dropLater(p.ID, why+".")
		}
		return
	}
	full, _, err := s.checkQueued(p.File)
	if err == nil {
		if info, serr := os.Stat(full); serr != nil || info.Size() != p.Size || info.ModTime().Unix() != p.Changed {
			err = errors.New("the file was replaced since it was planned")
		}
	}
	l.mu.Lock()
	mine := l.data.Later != nil && l.data.Later.ID == p.ID
	if mine {
		l.data.Later = nil
		l.saveLocked()
	}
	l.mu.Unlock()
	if !mine {
		return
	}
	inBackground(func() {
		if p.Drying {
			s.stopDryers(p.Dry)
		}
		if err == nil {
			log.Printf("[queue] the time for %s has come", p.File)
			err = s.startPrintFile(p.File, p.options())
		}
		if err != nil {
			s.notices.add(Notice{Title: "The planned print did not start", Text: plainName(p.File) + ": " + sentence(err.Error())})
		}
	})
}

// soon says that a planned print starts shortly, so that nothing big should be begun now.
func (l *printList) soon() bool {
	p := l.later()
	if p == nil {
		return false
	}
	left, ok := l.left(p, time.Now())
	return !ok || left < 30*time.Minute
}

// untilClock is how long it is until the user's clock shows this many minutes after midnight.
func (s *OpenS1Server) untilClock(minutes int) (time.Duration, bool) {
	now, ok := s.localNow()
	if !ok {
		return 0, false
	}
	at := time.Date(now.Year(), now.Month(), now.Day(), minutes/60, minutes%60, 0, 0, time.UTC)
	for !at.After(now.Add(time.Minute)) {
		at = at.Add(24 * time.Hour)
	}
	return at.Sub(now), true
}

type queueEntry struct {
	queuedPrint
	Name    string  `json:"name"`
	Preview string  `json:"preview,omitempty"`
	Time    float64 `json:"time,omitempty"` // seconds, by the slicer
	Missing bool    `json:"missing,omitempty"`
}

// queueBrief is what the pages show beside the running print.
func (s *OpenS1Server) queueBrief() map[string]any {
	out := map[string]any{"count": len(s.queue.items())}
	if q := s.nextInList(); q != nil {
		out["next"] = map[string]any{"id": q.ID, "name": plainName(q.File)}
	}
	if m := s.laterState(time.Now()); m != nil {
		out["later"] = m
	}
	return out
}

func (s *OpenS1Server) laterState(now time.Time) map[string]any {
	p := s.queue.later()
	if p == nil {
		return nil
	}
	m := map[string]any{"id": p.ID, "file": p.File, "name": plainName(p.File), "dry_hours": p.DryHours, "drying": p.Drying, "waits": !p.tried.IsZero()}
	if left, ok := s.queue.left(p, now); ok {
		m["left"] = int(left.Seconds())
	}
	if p.DryHours > 0 {
		m["dry"] = dryPlanText(p.Dry, len(aceBoxes(s.klipper.GetStatusSnapshot())))
	}
	return m
}

func (s *OpenS1Server) queueState() map[string]any {
	list := []queueEntry{}
	for _, q := range s.queue.items() {
		e := queueEntry{queuedPrint: q, Name: plainName(q.File)}
		full, clean, err := s.safeGcodePath(q.File)
		if err != nil || !fileExists(full) {
			e.Missing = true
		} else {
			if key := s.preview.KeyFor(clean); s.preview.Ready(key) {
				e.Preview = key
			}
			e.Time = s.printSeconds(full)
		}
		list = append(list, e)
	}
	s.queue.mu.Lock()
	starting := s.queue.starting
	s.queue.mu.Unlock()
	out := map[string]any{"items": list, "starting": starting, "busy": s.busyReason()}
	if m := s.laterState(time.Now()); m != nil {
		out["later"] = m
	}
	return out
}

func (s *OpenS1Server) printSeconds(full string) float64 {
	st, err := os.Stat(full)
	if err != nil {
		return 0
	}
	info, _ := s.metaCache.LookupOrQueue(full, st.Size(), float64(st.ModTime().Unix()))
	return info.EstimatedTime
}

func (s *OpenS1Server) registerQueueRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/queue", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.writeJSON(w, http.StatusOK, s.queueState())
			return
		}
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "GET or POST required")
			return
		}
		var body struct {
			Action      string      `json:"action"` // add, remove, move, clear, start, later, cancel
			ID          int64       `json:"id"`
			File        string      `json:"file"`
			To          int         `json:"to"`
			Slots       map[int]int `json:"slots"`
			Calibration string      `json:"calibration"`
			PauseAt     []int       `json:"pause_at"`
			In          float64     `json:"in"` // seconds from now, for "later"
			DryHours    int         `json:"dry_hours"`
			PlateEmpty  bool        `json:"plate_empty"` // somebody has looked
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		q := queuedPrint{File: body.File, Slots: body.Slots, Calibration: body.Calibration, PauseAt: body.PauseAt}
		var err error
		switch body.Action {
		case "add":
			err = s.queueAdd(q)
		case "remove":
			s.queue.remove(body.ID)
		case "move":
			s.queue.move(body.ID, body.To)
		case "clear":
			s.queue.mu.Lock()
			s.queue.data.Items = nil
			s.queue.saveLocked()
			s.queue.mu.Unlock()
		case "cancel":
			s.dropLater(body.ID, "")
		case "start", "later":
			if !body.PlateEmpty {
				err = errors.New("look at the plate first: it has to be empty")
			} else if body.Action == "start" {
				err = s.startQueued(body.ID)
			} else {
				err = s.planLater(q, time.Duration(clampF(body.In, 0, 1e9)*float64(time.Second)), body.DryHours)
			}
		default:
			err = errors.New("unknown action")
		}
		if err != nil {
			s.writeError(w, http.StatusConflict, sentence(err.Error()))
			return
		}
		s.writeJSON(w, http.StatusOK, s.queueState())
	})
}
