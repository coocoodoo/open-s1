package project

import (
	"fmt"
	"math"
	"strings"

	"k3c/common/constants"
	"k3c/common/logger"
	"k3c/common/utils/object"
)

// Looking after the filament while a print runs, for extras_s1_hub.go:
//
//	runout   the switch in the head lets go: the spool is at its end.  The
//	         print pauses.  With automatic refill the next slot with the same
//	         material and colour is loaded and the print goes on by itself.
//	stuck    the filament does not follow: a tangled spool or a jam in the
//	         tube.  The ACE pushes and pushes, and the tracker's wheel stands.
//	         With a spool on the holder there is only the wheel.  The print
//	         pauses.
//
// And what belongs to a pause: the nozzle is lifted and waits over the waste
// chute instead of on the part, cools down when nobody comes, and goes back
// to where it was the way it came.
//
// Everything here watches from outside of the print file.  It never stops a
// move that is under way: the print pauses between two lines, as with the
// pause button.

const (
	hub_watch_time   = 0.25 // s between looks
	hub_gone_time    = 0.5  // s the head's switch must be open before that counts
	hub_blind_length = 15.0 // mm pushed with an empty head before that counts, too
	hub_wheel_least  = 0.25 // a stretch in which the wheel shows this much of what the extruder took is good
	hub_wheel_even   = 0.4  // if it is no further than this from the ones before it
	hub_wheel_stands = 0.05 // and one with no more than this is a wheel that stands
	hub_wheel_proof  = 8    // good stretches without a break before a standing wheel means anything
	hub_wheel_bad    = 12   // standing stretches, at least, that make an alarm
	hub_push_time    = 10.0 // s the ACE pushes without a break when the filament does not come
	hub_push_wheel   = 4.0  // mm the wheel may show meanwhile
	hub_park_lift    = 3.0  // mm, lift before the way to the chute
	hub_prime_length = 8.0  // mm pushed out over the chute before a paused print goes on
	hub_tail_length  = 60.0 // mm pushed after a new spool on the holder, to join the end before it
	hub_same_colour  = 12.0 // steps of 255 per channel that still are the same colour
	hub_refills_most = 40   // in one print; more is a switch that lies

	hub_err_runout = "10011716 filament is runout"
	hub_err_stuck  = "10011730 filament stuck or tangled"
)

// hub_place is where the nozzle left the part, in the print file's own
// coordinates, so that the bed map and the offsets stay applied on the way back.
type hub_place struct {
	x, y, z float64
	next    bool // left at a change of filament: the file says where it goes next
}

type hub_look struct {
	kind   string
	colour []int
}

type hub_watch struct {
	timer        *ReactorTimer
	busy         int  // the hub itself moves the filament: nothing to look at
	interrupting bool // a pause from here is on its way
	seen         bool // the head has seen filament in this job
	gone_since   float64
	taken        bool    // a command took the filament out of the head in the middle of the job
	taken_from   float64 // extruder position since then, the lowest one; NaN: not known yet
	started_at   float64 // extruder position at the job's start; NaN: not known yet

	// the wheel
	from_e, from_wheel float64
	good, bad, odd     int
	from_time          float64
	share, slowest     float64 // of the good stretches: what the wheel showed, and the slowest of them in mm/s

	// the ACE
	pushes, push_wheel float64 // how long it has been pushing, and the wheel when it began
	push_told          bool

	back    *hub_place
	target  float64 // the nozzle's temperature before a long pause cooled it
	runout  bool    // the pause is for a spool on the holder that ran out
	refills int
	looks   map[int]hub_look // what was in each slot while there was something in it
}

func (self *S1Hub) watch_ready() {
	self.watch.looks = map[int]hub_look{}
	self.watch.started_at, self.watch.from_e = math.NaN(), math.NaN()
	self.watch.timer = self.reactor.Register_timer(self.watch_tick, constants.NOW)
	self.printer.Register_event_handler("virtual_sdcard:paused", self.handle_paused)
	self.printer.Register_event_handler("idle_timeout:pause_long", self.handle_pause_long)
}

func (self *S1Hub) watch_new_job() {
	w := &self.watch
	w.seen, w.gone_since, w.started_at, w.taken = false, 0, math.NaN(), false
	w.back, w.target, w.runout, w.refills = nil, 0, false, 0
	self.watch_wheel_anew()
	w.good = 0
}

func (self *S1Hub) watch_wheel_anew() {
	self.watch.from_e, self.watch.bad = math.NaN(), 0
}

