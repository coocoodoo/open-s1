package project

import (
	"encoding/json"
	"math"
	"testing"
)

func watch_hub() *S1Hub {
	hub := &S1Hub{settings: map[string]interface{}{}, said: map[string]bool{}, stuck_length: 40, stuck_count: 2, has_switch: true}
	hub.watch.looks = map[int]hub_look{}
	hub.watch_new_job()
	return hub
}

// wheel_print feeds the check with a print: a stretch of mm at a speed, with the
// wheel turning by its share.  It says after how many mm the alarm came, or -1.
type wheel_print struct {
	hub           *S1Hub
	now, e, wheel float64
}

func (p *wheel_print) run(mm, share, speed float64) float64 {
	for done := 0.; done < mm; done += 2 {
		if p.hub.watch_wheel(p.now, p.e, p.wheel) {
			return done
		}
		p.e += 2
		p.wheel += 2 * share
		p.now += 2 / speed
	}
	return -1
}

func TestTheWheelTellsAStuckSpool(t *testing.T) {
	for _, share := range []float64{0.35, 0.5, 1, 1.3} {
		p := &wheel_print{hub: watch_hub(), e: 100, wheel: 5000}
		if at := p.run(1000, share, 5); at >= 0 {
			t.Fatalf("%g: a spool that turns well is stuck after %g mm", share, at)
		}
		if at := p.run(900, 0, 5); at < 440 || at > 620 {
			t.Fatalf("%g: a spool that stands still was noticed after %g mm", share, at)
		}
		if at := p.run(1000, 0, 5); at >= 0 {
			t.Fatalf("%g: resumed, and the same alarm again after %g mm", share, at)
		}
		p.run(1000, share, 5)
		if at := p.run(900, 0, 6); at < 0 {
			t.Fatalf("%g: the wheel has proven itself again, and a stuck spool is not noticed", share)
		}
	}
}

// A wheel that never turns proves nothing, nor does one that slips.
func TestAWheelThatProvesNothing(t *testing.T) {
	for _, share := range []float64{0, 0.05, 0.1, 0.2} {
		p := &wheel_print{hub: watch_hub()}
		if at := p.run(1000, share, 5); at >= 0 {
			t.Fatalf("a wheel that turns by %g raised the alarm after %g mm", share, at)
		}
		if at := p.run(1000, 0, 5); at >= 0 {
			t.Fatalf("a wheel that turned by %g and stands raised the alarm after %g mm", share, at)
		}
	}
	p := &wheel_print{hub: watch_hub()}
	p.hub.settings["wheel_proven"] = 1 // kept by a version before this one
	p.hub.watch_new_job()
	for i := 0; i < 400; i++ {
		if at := p.run(20, []float64{0.9, 0.8, 0.7, 0, 0, 0, 0.05, 0.9, 0, 0.1}[i%10], 5); at >= 0 {
			t.Fatal("a wheel that slips now and then raised the alarm")
		}
	}
}

// Seen on a real printer: the wheel follows a fast print and stands in a slow one.
func TestTheWheelStandsWhenItIsSlow(t *testing.T) {
	p := &wheel_print{hub: watch_hub()}
	for i := 0; i < 5; i++ {
		if at := p.run(600, 0.5, 6); at >= 0 {
			t.Fatalf("fast: alarm after %g mm", at)
		}
		if at := p.run(300, 0, 1.7); at >= 0 {
			t.Fatalf("slow: alarm after %g mm", at)
		}
	}
	p.run(600, 0.5, 6)
	if at := p.run(900, 0, 6.5); at < 0 {
		t.Fatal("a jam at a speed at which the wheel has proven itself is not noticed")
	}
}

