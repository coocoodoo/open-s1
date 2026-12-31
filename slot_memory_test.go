package main

import (
	"path/filepath"
	"testing"
)

func TestTheOtherEngineIsToldWhatIsInTheSlots(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"}, [2]string{"ready", "PETG"}))
	stock := filepath.Dir(srv.printerCfg)
	sys := &fakeSystem{stock: stock}
	sys.install(t, srv)
	runs := func(dir string) {
		sys.mu.Lock()
		sys.procs = []engineProc{{PID: 7, Dir: dir}}
		sys.mu.Unlock()
	}
	slot := func(i int) AceSlot {
		srv.klipper.pollOnce()
		sl, _ := findSlot(srv.klipper.GetStatusSnapshot(), i)
		return sl
	}
	// told counts what the engine is told in one look.
	told := func() (n int) {
		eng.mu.Lock()
		eng.calls = nil
		eng.mu.Unlock()
		srv.tellSlots()
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, c := range eng.calls {
			if c.Method == "filament_hub/set_filament_info" || c.Method == "filament_hub/filament_recognition" {
				n++
			}
		}
		return n
	}
	// forget is the other engine, with the list it always had.
	forget := func() {
		eng.mu.Lock()
		eng.changeSlotLocked(1, map[string]any{"type": "ABS", "color": []any{244, 0, 49}})
		eng.mu.Unlock()
	}

	runs(srv.openEngineDir())
	if n := told(); n != 0 {
		t.Errorf("nothing was entered, and the engine was told %d things", n)
	}
	if code, m := post(t, ts.URL+"/opens1/ace/slot/info", `{"index":1,"type":"PLA Silk","color":[255,127,181]}`); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	if n := told(); n != 0 {
		t.Errorf("the engine that was told already was told %d things again", n)
	}

	// The printer was switched off and on: Open S1 starts anew, and the other engine runs.
	srv.slots = newSlotMemory(filepath.Dir(srv.slots.path))
	runs(stock)
	forget()
	eng.mu.Lock()
	eng.setLocked("print_stats", "state", "printing")
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	if n := told(); n != 0 {
		t.Error("the slots were changed during a print")
	}
	eng.mu.Lock()
	eng.setLocked("print_stats", "state", "standby")
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	if n := told(); n != 1 || slot(1).Type != "PLA Silk" || slot(1).Color != [3]int{255, 127, 181} || slot(0).Type != "PLA" {
		t.Errorf("told %d things: %+v %+v", n, slot(0), slot(1))
	}
	// From then on the engine's own list counts, whoever changes it.
	forget()
	if n := told(); n != 0 || slot(1).Type != "ABS" {
		t.Errorf("a later change was taken back: %d %+v", n, slot(1))
	}
	// Back to the open one, which still knows it: nothing to say.
	eng.mu.Lock()
	eng.changeSlotLocked(1, map[string]any{"type": "PLA SILK", "color": []any{255, 127, 181}})
	eng.mu.Unlock()
	runs(srv.openEngineDir())
	if n := told(); n != 0 || srv.slots.data.Engine != "open" {
		t.Errorf("told %d things, %s", n, srv.slots.data.Engine)
	}

	// While no engine runs, or an ACE has not answered yet, it waits.
	sys.mu.Lock()
	sys.procs = nil
	sys.stock = ""
	sys.mu.Unlock()
	if n := told(); n != 0 || srv.slots.data.Engine != "open" {
		t.Error("no engine runs, and one was told")
	}
	runs(stock)
	eng.mu.Lock()
	hubs := eng.status["filament_hub"].(map[string]any)["filament_hubs"]
	eng.setLocked("filament_hub", "filament_hubs", []any{})
	eng.mu.Unlock()
	if n := told(); n != 0 || srv.slots.data.Engine != "open" {
		t.Error("the ACE has not answered, and it counts as told")
	}
	eng.mu.Lock()
	eng.setLocked("filament_hub", "filament_hubs", hubs)
	eng.mu.Unlock()
	forget()
	if n := told(); n != 1 || srv.slots.data.Engine != "stock" {
		t.Errorf("told %d things, %s", n, srv.slots.data.Engine)
	}
}