// watch_taken: somebody takes the filament out on purpose. A print file can
// wait at its end for that, and a head that gets empty then is no spool that
// ran out: the finished print was paused and never ended.
func (self *S1Hub) watch_taken() {
	self.watch.taken, self.watch.taken_from = true, math.NaN()
}

// watch_rests says whether that is still so. It is over when the extruder goes
// on forward: an empty head counts again from there.
func (self *S1Hub) watch_rests(e float64) bool {
	w := &self.watch
	if !w.taken {
		return false
	}
	if math.IsNaN(w.taken_from) || e < w.taken_from {
		w.taken_from = e
	}
	w.taken = e-w.taken_from <= hub_blind_length
	return w.taken
}

// watch_on says whether one of the checks is switched on.
func (self *S1Hub) watch_on(name string) bool {
	return self.setting(name, 1) != 0
}

// extruded is how far the extruder has really turned, in mm: not what is
// planned, which is seconds ahead.
func (self *S1Hub) extruded(eventtime float64) (mm float64, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	toolhead := self.toolhead()
	extruder := toolhead.Get_extruder()
	if extruder == nil {
		return 0, false
	}
	return extruder.Find_past_position(toolhead.Mcu.Estimated_print_time(eventtime)), true
}

// job_runs says whether the print file is being worked on right now.
func (self *S1Hub) job_runs() bool {
	sd, _ := self.printer.Lookup_object("virtual_sdcard", nil).(*VirtualSD)
	stats, _ := self.printer.Lookup_object("print_stats", nil).(*PrintStats)
	return sd != nil && stats != nil && sd.Is_active() && !sd.Must_pause_work && stats.state == "printing" &&
		self.watch.busy == 0 && !self.watch.interrupting && !self.stop_print && !self.ending
}

func (self *S1Hub) watch_tick(eventtime float64) float64 {
	next := eventtime + hub_watch_time
	defer func() {
		if err := recover(); err != nil {
			if err == "exit" {
				panic(err)
			}
			logger.Errorf("filament watch: %v", err)
		}
	}()
	w := &self.watch
	self.note_looks()
	if !self.job_runs() {
		w.gone_since = 0
		self.watch_wheel_anew()
		return next
	}
	e, known := self.extruded(eventtime)
	if !known {
		return next
	}
	if math.IsNaN(w.started_at) {
		w.started_at = e
	}
	if self.watch_rests(e) {
		w.gone_since = 0
		self.watch_wheel_anew()
		return next
	}
	why := ""
	if self.has_switch && self.watch_on("runout_detect") && self.watch_gone(eventtime, e) {
		why = hub_err_runout
	} else if self.can_see_stuck() && self.watch_on("stuck_detect") {
		if !self.tracker_present() {
			// Nothing on the wheel: the end of the spool is past it and on its
			// way to the head, or the filament does not come this way.
			self.watch_wheel_anew()
		} else if wheel := self.tracker.wheel_length(); self.print_with_ace {
			if pushes, known := self.ace_pushes(); known && self.watch_push(pushes, wheel) {
				why = hub_err_stuck
			}
		} else if self.watch_wheel(eventtime, e, wheel) {
			why = hub_err_stuck
		}
	}
	if why != "" {
		w.interrupting = true
		self.reactor.Register_callback(func(interface{}) interface{} {
			self.interrupt(why)
			return nil
		}, constants.NOW)
	}
	return next
}

// watch_gone says whether the head has run empty: the switch is open for a
// moment after it has seen filament, or the extruder turns without any.
func (self *S1Hub) watch_gone(eventtime float64, e float64) bool {
	w := &self.watch
	if self.filament_present == 1 {
		w.seen, w.gone_since = true, 0
		return false
	}
	if !w.seen && e-w.started_at <= hub_blind_length {
		return false
	}
	if w.gone_since == 0 {
		w.gone_since = eventtime
	}
	return eventtime-w.gone_since >= hub_gone_time
}

func (self *S1Hub) can_see_stuck() bool {
	return self.tracker != nil && self.tracker_enable && self.stuck_length > 0
}

// ace_pushes is for how many seconds the ACE has been pushing the filament of
// this print without a break.  While the filament moves it pushes in short
// bursts.  A slot that has run empty is a case for the switch in the head.
func (self *S1Hub) ace_pushes() (seconds float64, known bool) {
	box := self.box_of(self.cur_slot)
	if box == nil || box.status == nil || self.slot_empty(self.cur_slot) {
		return 0, false
	}
	v, known := box.status["cont_assist_time"]
	if !known {
		return 0, false
	}
	seconds = hub_num(v)
	if seconds > 600 { // newer ones count in milliseconds
		seconds /= 1000
	}
	return seconds, true
}