// What the wheel really showed of 12 m of silk PLA on 2026-12-31, in tenths of
// every 40 mm.  The print was fine from its first line to its last.
func TestAWheelOnARealPrinter(t *testing.T) {
	const shown = "" +
		"900000000000000000000000000000000000000000000000000000100000003000000000011" +
		"300100000020000004001253426100162866516715533996248999289996776992169987889" +
		"998999999999859899999981618996298975969795039895098936899866799961005200004" +
		"100013000205000100042434307773864340141106644666646888516636776686677268895"
	p := &wheel_print{hub: watch_hub()}
	for i, c := range shown {
		if at := p.run(40, float64(c-'0')/10, 2); at >= 0 {
			t.Fatalf("false alarm after %d mm", i*40)
		}
	}
}

func TestTheAcePushesInVain(t *testing.T) {
	hub := watch_hub()
	push := func(from, to, wheel, turns float64) (alarms int) {
		for s := from; s <= to; s += 0.5 {
			if hub.watch_push(s, wheel+(s-from)*turns) {
				alarms++
			}
		}
		return alarms
	}
	for i := 0.; i < 50; i++ { // short bursts, and the wheel stands all the time
		if push(0, 4, 100, 0) != 0 {
			t.Fatal("a burst is an alarm")
		}
	}
	if push(0, 60, 100, 2) != 0 {
		t.Fatal("a long push is an alarm, and the filament moves")
	}
	if n := push(0, 60, 300, 0); n != 1 {
		t.Fatalf("a stuck spool made %d alarms", n)
	}
	if n := push(0, 60, 300, 0); n != 1 {
		t.Fatalf("still stuck after going on, and %d alarms", n)
	}
}

func TestTheHeadRunsEmpty(t *testing.T) {
	hub := watch_hub()
	hub.watch.started_at = 100
	hub.filament_present = 1
	if hub.watch_gone(10, 100) || hub.watch_gone(11, 150) {
		t.Fatal("there is filament")
	}
	hub.filament_present = 0
	if hub.watch_gone(12, 160) {
		t.Fatal("a switch that opens for a moment counts at once")
	}
	hub.filament_present = 1
	hub.watch_gone(12.25, 161)
	hub.filament_present = 0
	if hub.watch_gone(12.5, 162) || hub.watch_gone(12.75, 162) {
		t.Fatal("too early")
	}
	if !hub.watch_gone(13.1, 163) {
		t.Fatal("the head is empty and nobody notices")
	}

	// a print that starts with an empty head
	hub = watch_hub()
	hub.watch.started_at = 100
	if hub.watch_gone(1, 110) || hub.watch_gone(2, 114) {
		t.Fatal("the first mm must not count: the file may load filament itself")
	}
	hub.watch_gone(3, 120)
	if !hub.watch_gone(4, 121) {
		t.Fatal("it prints air")
	}
}

// A print that waits at its end for its filament to be taken out is not one
// whose spool ran out.
func TestFilamentTakenOutOnPurpose(t *testing.T) {
	hub := watch_hub()
	if hub.watch_rests(500) {
		t.Fatal("the watch rests, and nobody took anything out")
	}
	hub.watch_taken()
	for _, e := range []float64{500, 499, 474, 474, 478, 474, 485} { // the cut, the pull, and standing still
		if !hub.watch_rests(e) {
			t.Fatalf("an empty head is an alarm at %g mm", e)
		}
	}
	if hub.watch_rests(490) || hub.watch_rests(491) {
		t.Fatal("it prints on, and nobody watches")
	}
	hub.watch_taken()
	hub.watch_new_job()
	if hub.watch_rests(1) {
		t.Fatal("the next print is not watched")
	}
}

