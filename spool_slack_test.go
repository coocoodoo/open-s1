package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	rolledUpSlot1          = strokeGcode(0, longStrokes, slackSpeed)
	usualPieces, usualPark = windBack(windUnknown)
	inPieces               = strokeGcode(0, usualPieces, windSpeed) + "\nUNWIND_FILAMENT ID=0 INDEX=0 CUT=0"
	parkedSlot1            = strokeGcode(0, usualPark, windSpeed)
)

func setSlot(srv *OpenS1Server, eng *fakeEngine, slot int, status string) {
	eng.mu.Lock()
	eng.setSlotLocked(slot, status)
	eng.mu.Unlock()
	srv.klipper.pollOnce()
}

func sentInOrder(t *testing.T, sent string, parts ...string) {
	t.Helper()
	at := 0
	for _, p := range parts {
		i := strings.Index(sent[at:], p)
		if i < 0 {
			t.Fatalf("%q is missing or in the wrong place:\n%s", p, sent)
		}
		at += i + len(p)
	}
}

func TestUnloadingInPieces(t *testing.T) {
	srv, eng, url := fourSlots(t)
	setHub(srv, eng, "0-0", 1)
	if code, m := post(t, url+"/opens1/ace/action", `{"action":"unwind","slot":0}`); code != 200 {
		t.Fatal(code, m)
	}
	if n := waitTask(t, srv); !n.OK || n.Text != "PLA is back in slot 1." {
		t.Errorf("%+v", n)
	}
	sentInOrder(t, eng.sent(), "M104 S220", "CUT_FILAMENT", "G1 E-25 F300\nTEST_HUB ACTION=15 COUNT=1 ID=0 INDEX=0 LENGTH=150 SPEED=20", inPieces, parkedSlot1, "M104 S0")

	// Loading another slot first takes out the old one, whose spool then stands there for the whole print.
	setHub(srv, eng, "0-0", 1)
	post(t, url+"/opens1/ace/action", `{"action":"feed","slot":1}`)
	if n := waitTask(t, srv); !n.OK {
		t.Errorf("%+v", n)
	}
	sentInOrder(t, eng.sent(), inPieces, parkedSlot1, "FEED_FILAMENT ID=0 INDEX=1")
}

// Whatever goes wrong with the pieces, the engine still gets the filament out.
func TestUnloadingTheOldWay(t *testing.T) {
	srv, eng, url := fourSlots(t)
	for _, c := range []struct {
		what         string
		setup        func()
		want, forbid string
	}{
		{"the ACE refuses", func() { eng.hubError = "FORBIDDEN" }, "UNWIND_FILAMENT ID=0 INDEX=0\n---", "LENGTH=80"},
		{"the cutter fails", func() { eng.refuse = "CUT_FILAMENT" }, "UNWIND_FILAMENT ID=0 INDEX=0\n---", "TEST_HUB"},
		{"turned off", func() { srv.settings.Update(func(c *OpenS1Settings) { c.TightenSpool = false }) }, "UNWIND_FILAMENT ID=0 INDEX=0\n---", "CUT_FILAMENT"},
	} {
		setHub(srv, eng, "0-0", 1)
		eng.mu.Lock()
		eng.hubError, eng.refuse = "", ""
		eng.mu.Unlock()
		c.setup()
		post(t, url+"/opens1/ace/action", `{"action":"unwind","slot":0}`)
		if n := waitTask(t, srv); !n.OK {
			t.Errorf("%s: %+v", c.what, n)
		}
		if s := eng.sent(); !strings.Contains(s, c.want) || strings.Contains(s, c.forbid) {
			t.Errorf("%s:\n%s", c.what, s)
		}
	}
}

func TestFilamentThatStaysInTheToolhead(t *testing.T) {
	srv, eng, url := fourSlots(t)
	setHub(srv, eng, "0-0", 1)
	eng.mu.Lock()
	eng.stuck = true
	eng.mu.Unlock()
	post(t, url+"/opens1/ace/action", `{"action":"unwind","slot":0}`)
	if n := waitTask(t, srv); n.OK || !strings.Contains(n.Text, "still has this filament") {
		t.Errorf("%+v", n)
	}
	if s := eng.sent(); strings.Contains(s, "LENGTH=80") || strings.Contains(s, "CUT=0") || !strings.Contains(s, "UNWIND_FILAMENT ID=0 INDEX=0\n---") {
		t.Errorf("pushed and pulled at filament that is held:\n%s", s)
	}
}