// watch_push says whether the ACE pushes in vain.  The wheel cannot prove that
// the filament stands, see watch_wheel, but when it turns the filament moves.
func (self *S1Hub) watch_push(pushes, wheel float64) bool {
	w := &self.watch
	if pushes < 1 || pushes < w.pushes {
		w.push_wheel, w.push_told = wheel, false
	}
	w.pushes = pushes
	if w.push_told || pushes < hub_push_time || wheel-w.push_wheel > hub_push_wheel {
		return false
	}
	w.push_told = true
	return true
}

// watch_wheel compares the wheel with the extruder over one stretch after the
// other, and says whether the filament does not follow.  Pulling back and
// pushing again turns the wheel, too, so it can show more than the extruder
// took, never less.
//
// The wheel is a poor witness.  On a real printer with silk PLA (2026-12-31) it
// showed a third of what the ACE pushed in quickly, nothing at all of the first
// two metres of a print, then three quarters for a while, and then stood again
// for 300 mm.  So it has to follow evenly for a while in the same print, it has
// to stand for half a metre, and that only counts at a speed at which it has
// followed before.
func (self *S1Hub) watch_wheel(eventtime, e, wheel float64) bool {
	w := &self.watch
	if math.IsNaN(w.from_e) || e < w.from_e-self.stuck_length {
		w.from_e, w.from_wheel, w.from_time = e, wheel, eventtime
		return false
	}
	took := e - w.from_e
	if took < self.stuck_length {
		return false
	}
	turned := (wheel - w.from_wheel) / took
	speed := took / math.Max(eventtime-w.from_time, 0.001)
	w.from_e, w.from_wheel, w.from_time = e, wheel, eventtime
	proven := w.good >= hub_wheel_proof
	switch {
	case turned >= hub_wheel_least && (w.good == 0 || math.Abs(turned-w.share) <= hub_wheel_even*w.share):
		if w.good == 0 {
			w.share, w.slowest = turned, speed
		}
		w.share += (turned - w.share) / 4
		w.slowest = math.Min(w.slowest, speed)
		w.good, w.bad, w.odd = w.good+1, 0, 0
		return false
	case proven && turned <= hub_wheel_stands && speed < w.slowest:
		w.bad = 0 // it says nothing about a speed at which nobody has seen it turn
		return false
	case proven && turned > hub_wheel_stands && w.odd == 0:
		w.odd++ // one in between is how a jam begins
		return false
	case !proven || turned > hub_wheel_stands:
		if !proven {
			self.once("wheel", "the tracker's wheel does not turn evenly with the filament, so a tangle cannot be noticed")
		}
		w.good, w.bad, w.odd = 0, 0, 0
		return false
	}
	if w.bad++; w.bad < self.stuck_count || w.bad < hub_wheel_bad {
		return false
	}
	w.good, w.bad, w.odd = 0, 0, 0 // whoever resumes after this has looked: the wheel has to prove itself anew
	return true
}

// interrupt pauses the print for the filament.  It runs beside the print file.
func (self *S1Hub) interrupt(why string) {
	defer func() {
		self.watch.interrupting = false
		if err := recover(); err != nil {
			if err == "exit" {
				panic(err)
			}
			logger.Errorf("filament watch: %v", err)
		}
	}()
	w := &self.watch
	old := self.cur_slot
	logger.Infof("filament watch: %s (slot %d)", why, old+1)
	self.gcode.Run_script("PAUSE")
	if !self.is_paused() { // stopped in the meantime, or the file was at its end
		return
	}
	if why == hub_err_runout && self.print_with_ace && old >= 0 {
		self.pending_slot = old
		if slot := self.refill_for(old); slot >= 0 && w.refills < hub_refills_most {
			w.refills++
			self.map_slot(old, slot)
			self.pending_slot = slot
			self.last_error = ""
			self.say("slot %d ran out, going on with slot %d", old+1, slot+1)
			self.gcode.Run_script("RESUME")
			return
		}
	} else if why == hub_err_runout {
		w.runout = true
	}
	self.last_error = why
	self.gcode.Respond_raw("!! " + why)
	if self.print_with_ace && old >= 0 {
		self.say("the print is paused: %s (slot %d)", why, old+1)
	} else {
		self.say("the print is paused: %s", why)
	}
}

// map_slot has the rest of the print take another slot wherever it wants this one.
func (self *S1Hub) map_slot(from int, to int) {
	found := false
	for tool, slot := range self.mapping {
		if slot == from {
			self.mapping[tool] = to
			found = true
		}
	}
	if !found { // without a mapping T<n> is slot n
		if self.mapping == nil {
			self.mapping = map[int]int{}
		}
		self.mapping[from] = to
	}
}