func TestASlotForTheRefill(t *testing.T) {
	hub := watch_hub()
	slot := func(kind string, r, g, b int) map[string]interface{} {
		if kind == "" {
			return map[string]interface{}{"status": "empty", "type": "", "color": []interface{}{0, 0, 0}}
		}
		return map[string]interface{}{"status": "ready", "type": kind, "color": []interface{}{float64(r), float64(g), float64(b)}}
	}
	slots := func(list ...map[string]interface{}) {
		all := []interface{}{}
		for i, s := range list {
			s["index"] = float64(i)
			all = append(all, s)
		}
		hub.boxes[0] = &hub_box{hub: hub, status: map[string]interface{}{"slots": all}}
	}
	hub.watch.looks[0] = hub_look{"PLA", []int{230, 40, 40}}
	slots(slot("", 0, 0, 0), slot("PLA", 40, 60, 230), slot("PLA", 228, 44, 40), slot("PLA", 230, 40, 40))
	if got := hub.refill_for(0); got != -1 {
		t.Fatalf("nobody asked for a refill, and slot %d was taken", got)
	}
	hub.settings["auto_refill"] = true
	if got := hub.refill_for(0); got != 2 {
		t.Fatalf("slot %d", got)
	}
	hub.mapping = map[int]int{0: 0, 1: 2}
	if got := hub.refill_for(0); got != 3 {
		t.Fatalf("slot %d was taken, which the print uses for something else", got)
	}
	hub.map_slot(0, 3)
	if hub.mapping[0] != 3 || hub.mapping[1] != 2 {
		t.Fatalf("mapping %v", hub.mapping)
	}
	slots(slot("", 0, 0, 0), slot("PETG", 230, 40, 40), slot("PLA", 190, 40, 40), slot("", 0, 0, 0))
	if got := hub.refill_for(0); got != -1 {
		t.Fatalf("slot %d is another material or colour", got)
	}
	if got := hub.refill_for(1); got != -1 {
		t.Fatal("what was in slot 2 is not known")
	}
	hub.mapping = nil
	hub.map_slot(1, 2)
	if hub.mapping[1] != 2 {
		t.Fatal("without a mapping T1 is slot 1, and goes to slot 2 now")
	}
}

func TestTheRecordOfAPrintIsReadAgain(t *testing.T) {
	t.Setenv("S1_RESUME_FILE", t.TempDir()+"/resume.json")
	if job, _ := power_load(); job != nil {
		t.Fatal("a record out of nothing")
	}
	place := &power_place{Id: 7, Position: 1234, Z: 3.4, Mapping: map[int]int{0: 2}, Slot: 2, State: &Saved_states{Absolute_coord: true,
		Base_position: []float64{0, 0, 0.1, 5}, Last_position: []float64{10, 20, 3.1, 7}, Homing_position: []float64{0, 0, 0.1, 0}}}
	params := map[string]interface{}{"min_x": 5., "max_x": 245., "min_y": 5., "max_y": 245., "x_count": 5, "y_count": 5, "mesh_x_pps": 2, "mesh_y_pps": 2,
		"algo": "bicubic", "tension": 0.2}
	points := [][]float64{}
	for y := 0; y < 5; y++ {
		row := []float64{}
		for x := 0; x < 5; x++ {
			row = append(row, float64(x)*0.01-float64(y)*0.02)
		}
		points = append(points, row)
	}
	if err := power_store(power_job_path(), &power_job{Version: power_version, Id: 7, Path: "/a.gcode", Size: 5000, Mesh: params, Points: points}); err != nil {
		t.Fatal(err)
	}
	if err := power_store(power_path(), place); err != nil {
		t.Fatal(err)
	}
	job, got := power_load()
	if job == nil || got.Position != 1234 || got.Mapping[0] != 2 || got.State.Last_position[2] != 3.1 {
		t.Fatalf("read %+v %+v", job, got)
	}
	want, err := power_mesh(params, points)
	if err != nil {
		t.Fatal(err)
	}
	mesh, err := power_mesh(job.Mesh, job.Points)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range [][2]float64{{5, 5}, {77, 140}, {245, 245}} {
		if a, b := mesh.Calc_z(p[0], p[1]), want.Calc_z(p[0], p[1]); math.Abs(a-b) > 1e-9 {
			t.Fatalf("the bed map is another one at %v: %g, was %g", p, a, b)
		}
	}
	// the two files belong to different jobs: the power went between the writes
	place.Id = 8
	power_store(power_path(), place)
	if job, _ := power_load(); job != nil {
		t.Fatal("half of another job")
	}
	power_drop()
	raw, _ := json.Marshal(place)
	if len(raw) > 1500 {
		t.Fatalf("a place takes %d bytes, every other second", len(raw))
	}
}
