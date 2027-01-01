package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func queueServer(t *testing.T) (*OpenS1Server, *fakeEngine, string) {
	t.Helper()
	srv, eng, url := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}, [2]string{"ready", "PETG"}, [2]string{"empty", ""}, [2]string{"empty", ""}))
	for _, n := range []string{"one.gcode", "two.gcode", "three.gcode"} {
		writeGcode(t, eng, n, boxGcode(4))
	}
	waitFor(t, "the engine", func() bool { return srv.klipper.IsConnected() && len(aceBoxes(srv.klipper.GetStatusSnapshot())) == 1 })
	return srv, eng, url
}

func files(srv *OpenS1Server) string {
	var out []string
	for _, q := range srv.queue.items() {
		out = append(out, plainName(q.File))
	}
	return strings.Join(out, " ")
}

func TestTheWaitingList(t *testing.T) {
	srv, eng, url := queueServer(t)
	ask := func(want int, body string) map[string]any {
		t.Helper()
		code, m := post(t, url+"/opens1/queue", body)
		if code != want {
			t.Fatalf("%s: %d %v", body, code, m)
		}
		return m
	}
	for _, n := range []string{"one", "two", "three"} {
		ask(200, fmt.Sprintf(`{"action":"add","file":"%s.gcode","pause_at":[3]}`, n))
	}
	ask(409, `{"action":"add","file":"nothing.gcode"}`)
	ask(409, `{"action":"add","file":"../../etc/passwd"}`)
	last := srv.queue.items()[2]
	ask(200, fmt.Sprintf(`{"action":"move","id":%d,"to":0}`, last.ID))
	if files(srv) != "three one two" {
		t.Errorf("list %s", files(srv))
	}
	if again := newPrintList(filepath.Dir(srv.queue.path)); len(again.items()) != 3 || again.items()[0].PauseAt[0] != 3 {
		t.Errorf("the list is not kept: %+v", again.items())
	}
	// Nothing starts before somebody has looked at the plate.
	if m := ask(409, `{"action":"start"}`); !strings.Contains(fmt.Sprint(m), "plate") {
		t.Errorf("%v", m)
	}
	_ = os.Remove(filepath.Join(eng.gcodeDir, "three.gcode"))
	if q := srv.nextInList(); q == nil || q.File != "one.gcode" {
		t.Errorf("a file that is gone blocks the list: %+v", q)
	}
	ask(200, `{"action":"start","plate_empty":true}`)
	waitFor(t, "the start", func() bool { return strings.Contains(eng.sent(), `FILENAME="one.gcode"`) })
	waitFor(t, "the end of the preparation", func() bool { return srv.prep.snapshot()["active"] != true })
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "one.gcode"}, nil)
	srv.tickQueue(time.Now())
	if files(srv) != "three two" {
		t.Errorf("what prints is still in the list: %s", files(srv))
	}
	ask(409, `{"action":"start","plate_empty":true}`) // one is printing
	if files(srv) != "three two" {
		t.Errorf("list %s", files(srv))
	}
	srv.printEnded("complete", "one.gcode", "", 60)
	if n := srv.notices.next(false); n == nil || n.Page != "queue" || !strings.Contains(n.Text, "Next in the list: two") {
		t.Errorf("%+v", n)
	}
	ask(200, `{"action":"clear"}`)
	if files(srv) != "" {
		t.Error("not cleared")
	}
}

func TestAPrintThatDoesNotStartStaysInTheList(t *testing.T) {
	srv, eng, _ := queueServer(t)
	writeGcode(t, eng, "fine.gcode", boxGcode(4)+"; nozzle_diameter = 0.2\n")
	if err := srv.queueAdd(queuedPrint{File: "fine.gcode"}); err != nil {
		t.Fatal(err)
	}
	if err := srv.startQueued(0); err == nil {
		t.Fatal("sliced for another nozzle")
	}
	srv.tickQueue(time.Now().Add(time.Hour))
	if files(srv) != "fine" {
		t.Errorf("list %q", files(srv))
	}
}

func TestAPrintForLater(t *testing.T) {
	atOnce(t)
	srv, eng, url := queueServer(t)
	plan := func(body string) (int, string) {
		code, m := post(t, url+"/opens1/queue", body)
		return code, fmt.Sprint(m)
	}
	if code, m := plan(`{"action":"later","file":"one.gcode","in":7200}`); code != 409 || !strings.Contains(m, "plate") {
		t.Errorf("%d %s", code, m)
	}
	if code, m := plan(`{"action":"later","file":"one.gcode","in":5,"plate_empty":true}`); code != 409 {
		t.Errorf("in 5 seconds: %d %s", code, m)
	}
	if code, m := plan(`{"action":"later","file":"one.gcode","in":7200,"plate_empty":true}`); code != 200 || !strings.Contains(m, "later") {
		t.Fatalf("%d %s", code, m)
	}
	now := time.Now()
	srv.tickQueue(now.Add(time.Hour))
	if strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") || srv.queue.soon() {
		t.Fatal("too early")
	}
	srv.tickQueue(now.Add(2*time.Hour + time.Second))
	waitFor(t, "the start", func() bool { return strings.Contains(eng.sent(), `FILENAME="one.gcode"`) })
	if srv.queue.later() != nil {
		t.Error("it would start again")
	}
	if n := srv.notices.next(false); n != nil {
		t.Errorf("%+v", n)
	}
}

