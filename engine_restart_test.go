package main

import (
	"strings"
	"testing"
	"time"
)

func hangingEngine(t *testing.T) (*OpenS1Server, *fakeEngine, string) {
	srv, eng, url := fourSlots(t)
	oldAnswer, oldKill := engineAnswer, killEngine
	engineAnswer, killEngine = 60*time.Millisecond, eng.kill
	t.Cleanup(func() { engineAnswer, killEngine = oldAnswer, oldKill })
	return srv, eng, url
}

func (e *fakeEngine) counts() (restarts, kills int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.restarts, e.kills
}

// Every way to restart gets the motion system going again, whether it hangs or not.
func TestRestartThatHangs(t *testing.T) {
	srv, eng, url := hangingEngine(t)
	for _, c := range []struct{ path, body string }{
		{"/opens1/hms/fix", `{"action":"firmware_restart"}`},
		{"/printer/firmware_restart", `{}`},
		{"/printer/restart", `{}`},
		{"/printer/gcode/script", `{"script":"FIRMWARE_RESTART"}`},
		{"/printer/gcode/script", `{"script":" restart "}`},
	} {
		for _, hangs := range []int{0, 1, engineTries} {
			if hangs != 1 && c.path != "/opens1/hms/fix" {
				continue
			}
			eng.mu.Lock()
			eng.hangs, eng.kills, eng.restarts = hangs, 0, 0
			eng.mu.Unlock()
			if code, m := post(t, url+c.path, c.body); code != 200 {
				t.Fatalf("%s: %d %v", c.path, code, m)
			}
			if n := waitTask(t, srv); !n.OK || n.Title != "Motion system restarted" {
				t.Errorf("%s %s, hangs %d times: %+v", c.path, c.body, hangs, n)
			}
			if restarts, kills := eng.counts(); restarts != 1 || kills != hangs {
				t.Errorf("%s %s: restarted %d times and ended %d times, want 1 and %d", c.path, c.body, restarts, kills, hangs)
			}
			if err := srv.klipper.RunGcode("G28"); err != nil {
				t.Errorf("%s: nothing works after it: %v", c.path, err)
			}
		}
	}
}

func TestRestartThatNeverWorks(t *testing.T) {
	srv, eng, url := hangingEngine(t)
	eng.mu.Lock()
	eng.hangs = 99
	eng.mu.Unlock()
	post(t, url+"/opens1/hms/fix", `{"action":"firmware_restart"}`)
	if n := waitTask(t, srv); n.OK || !strings.Contains(n.Text, "Turn it off and on") {
		t.Errorf("%+v", n)
	}
	if _, kills := eng.counts(); kills != engineTries {
		t.Errorf("ended %d times, want %d", kills, engineTries)
	}
}

func TestRestartWithoutAnyAnswer(t *testing.T) {
	srv, eng, _ := hangingEngine(t)
	oldSilence, oldInfo := engineSilence, engineInfo
	engineInfo = 50 * time.Millisecond
	defer func() { engineSilence, engineInfo = oldSilence, oldInfo }()
	eng.mu.Lock()
	eng.hangs, eng.silent = 1, true
	eng.mu.Unlock()
	begin := time.Now()
	if err := srv.restartEngine(); err != nil {
		t.Error(err)
	}
	if _, kills := eng.counts(); kills != 1 || time.Since(begin) > 3*time.Second {
		t.Errorf("ended %d times after %v, want once and soon", kills, time.Since(begin))
	}

	engineSilence = 200 * time.Millisecond
	eng.mu.Lock()
	eng.kills, eng.gone = 0, true
	for _, c := range eng.conns {
		c.Close()
	}
	eng.mu.Unlock()
	if err := srv.waitForEngine(true); err != nil {
		t.Error(err)
	}
	if _, kills := eng.counts(); kills != 1 {
		t.Errorf("an engine that is gone was started %d times, want once", kills)
	}
}

// A command that is waiting when the engine hangs must not wait for ever.
func TestHangingCommandComesBack(t *testing.T) {
	srv, eng, _ := hangingEngine(t)
	eng.mu.Lock()
	eng.hangs = 1
	eng.mu.Unlock()
	srv.restartMotion()
	done := make(chan error, 1)
	go func() { done <- srv.klipper.RunGcode("M104 S200") }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a command that was never carried out counts as done")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting")
	}
	waitTask(t, srv)
}

// The boards may be left in a state that needs a reset.
func TestNewEngineWantsAReset(t *testing.T) {
	srv, eng, _ := hangingEngine(t)
	eng.mu.Lock()
	eng.hangs, eng.shutdown = 1, true
	eng.mu.Unlock()
	if err := srv.restartEngine(); err != nil {
		t.Fatal(err)
	}
	if restarts, kills := eng.counts(); restarts != 2 || kills != 1 {
		t.Errorf("restarted %d times and ended %d times, want 2 and 1", restarts, kills)
	}
}

// Two who wait for the same restart must not end the engine that just came back.
func TestTwoWaitForOneRestart(t *testing.T) {
	srv, eng, _ := hangingEngine(t)
	eng.mu.Lock()
	eng.hangs = 1
	eng.mu.Unlock()
	srv.restartMotion()
	if err := srv.waitForEngine(true); err != nil {
		t.Error(err)
	}
	waitTask(t, srv)
	if _, kills := eng.counts(); kills != 1 {
		t.Errorf("ended %d times, want once", kills)
	}
}

// "Restart" asked for twice: the second wait queues behind the first. By the time it gets its
// turn the printer is at work again, and it must not test the engine once more.
func TestASecondWaitDoesNotEndABusyEngine(t *testing.T) {
	srv, eng, _ := hangingEngine(t)
	waitFor(t, "the engine", func() bool { return srv.klipper.GetInfo()["state"] == "ready" })
	srv.engineMu.Lock() // the first wait is running
	done := make(chan error, 1)
	go func() { done <- srv.waitForEngine(false) }()
	time.Sleep(50 * time.Millisecond)
	srv.engineReady = time.Now() // the first has seen the engine come back
	eng.mu.Lock()
	eng.hung = true // it is busy: a test command would get no answer in time
	eng.mu.Unlock()
	srv.engineMu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the second wait never ended")
	}
	if _, kills := eng.counts(); kills != 0 {
		t.Errorf("a busy engine was ended %d times", kills)
	}
}
