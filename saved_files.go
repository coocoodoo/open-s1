package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"os"
	"sync"
	"time"
)

// What Open S1 keeps between restarts: settings, counters, history and calibration values.

// saveLocks has one lock for each file that is saved. Two saves of one file used to write into
// the same ".new" file at the same time; when the second text was shorter, the end of the first
// stayed behind it, and the file could not be read at the next start.
var saveLocks sync.Map // real path -> *sync.Mutex

func saveLock(path string) *sync.Mutex {
	l, _ := saveLocks.LoadOrStore(path, &sync.Mutex{})
	return l.(*sync.Mutex)
}

// loadSaved reads such a file. Before 1.1.12 one that could not be read was skipped without a
// word: everything started from the defaults, and the next save wrote over the evidence.
func loadSaved(path string, into any) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	err = json.Unmarshal(b, into)
	var wrongType *json.UnmarshalTypeError
	switch {
	case err == nil:
		return true
	case errors.As(err, &wrongType): // one value of another kind, from another version; the rest is read
		log.Printf("[files] %s: %v", path, err)
		return true
	}
	// Whole at the front and rubbish behind it is what two saves at once left behind.
	if json.NewDecoder(bytes.NewReader(b)).Decode(into) == nil {
		log.Printf("[files] %s had rubbish at its end (%v); the part before it is used", path, err)
		return true
	}
	log.Printf("[files] %s cannot be read (%v); it is kept as %s.bad and the defaults are used", path, err, path)
	_ = os.Rename(path, path+".bad")
	return false
}

// saveInBackground is on when Open S1 runs as the printer's program. A save waits for the flash:
// some hundredths of a second when it is idle, seconds while a big file is being stored. Most
// saves come from a tap on the touchscreen, and the screen stood still for that long. Tests save
// at once, so that they can look at the file.
var saveInBackground = false

var savesRunning sync.WaitGroup

// saver writes one file in the background: at most one write at a time, always the newest data,
// and never a queue. write has to take the data as it is when it runs.
type saver struct {
	mu          sync.Mutex
	dirty, busy bool
}

func (s *saver) save(write func()) {
	if !saveInBackground {
		write()
		return
	}
	s.mu.Lock()
	s.dirty = true
	if s.busy {
		s.mu.Unlock()
		return
	}
	s.busy = true
	savesRunning.Add(1)
	s.mu.Unlock()
	go func() {
		defer savesRunning.Done()
		for {
			s.mu.Lock()
			if !s.dirty {
				s.busy = false
				s.mu.Unlock()
				return
			}
			s.dirty = false
			s.mu.Unlock()
			write()
		}
	}()
}

// flushSaves waits for the saves that are on their way, before the program ends on purpose.
func flushSaves(limit time.Duration) {
	done := make(chan struct{})
	go func() { savesRunning.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
	}
}