// A print waits at its end, and the filament is gone before the engine looks for it.
func TestUnloadingAfterAPrint(t *testing.T) {
	srv, eng, _ := fourSlots(t)
	for name, tail := range map[string]string{"orca.gcode": "; EXECUTABLE_BLOCK_END\n\n; CONFIG_BLOCK_START\n; layer_height = 0.2\n", "old.gcode": "; CONFIG_BLOCK_START\n; x = 1\n", "bare.gcode": ""} {
		full := filepath.Join(srv.gcodeDir, name)
		_ = os.WriteFile(full, []byte("G1 X1 Y1\nM104 S0\nM84\n"+tail), 0644)
		srv.waitAtEnd(name)
		srv.waitAtEnd(name) // printed again
		b, _ := os.ReadFile(full)
		if s := string(b); strings.Count(s, endWaitMark) != 1 || !strings.HasSuffix(s, "\nM221 S100\nM104 S0\n"+tail) || !strings.HasPrefix(s, "G1 X1 Y1\nM104 S0\n;84\n") || strings.Contains(s, "M84") {
			t.Errorf("%s:\n%s", name, s)
		}
		// Prepared by an older version: the motors went off before the wait, or behind it.
		first := string(b)
		for _, before := range []string{strings.Replace(first, "\n;84\n", "\nM84; disable motors\n", 1), strings.Replace(first, "M221 S100\nM104 S0\n", "M221 S100\nM104 S0\nM84\n", 1)} {
			_ = os.WriteFile(full, []byte(before), 0644)
			srv.waitAtEnd(name)
			b, _ = os.ReadFile(full)
			if want := strings.ReplaceAll(before, "\nM84", "\n;84"); string(b) != want || want == before {
				t.Errorf("%s from an older version:\n%s", name, b)
			}
		}
		_ = os.WriteFile(full, []byte(first), 0644)
	}
	setHub(srv, eng, "0-0", 1)
	b, _ := os.ReadFile(filepath.Join(srv.gcodeDir, "orca.gcode"))
	at := strings.Index(string(b), endWaitMark)
	if warm, wait := strings.Index(string(b), "\nM104 S200\n"), strings.Index(string(b), "\nG4 P1000\n"); warm < at || wait < warm {
		t.Error("the nozzle gets cold while the print waits, and then the filament stays in")
	}
	eng.mu.Lock()
	eng.setLocked("extruder", "temperature", 200.0) // that line of the file
	eng.mu.Unlock()
	state := "printing"
	tick := func(flow float64, pos int) {
		eng.mu.Lock()
		eng.setLocked("print_stats", "state", state)
		eng.setLocked("print_stats", "filename", "orca.gcode")
		eng.setLocked("gcode_move", "extrude_factor", flow)
		eng.setLocked("virtual_sdcard", "file_position", pos)
		eng.mu.Unlock()
		srv.klipper.pollOnce()
		srv.tickSlack()
		time.Sleep(20 * time.Millisecond)
	}
	tick(0.98, 5) // the user prints with 98 %
	tick(1, at+60)
	state = "paused"
	tick(0.98, at+60)
	if strings.Contains(eng.sent(), "CUT_FILAMENT") {
		t.Fatalf("cut the filament during a print:\n%s", eng.sent())
	}
	const partDone = "Print is done, rolling up the spool"
	if j := srv.jobStatus(); j.Stage == partDone {
		t.Errorf("a paused print is called done: %+v", j)
	}
	state = "heating" // seen on the printer on 2026-12-27
	tick(0.98, at+60)
	// The part is finished now. Seen on 2026-12-27: the screens said "Printing" for three more minutes.
	if j := srv.jobStatus(); j.Stage != partDone || j.Progress != 1 || j.Remaining != 0 || !j.Active {
		t.Errorf("while the spool is rolled up: %+v", j)
	}
	tick(0.98, at+70)
	waitFor(t, "the filament", func() bool { return strings.HasSuffix(eng.sent(), "M104 S0") })
	sentInOrder(t, eng.sent(), "CUT_FILAMENT", inPieces, parkedSlot1, "M104 S0")
	tick(0.98, at+80)
	if n := strings.Count(eng.sent(), "CUT_FILAMENT"); n != 1 {
		t.Errorf("cut %d times", n)
	}
	if j := srv.jobStatus(); j.Stage != partDone { // the file still waits for a few seconds
		t.Errorf("after the spool is rolled up: %+v", j)
	}
	state = "complete"
	tick(1, at+90)
	if j := srv.jobStatus(); j.Stage != "Finished" || j.Active {
		t.Errorf("when the print has ended: %+v", j)
	}
	state = "printing" // the same file once more
	tick(1, 5)
	if j := srv.jobStatus(); j.Stage != "Printing" || j.Progress == 1 {
		t.Errorf("printing the same file again: %+v", j)
	}
	// A file of that name that was sliced again and is longer: where the older one ended says
	// nothing about this one.
	tick(1, at+60)
	if j := srv.jobStatus(); j.Stage != "Printing" || j.Progress == 1 {
		t.Errorf("a longer file of the same name, past the end of the older one: %+v", j)
	}
}