func (self *S1Hub) is_paused() bool {
	pr, _ := self.printer.Lookup_object("pause_resume", nil).(*PauseResume)
	return pr != nil && pr.Is_paused
}

// note_looks remembers what is in each slot.  A slot that has run empty
// forgets it, and that is when it is needed.
func (self *S1Hub) note_looks() {
	if !self.has_ace() {
		return
	}
	for _, i := range self.slots() {
		if self.slot_empty(i) {
			continue
		}
		if kind, colour := self.slot_look(i); kind != "" && colour != nil {
			self.watch.looks[i] = hub_look{kind, colour}
		}
	}
}

// refill_for finds another slot with the same material and colour as the one
// that ran out; -1 when there is none or it is not wanted.  A slot that the
// print does not use otherwise is taken first.
func (self *S1Hub) refill_for(index int) int {
	want, ok := self.watch.looks[index]
	if self.setting("auto_refill", 0) == 0 || !ok {
		return -1
	}
	used := map[int]bool{}
	for _, slot := range self.mapping {
		used[slot] = true
	}
	best := -1
	for _, i := range self.slots() {
		if i == index || self.slot_empty(i) {
			continue
		}
		kind, colour := self.slot_look(i)
		if hub_same_filament(want, hub_look{kind, colour}) && (best < 0 || used[best] && !used[i]) {
			best = i
		}
	}
	return best
}

func hub_same_filament(a hub_look, b hub_look) bool {
	if a.kind == "" || !strings.EqualFold(strings.TrimSpace(a.kind), strings.TrimSpace(b.kind)) || len(a.colour) < 3 || len(b.colour) < 3 {
		return false
	}
	for i := 0; i < 3; i++ {
		if math.Abs(float64(a.colour[i]-b.colour[i])) > hub_same_colour {
			return false
		}
	}
	return true
}

// ---- a pause ---------------------------------------------------------------

// parked says that the hub brings the nozzle back itself.
func (self *S1Hub) parked() bool { return self.watch.back != nil }

// is_away says that the nozzle stands above where it left the part.
func (self *S1Hub) is_away() bool {
	pos := self.gcode_position()
	return self.watch.back != nil && len(pos) >= 3 && pos[2] > self.watch.back.z+0.3
}

// leave_part remembers where the nozzle is, once: a pause in the middle of a
// change must not take the waste chute for it.
func (self *S1Hub) leave_part(next bool) {
	if self.watch.back != nil {
		return
	}
	if pos := self.gcode_position(); len(pos) >= 3 {
		self.watch.back = &hub_place{x: pos[0], y: pos[1], z: pos[2], next: next}
	}
}

// back_to_part goes there again: across first, then down.
func (self *S1Hub) back_to_part() {
	back := self.watch.back
	self.watch.back = nil
	if back == nil {
		return
	}
	x, y := back.x, back.y
	if back.next {
		if sd, _ := self.printer.Lookup_object("virtual_sdcard", nil).(*VirtualSD); sd != nil {
			nx, ny, has_x, has_y := hub_next_xy(sd.File_path(), int64(sd.Next_file_position))
			if has_x {
				x = nx
			}
			if has_y {
				y = ny
			}
		}
	}
	self.run("G90\nG1 X%.3f Y%.3f F12000\nG1 Z%.3f F600", x, y, back.z)
	self.toolhead().Wait_moves()
}

func (self *S1Hub) can_park() bool {
	for _, name := range []string{"TO_THROW_POSITION", "WIPE_ENTER", "WIPE_NOZZLE1", "WIPE_STOP", "WIPE_EXIT",
		"MOVE_TO_PRE_SWEEP_POSITION", "MOVE_TO_SWEEP_POSITION"} {
		if self.gcode.Gcode_handlers[name] == nil {
			return false
		}
	}
	return self.homed("xyz")
}

// handle_paused runs at the end of PAUSE, once the state of the print file is
// saved: the nozzle leaves the part.
func (self *S1Hub) handle_paused([]interface{}) error {
	defer func() {
		if err := recover(); err != nil {
			if err == "exit" {
				panic(err)
			}
			logger.Errorf("the nozzle was not parked: %v", err)
		}
	}()
	if self.stopped() || !self.printing() || self.parked() || !self.can_park() {
		return nil // or it is over the chute already
	}
	self.watch.busy++
	defer func() { self.watch.busy-- }()
	self.leave_part(false)
	self.run("SAVE_GCODE_STATE NAME=S1_PARK")
	self.move_e(-self.retract_before, 40.0)
	if lift := math.Min(hub_park_lift, self.z_max-self.toolhead().Get_position()[2]); lift > 0.01 {
		self.run("G91\nG1 Z%.3f F600\nG90", lift)
	}
	self.move_to_throw_position()
	self.run("RESTORE_GCODE_STATE NAME=S1_PARK MOVE=0")
	return nil
}