func TestAPlannedPrintIsDroppedWhenThePlateIsUsed(t *testing.T) {
	atOnce(t)
	srv, eng, _ := queueServer(t)
	if err := srv.planLater(queuedPrint{File: "one.gcode"}, time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	if err := srv.startPrintFile("two.gcode"); err != nil {
		t.Fatal(err)
	}
	if srv.queue.later() != nil {
		t.Fatal("it would print onto the other one")
	}
	if n := srv.notices.next(false); n == nil || !strings.Contains(n.Text, "plate may not be empty") {
		t.Errorf("%+v", n)
	}
	waitFor(t, "the end of the preparation", func() bool { return srv.prep.snapshot()["active"] != true })
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "two.gcode"}, nil)
	if err := srv.planLater(queuedPrint{File: "one.gcode"}, time.Hour, 0); err == nil {
		t.Error("planned onto a plate that is in use")
	}
	// One that was started past Open S1, on the engine itself.
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	if err := srv.planLater(queuedPrint{File: "one.gcode"}, time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "two.gcode"}, nil)
	srv.tickQueue(time.Now())
	if srv.queue.later() != nil {
		t.Error("not noticed")
	}
}

func TestAPlannedPrintAfterARestart(t *testing.T) {
	atOnce(t)
	srv, eng, _ := queueServer(t)
	if err := srv.planLater(queuedPrint{File: "one.gcode"}, 2*time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(srv.queue.path)
	real := time.Now()
	started := func() bool { return strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") }

	srv.queue = newPrintList(dir)
	srv.tickQueue(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) // the clock is not set yet
	srv.tickQueue(real.Add(time.Hour))
	if started() || srv.queue.later() == nil {
		t.Fatal("too early, or forgotten")
	}
	// Switched off over the time and on again hours later: nobody knows what is on the plate.
	srv.tickQueue(real.Add(5 * time.Hour))
	if started() || srv.queue.later() != nil {
		t.Error("started hours too late")
	}
	if n := srv.notices.next(false); n == nil || !strings.Contains(n.Text, "switched off") {
		t.Errorf("%+v", n)
	}
}

func TestAPlannedPrintOfAFileThatWasReplaced(t *testing.T) {
	atOnce(t)
	srv, eng, _ := queueServer(t)
	if err := srv.planLater(queuedPrint{File: "one.gcode"}, 2*time.Hour, 0); err != nil {
		t.Fatal(err)
	}
	writeGcode(t, eng, "one.gcode", boxGcode(9))
	srv.tickQueue(time.Now().Add(3 * time.Hour))
	if strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") {
		t.Error("another file than the one that was planned")
	}
	if n := srv.notices.next(false); n == nil || !strings.Contains(n.Text, "replaced") {
		t.Errorf("%+v", n)
	}
}

func TestDryingBeforeAPlannedPrint(t *testing.T) {
	atOnce(t)
	srv, eng, _ := queueServer(t)
	// 4 hours of drying, wanted in an hour: the print waits for the dryer.
	if err := srv.planLater(queuedPrint{File: "one.gcode"}, time.Hour, 4); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	srv.tickQueue(now.Add(time.Second))
	p := eng.lastParams("filament_hub/start_drying")
	if p == nil || toFloat(p["temp"]) != 45 || toFloat(p["duration"]) < 235 || toFloat(p["duration"]) > 241 {
		t.Fatalf("dryer %v", p)
	}
	forget(eng)
	srv.tickQueue(now.Add(2 * time.Second))
	srv.tickQueue(now.Add(3 * time.Hour))
	if eng.called("filament_hub/start_drying") || strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") {
		t.Fatal("started twice, or printed too early")
	}
	eng.mu.Lock()
	hub := eng.status["filament_hub"].(map[string]any)["filament_hubs"].([]any)[0].(map[string]any)
	hub["dryer_status"] = map[string]any{"status": "drying", "target_temp": 45.0, "remain_time": 1.0}
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	srv.tickNotices()
	srv.tickQueue(now.Add(4*time.Hour + time.Second))
	if !eng.called("filament_hub/stop_drying") {
		t.Error("the dryer runs on")
	}
	waitFor(t, "the start", func() bool { return strings.Contains(eng.sent(), `FILENAME="one.gcode"`) })

	// Taken back: the dryer stops as well.
	waitFor(t, "the end of the preparation", func() bool { return srv.prep.snapshot()["active"] != true })
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	if err := srv.planLater(queuedPrint{File: "two.gcode"}, 10*time.Hour, 6); err != nil {
		t.Fatal(err)
	}
	forget(eng)
	srv.tickQueue(time.Now().Add(time.Hour))
	if eng.called("filament_hub/start_drying") {
		t.Error("the dryer began hours too early")
	}
	srv.tickQueue(time.Now().Add(5 * time.Hour))
	if !eng.called("filament_hub/start_drying") {
		t.Fatal("the dryer did not begin")
	}
	srv.dropLater(0, "")
	if !eng.called("filament_hub/stop_drying") {
		t.Error("the dryer runs on for a print that will not come")
	}
}