// At the end of a print the engine pulls the filament back by itself.
func TestLoopAfterAPrint(t *testing.T) {
	old := slackUnwind
	slackUnwind = 20 * time.Millisecond
	defer func() { slackUnwind = old }()
	srv, eng, _ := fourSlots(t)
	setHub(srv, eng, "0-0", 1)
	state := func(v string) {
		eng.mu.Lock()
		eng.setLocked("print_stats", "state", v)
		eng.mu.Unlock()
	}
	look := func(n int) {
		for i := 0; i < n; i++ {
			srv.klipper.pollOnce()
			srv.tickSlack()
		}
		waitFor(t, "the spool", func() bool { return srv.prep.snapshot()["active"] != true })
	}
	pullBack := func(slot int) {
		setSlot(srv, eng, slot, "unwinding")
		look(1)
		time.Sleep(25 * time.Millisecond)
		setSlot(srv, eng, slot, "ready")
	}

	state("printing")
	pullBack(0)
	look(10)
	if strings.Contains(eng.sent(), "TEST_HUB") {
		t.Fatal("touched a spool during a print")
	}
	state("complete")
	look(10)
	if strings.Contains(eng.sent(), "TEST_HUB") {
		t.Fatal("moved filament that is in the nozzle")
	}
	setHub(srv, eng, "", 0)
	look(10)
	if n := strings.Count(eng.sent(), rolledUpSlot1); n != 1 {
		t.Fatalf("rolled up %d times, want once:\n%s", n, eng.sent())
	}
	if n := srv.notices.next(false); n != nil {
		t.Errorf("nobody needs a message about it: %+v", n)
	}

	setHub(srv, eng, "", 1) // after a restart: something is in the nozzle, nobody knows from which slot
	pullBack(1)
	look(10)
	if strings.Contains(eng.sent(), "TEST_HUB") {
		t.Error("moved a slot although it could be the one in the nozzle")
	}
	setHub(srv, eng, "0-0", 1) // another one, but it is in the way
	look(10)
	if strings.Contains(eng.sent(), "TEST_HUB") {
		t.Error("pushed a second filament into the shared tube")
	}
	setHub(srv, eng, "", 0)
	look(10)
	if !strings.Contains(eng.sent(), strokeGcode(1, longStrokes, slackSpeed)) {
		t.Errorf("slot 2 was not rolled up:\n%s", eng.sent())
	}
}

// The movements against what was measured, for spools that are full and nearly empty.
func TestStrokesKeepTheSpoolTight(t *testing.T) {
	const toolhead, shared = 0, -573 // where the tip is, in mm
	run := func(what string, strokes []int, at int, loose, share float64) (int, float64, float64) {
		most := loose
		for _, mm := range strokes {
			if at += mm; mm > 0 {
				loose = math.Max(0, loose-float64(mm))
			} else {
				loose += float64(-mm) * share
			}
			most = math.Max(most, loose)
			if at > toolhead-20 || at < shared-300-120 {
				t.Errorf("%s: the tip is at %d mm: in the toolhead, or out of the ACE", what, at)
			}
		}
		return at, loose, most
	}
	type spool struct{ told, grams float64 }
	spools := []spool{{-1, 1000}, {-1, 700}, {-1, 400}}
	for g := 20.0; g <= 1000; g += 20 {
		spools = append(spools, spool{g, g}, spool{g * 1.15, g}, spool{g * 0.85, g})
	}
	for _, sp := range spools {
		share, told := looseShare(sp.grams)-0.05, windUnknown
		if sp.told >= 0 {
			told = looseShare(sp.told)
		}
		pieces, park := windBack(told)
		at, loose, most := run("pieces", pieces, -125, 30+150*share, share)
		if at != -125-windWay {
			t.Errorf("%+v: the engine takes over at %d mm", sp, at)
		}
		loose += float64(at-shared+300) * share
		// A turn hangs over the edge when it is longer than this, and nothing helps for the engine's own pull.
		most = math.Max(most, loose)
		if room := math.Pi * 100 * share; most > room*1.25+12 {
			t.Errorf("%+v: up to %.0f mm loose, there is room for %.0f", sp, most, room)
		}
		if at, loose, _ = run("park", park, shared-300, loose, share); at < shared-300 || at > shared-300+150 || loose > 12 {
			t.Errorf("%+v: parked at %d mm with %.0f mm loose", sp, at, loose)
		}
		if at, _, _ = run("long", longStrokes, at, 850*share, share); at > shared-300+150 {
			t.Errorf("after the engine: at %d mm", at)
		}
	}
	forward := func(share float64) (n, mm int) {
		pieces, park := windBack(share)
		for _, s := range append(append([]int{}, pieces...), park...) {
			if s > 0 {
				n, mm = n+1, mm+s
			}
		}
		return n, mm
	}
	// Seven strokes and 550 mm before 1.5.1, for every spool: "it keeps feeding and going back out".
	if n, mm := forward(looseShare(900)); n > 4 || mm > 260 {
		t.Errorf("a spool that is nearly full: %d strokes forward, %d mm", n, mm)
	}
	if n, mm := forward(looseShare(600)); n > 5 || mm > 420 {
		t.Errorf("a spool that is half full: %d strokes forward, %d mm", n, mm)
	}
	if g := strokeGcode(5, []int{100, -150}, 40); g != "TEST_HUB ACTION=14 COUNT=1 ID=1 INDEX=1 LENGTH=100 SPEED=40\nTEST_HUB ACTION=15 COUNT=1 ID=1 INDEX=1 LENGTH=150 SPEED=40 MODE=0" {
		t.Error(g)
	}
}