func (self *S1Hub) nozzle_target() float64 {
	_, target := self.printer.Lookup_object("heaters", object.Sentinel{}).(*PrinterHeaters).Lookup_heater("extruder").Get_temp(self.reactor.Monotonic())
	return target
}

// handle_pause_long runs when a pause has lasted as long as the printer may
// stand idle.  The bed stays warm and the motors stay on, or the part would
// come loose and the place be lost; only the nozzle cools down.
func (self *S1Hub) handle_pause_long([]interface{}) error {
	if target := self.nozzle_target(); target > 0 {
		self.watch.target = target
		self.say("a long pause: the nozzle cools down until the print goes on")
		self.gcode.Run_script("M104 S0")
	}
	return nil
}

// warm_again brings the nozzle back to the print's temperature.
func (self *S1Hub) warm_again() {
	target := self.nozzle_target() // somebody may have chosen one meanwhile
	if target <= 0 {
		target = self.watch.target
	}
	self.watch.target = 0
	if target > 0 && self.nozzle_temp() < target-3 {
		self.say("heating the nozzle to %.0f before the print goes on", target)
		self.run("M109 S%.0f", target)
	}
}

// go_on is the way out of a pause.
func (self *S1Hub) go_on() {
	w := &self.watch
	w.busy++
	defer func() {
		w.busy--
		self.watch_wheel_anew()
		w.gone_since = 0
	}()
	self.warm_again()
	if self.stopped() {
		return
	}
	if self.print_with_ace && self.pending_slot >= 0 {
		slot := self.pending_slot
		self.pending_slot = -1
		self.change_to(slot, true)
		return
	}
	if w.runout && self.filament_present != 1 {
		self.pause_on(hub_err_runout)
		return
	}
	length := hub_prime_length
	if w.runout {
		length = hub_tail_length
	}
	w.runout, self.last_error = false, ""
	if self.print_with_ace {
		self.start_feed_assist()
	}
	filled := self.filament_present == 1 || !self.has_switch
	self.run("SAVE_GCODE_STATE NAME=S1_HUB")
	if self.parked() {
		if filled && self.hot() {
			fan := self.fan_value() * 255
			self.set_fan(0)
			if self.move_e(self.retract_before+length, self.sweep_speed) {
				self.toolhead().Wait_moves()
				self.pause(1.0)
			}
			self.shake_waste()
			self.wipe_filament()
			self.set_fan(fan)
		}
		self.run("WIPE_EXIT")
		self.back_to_part()
	} else if filled && self.reprint_extrude > 0 && self.move_e(self.reprint_extrude, hub_load_speed) {
		self.toolhead().Wait_moves()
	}
	self.run("RESTORE_GCODE_STATE NAME=S1_HUB MOVE=0")
}

// features names what this program looks after, for a front end that also
// works with programs that do not.
func (self *S1Hub) features() []string {
	out := []string{"park", "refill", "power", "pause_at"}
	if self.has_switch {
		out = append(out, "runout")
	}
	if self.can_see_stuck() {
		out = append(out, "stuck")
	}
	return out
}

// Cmd_RUNOUT_PAUSE and Cmd_REFILL_FILAMENT are the same by hand, inside a print.
func (self *S1Hub) Cmd_RUNOUT_PAUSE(argv interface{}) error {
	if !self.printing() {
		return nil
	}
	if self.print_with_ace && self.cur_slot >= 0 {
		self.pending_slot = self.cur_slot
	} else {
		self.watch.runout = true
	}
	self.pause_on(hub_err_runout)
	return nil
}

func (self *S1Hub) Cmd_REFILL_FILAMENT(argv interface{}) error {
	if !self.printing() || !self.print_with_ace || self.cur_slot < 0 {
		return nil
	}
	slot := self.refill_for(self.cur_slot)
	if slot < 0 {
		self.pending_slot = self.cur_slot
		self.pause_on(fmt.Sprintf("%s: no other slot has the same material and colour", hub_err_runout))
		return nil
	}
	self.map_slot(self.cur_slot, slot)
	self.change_to(slot, false)
	return nil
}
