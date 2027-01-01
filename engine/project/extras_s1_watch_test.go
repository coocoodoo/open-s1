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

func TestTheWheelTellsAStuckSpool(t *testing.T) {
	hub := watch_hub()
	e, wheel := 100., 5000.
	// print moves the extruder on in small steps, with retractions, and the
	// wheel by its share of it; it says after how many mm the alarm came.
	print := func(mm float64, share float64) float64 {
		for done := 0.; done < mm; done += 2 {
			if hub.watch_wheel(e, wheel) {
				return done
			}
			e += 2
			wheel += 2 * share
			if math.Mod(done, 20) == 0 {
				hub.watch_wheel(e-0.8, wheel+0.8*share)
				wheel += 1.6 * share
			}
		}
		return -1
	}
	if at := print(1000, 1); at >= 0 {
		t.Fatalf("a spool that turns well is stuck after %g mm", at)
	}
	if at := print(400, 0.5); at >= 0 {
		t.Fatalf("a wheel that slips now and then is stuck after %g mm", at)
	}
	at := print(400, 0)
	if at < 60 || at > 130 {
		t.Fatalf("a spool that stands still was noticed after %g mm", at)
	}
	hub.watch_wheel_anew() // the print was paused and goes on
	if at := print(400, 1); at >= 0 {
		t.Fatalf("free again, and stuck after %g mm", at)
	}

	// a wheel that never turns proves nothing
	hub = watch_hub()
	if at := print(1000, 0); at >= 0 {
		t.Fatalf("a wheel that does not turn at all raised the alarm after %g mm", at)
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