// The plan follows what the user has entered for the slot.
func TestWindingKnowsTheSpool(t *testing.T) {
	srv, _, _ := fourSlots(t)
	if p, k := srv.windFor(2); fmt.Sprint(p, k) != fmt.Sprint(usualPieces, usualPark) {
		t.Errorf("nobody has said how much there is: %v %v", p, k)
	}
	if err := srv.spools.set("2", 950); err != nil {
		t.Fatal(err)
	}
	want, _ := windBack(looseShare(950))
	if p, _ := srv.windFor(2); fmt.Sprint(p) != fmt.Sprint(want) || fmt.Sprint(p) == fmt.Sprint(usualPieces) {
		t.Errorf("a full spool: %v", p)
	}
}

func TestWhatLeavesNoLoop(t *testing.T) {
	now := time.Now()
	slot := func(status string, loaded bool) []AceSlot {
		return []AceSlot{{Index: 2, Status: status, Loaded: loaded}}
	}
	for _, c := range []struct {
		what   string
		steps  []string // status and seconds
		loaded bool
		want   int
	}{
		{"a full pull-back", []string{"ready 1", "shifting 1", "unwinding 40", "ready 9"}, false, 2},
		{"the short one while loading", []string{"unwinding 2", "ready 9"}, false, -1},
		{"loaded again since", []string{"unwinding 40", "ready 1", "feeding 20", "ready 9"}, false, -1},
		{"taken off the ACE", []string{"unwinding 40", "ready 1", "empty 3", "ready 9"}, false, -1},
		{"in the nozzle", []string{"unwinding 40", "ready 9"}, true, -1},
		{"not at rest for long enough", []string{"unwinding 40", "ready 2"}, false, -1},
	} {
		var w slackWatch
		got := -1
		for _, st := range c.steps {
			var name string
			var secs int
			_, _ = fmt.Sscanf(st, "%s %d", &name, &secs)
			for ; secs > 0; secs-- {
				now = now.Add(time.Second)
				got = w.look(slot(name, c.loaded), true, now)
			}
		}
		if got != c.want {
			t.Errorf("%s: %d, want %d", c.what, got, c.want)
		}
	}
}

func TestLoopSettingOnTheWebPage(t *testing.T) {
	srv, _, url := fourSlots(t)
	if c := srv.GetACEProConfig(); c["tighten_spool"] != true {
		t.Errorf("must be on by default: %v", c)
	}
	post(t, url+"/opens1/ace/config", `{"tighten_spool":false}`)
	if srv.settings.Get().TightenSpool || srv.GetACEProConfig()["tighten_spool"] != false {
		t.Error("cannot be turned off")
	}
	post(t, url+"/opens1/ace/config", `{"auto_refill":true}`)
	if srv.settings.Get().TightenSpool {
		t.Error("changed by another setting")
	}
	if unsafeCommand("TEST_HUB ACTION=1", true) == "" {
		t.Error("the console may not test the ACE during a print")
	}
}
