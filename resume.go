package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Resume after a power cut. The engine saves its position while it prints and can carry on from
// there: it heats up, homes X and Y only, reloads the filament and continues at the saved height.
// The stock interface asks about it after a restart; this does the same.
//
//	print/query_resume_print            the saved record, or an error when there is none
//	SDCARD_RESUME_PRINT enable=1 / 0    continue, or throw the record away

type ResumeInfo struct {
	File     string  `json:"file"`
	Preview  string  `json:"preview,omitempty"`
	Progress float64 `json:"progress"` // 0..1
	Layer    int     `json:"layer"`
	Layers   int     `json:"layers"`
	Elapsed  int     `json:"elapsed"` // seconds
}

type resumeOffer struct {
	mu      sync.Mutex
	asked   time.Time
	settled bool // answered, or a print has run since the start: whatever is saved is not a power cut
	running bool // the engine is working through the resume
	info    *ResumeInfo
}

// tickResume runs once a second. The daemon always restarts together with the printer, so the
// question only comes up before the first print after a start.
func (s *OpenS1Server) tickResume() {
	st := s.klipper.GetStatusSnapshot()
	if ps, _ := st["print_stats"].(map[string]any); len(ps) == 0 {
		return
	}
	// Only a print settles the question. Loading a spool or leveling the bed before answering
	// took the offer away until the printer was switched off and on again.
	ps, _ := st["print_stats"].(map[string]any)
	prep := s.prep.snapshot()
	active := s.activePrintState() != "" && !ownJob(toString(ps["filename"])) || prep["active"] == true && prep["task"] != true
	r := &s.resume
	r.mu.Lock()
	if active {
		r.settled, r.info = true, nil
	}
	due := !r.settled && !r.running && time.Since(r.asked) > 20*time.Second
	if due {
		r.asked = time.Now()
	}
	r.mu.Unlock()
	if !due {
		return
	}
	inBackground(func() { // not in the loop that runs once a second, see tickZTrim
		info, err := s.queryResume()
		r.mu.Lock()
		defer r.mu.Unlock()
		if !r.settled && err == nil {
			r.info = info
		}
	})
}

// queryResume returns nil without an error when there is nothing to continue.
func (s *OpenS1Server) queryResume() (*ResumeInfo, error) {
	raw, err := s.klipper.Call("print/query_resume_print", nil, 5*time.Second)
	if err != nil {
		if strings.Contains(err.Error(), "does not exist") {
			return nil, nil
		}
		return nil, err
	}
	var rec struct {
		HasResume int     `json:"hasResume"`
		GcodePath string  `json:"gcodePath"`
		Progress  float64 `json:"progress"`
		PrintTime float64 `json:"printTime"`
		Layers    int     `json:"total_layer"`
		Layer     int     `json:"current_layer"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	if rec.HasResume == 0 {
		return nil, nil
	}
	path := filepath.ToSlash(rec.GcodePath)
	if ownJob(path) { // a calibration is simply started again
		return nil, s.klipper.RunGcode("SDCARD_RESUME_PRINT enable=0")
	}
	clean := ""
	for _, rel := range []string{strings.TrimPrefix(path, strings.TrimSuffix(filepath.ToSlash(s.gcodeDir), "/")+"/"), filepath.Base(path)} {
		if full, c, err := s.safeGcodePath(rel); err == nil && fileExists(full) {
			clean = c
			break
		}
	}
	if clean == "" {
		return nil, nil // the file is gone, so there is nothing to continue
	}
	key := s.preview.KeyFor(clean)
	if rec.Progress > 1 {
		rec.Progress /= 100
	}
	info := &ResumeInfo{File: clean, Progress: clampF(rec.Progress, 0, 1), Layer: rec.Layer, Layers: rec.Layers, Elapsed: int(rec.PrintTime)}
	if s.preview.Ready(key) {
		info.Preview = key
	}
	return info, nil
}

func (s *OpenS1Server) resumeInfo() *ResumeInfo {
	s.resume.mu.Lock()
	defer s.resume.mu.Unlock()
	if s.resume.info == nil || s.resume.running {
		return nil
	}
	c := *s.resume.info
	return &c
}

// answerResume continues the interrupted print or forgets it.
func (s *OpenS1Server) answerResume(goOn bool) error {
	if s.resumeInfo() == nil {
		return errors.New("there is no interrupted print")
	}
	if why := s.busyReason(); why != "" {
		return errors.New(why)
	}
	r := &s.resume
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return errors.New("the print is already being continued")
	}
	r.running = true
	r.mu.Unlock()

	cmd := "SDCARD_RESUME_PRINT enable=0"
	if goOn {
		cmd = "SDCARD_RESUME_PRINT enable=1"
	}
	log.Printf("[resume] %s", cmd)
	done := make(chan error, 1)
	var told sync.Mutex // guards late, and the handing over of the result
	late := false       // the user was told "it goes on" already
	go func() {
		err := s.klipper.RunGcode(cmd) // heating is part of it, so this can take minutes
		r.mu.Lock()
		r.running = false
		if err == nil {
			r.settled, r.info = true, nil
		}
		r.mu.Unlock()
		if err != nil {
			log.Printf("[resume] %v", err)
		}
		told.Lock()
		if err != nil && late && goOn {
			// A refusal after minutes of heating: before 1.1.13 the printer went idle and
			// nothing said why.
			s.notices.add(Notice{Title: "The print was not continued", Text: sentence(ExplainEngineError(err))})
			TriggerBuzzer(400)
		}
		done <- err
		told.Unlock()
	}()
	wait := time.NewTimer(resumeAnswerWait)
	defer wait.Stop()
	select {
	case err := <-done:
		if err != nil {
			return errors.New(ExplainEngineError(err))
		}
	case <-wait.C: // no refusal so far: it is heating
		told.Lock()
		late = true
		told.Unlock()
		select {
		case err := <-done: // it came in this very moment
			if err != nil {
				return errors.New(ExplainEngineError(err))
			}
		default:
		}
	}
	return nil
}

var resumeAnswerWait = 5 * time.Second // shortened by tests

func (s *OpenS1Server) resuming() bool {
	s.resume.mu.Lock()
	defer s.resume.mu.Unlock()
	return s.resume.running
}

func (s *OpenS1Server) registerResumeRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/resume", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Resume *bool `json:"resume"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.Resume == nil {
				s.writeError(w, http.StatusBadRequest, "say resume true or false")
				return
			}
			if err := s.answerResume(*body.Resume); err != nil {
				s.writeError(w, http.StatusConflict, err.Error())
				return
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"offer": s.resumeInfo(), "resuming": s.resuming()})
	})
}
