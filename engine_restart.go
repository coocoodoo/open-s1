package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"runtime"
	"time"
)

// The motion engine sometimes hangs when it restarts (2 of 3 times on 2026-12-27). It then still
// answers every question from memory, "ready" as well, or nothing at all, but carries out no command, and
// whoever sent one waits for ever. So after each restart it gets something to do. If nothing comes back it is
// ended, and the watchdog starts a new one within a few seconds.
const (
	engineRestart = 90 * time.Second
	engineTries   = 2 // how often it is ended before the user has to help
)

var (
	engineAnswer  = 8 * time.Second  // the command takes a millisecond
	engineInfo    = 4 * time.Second  // two questions in a row without an answer mean that it hangs, too
	engineSilence = 40 * time.Second // for the watchdog to start it when it is gone

	// killEngine is replaced in tests.
	killEngine = func() error {
		if runtime.GOOS != "linux" {
			return errors.New("not on the printer")
		}
		return exec.Command("killall", "-9", "gklib").Run()
	}
)

// emergencyStop stops everything now. An engine that does not take the stop is ended, which is
// the strongest stop there is from here: the motor boards are built to switch heaters off when
// the engine no longer renews them, and the engine that the watchdog starts next resets them.
// Before 1.1.12 the answer was "ok" whatever happened.
func (s *OpenS1Server) emergencyStop() error {
	err := s.klipper.EmergencyStop()
	if err == nil {
		return nil
	}
	log.Printf("[engine] the emergency stop was not taken (%v), the engine is ended", err)
	if kerr := killEngine(); kerr != nil {
		return fmt.Errorf("the emergency stop did not reach the printer (%v). Switch it off at the back", err)
	}
	return nil
}

// restartEngine restarts the motion engine and waits until it is ready again.
func (s *OpenS1Server) restartEngine() error {
	_, ace := aceSlots(s.klipper.GetStatusSnapshot())
	_, _ = s.klipper.Call("gcode/firmware_restart", nil, 5*time.Second)
	return s.waitForEngine(ace)
}

// restartMotion restarts the engine for the user, also during a print when they insist.
func (s *OpenS1Server) restartMotion() {
	_, _ = s.klipper.Call("gcode/firmware_restart", nil, 5*time.Second)
	go func() {
		if err := s.waitForEngine(false); err != nil {
			s.notices.add(Notice{Title: "The motion system did not restart", Text: sentence(err.Error())})
			return
		}
		s.notices.add(Notice{Title: "Motion system restarted", Text: "The printer is ready again. It homes before the next move.", OK: true})
	}()
}

// engineHangs is only of use right after a restart: at any other time a command may have to wait for
// homing or heating.
func (s *OpenS1Server) engineHangs() bool {
	begin := time.Now()
	_, err := s.klipper.Call("gcode/script", map[string]any{"script": "G4 P1"}, engineAnswer)
	return err != nil && time.Since(begin) >= engineAnswer
}

// waitForEngine waits until a restart is over, and for the ACE if it was connected before.
func (s *OpenS1Server) waitForEngine(ace bool) error {
	asked := time.Now()
	s.engineMu.Lock() // somebody else may be waiting for the same restart
	defer s.engineMu.Unlock()
	// Whoever waited before has seen the engine come back since this one asked. Looking again
	// would put the test command behind whatever the printer does by now, homing for example,
	// get no answer in time, and end an engine that works: "Restart" tapped twice was enough.
	if s.engineReady.After(asked) {
		return nil
	}
	time.Sleep(5 * prepPollInterval)
	begin := time.Now()
	heard, ended, unanswered := begin, 0, 0
	end := func(why string) {
		ended++
		log.Printf("[engine] %s after the restart, it is started anew (%d of %d)", why, ended, engineTries)
		if err := killEngine(); err != nil {
			log.Printf("[engine] could not be ended: %v", err)
		}
		time.Sleep(5 * prepPollInterval)
		begin, heard, unanswered = time.Now(), time.Now(), 0
	}
	for ; time.Since(begin) < engineRestart; time.Sleep(prepPollInterval) {
		asked := time.Now()
		raw, err := s.klipper.Call("info", nil, engineInfo)
		var info struct {
			State string `json:"state"`
		}
		if err != nil || json.Unmarshal(raw, &info) != nil {
			if unanswered++; time.Since(asked) < engineInfo { // no connection
				unanswered = 0
			}
			if (unanswered >= 2 || time.Since(heard) > engineSilence) && ended < engineTries {
				end("no answer")
			}
			continue
		}
		unanswered = 0
		if info.State == "ready" {
			heard = time.Now()
			if s.engineHangs() {
				if ended == engineTries {
					break
				}
				end("it hangs")
				continue
			}
			s.klipper.pollInfoAndACE()
			s.klipper.pollOnce()
			if _, back := aceSlots(s.klipper.GetStatusSnapshot()); back || !ace {
				s.engineReady = time.Now()
				return nil
			}
			continue
		}
		// A new engine finds the motor boards as the old one left them, and may want them reset.
		if ended > 0 && (info.State == "error" || info.State == "shutdown") && time.Since(heard) > 10*prepPollInterval {
			log.Printf("[engine] state %s, the boards are reset", info.State)
			_, _ = s.klipper.Call("gcode/firmware_restart", nil, 5*time.Second)
			heard = time.Now()
		}
	}
	return errors.New("the printer did not get ready again after a restart of its engine. Turn it off and on, then try again")
}
