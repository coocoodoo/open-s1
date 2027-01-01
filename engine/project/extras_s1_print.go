/*
# Print start and small stock commands of the Kobra S1.
#
# Copyright (C) 2026  Open S1 contributors
#
# This file may be distributed under the terms of the GNU GPLv3 license.
*/
package project

// The stock program for the Kobra S1 has commands and web requests of its
// own that print files and front ends made for this printer rely on.  The
// published source leaves them out.  This file rebuilds the ones that deal
// with starting a print, written from how the printer behaves, with plain
// commands the rest of this program already has:
//
//	G9111 bedTemp=<c> extruderTemp=<c> [wipeTemp=<c>]   get ready to print
//	G9112                                               brush the nozzle, cool it to the touch temperature
//	M900 K<value>                                       pressure advance, the Marlin way
//	SNAPSHOT                                            accepted, does nothing (no time lapse here)
//	M117 <text>                                         kept in the status, when nothing else takes it
//	SDCARD_RESUME_PRINT enable=<0|1>                    there is never a print to continue
//	PA_AUTO_CALIBRATE                                   refused with a clear message
//
//	level/auto_level, reson/resonance_detect, flow/flow_cali  {"S": 0|1}   wishes for the next G9111
//	print/set_extru_diameter  {"S": <mm>, "M": "<material>"}
//	print/query_resume_print
//	led/set_led  {"S": 0|1}    (section [led_pin])
//
// It is loaded for the section [printer_marco], which the printer's own
// config has (with that spelling).  Options, all optional:
//
//	start_wipe: 1      brush the nozzle in G9111 (needs the WIPE_* macros)
//	start_park: 1      heat to print temperature over the waste chute (needs TO_THROW_POSITION)
//
// The touch temperature comes from [leviQ3] extru_end_temp (140) and the
// usual brushing temperature from [multi_material_temp]
// default_leveling_swiping_temp (205), both where the stock config has them.

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"k3c/common/logger"
	"k3c/common/utils/object"
)

// how far above the touch temperature the nozzle may still be when cooling ends
const s1_cool_margin = 3.0

// what wait() waits for
const (
	s1_wait_reach  = iota // warm enough: within 2 degrees below the target, or above it
	s1_wait_settle        // steady at the target, as M109 and M190 wait
	s1_wait_cool          // down to the target plus the margin
)

type S1Print struct {
	printer    *Printer
	gcode      *GCodeDispatch
	touch_temp float64
	wipe_temp  float64
	start_wipe bool
	start_park bool
	// wishes for the next print start, set by web requests
	auto_level int
	resonance  int
	flow       int
	// the flow test waits for filament in the nozzle
	flow_pending bool
	// what the front end said is mounted
	nozzle_diameter float64
	material        string
	// set when a cancel arrives while G9111 waits
	cancelled bool
	stage     string
	message   string // the last M117 text
	z_max     float64

	gcode_move *GCodeMove
	power      s1_power // extras_s1_power.go
}

func NewS1Print(config *ConfigWrapper) *S1Print {
	self := &S1Print{}
	self.printer = config.Get_printer()
	self.gcode = self.printer.Lookup_object("gcode", object.Sentinel{}).(*GCodeDispatch)
	self.start_wipe = config.Getboolean("start_wipe", true, true)
	self.start_park = config.Getboolean("start_park", true, true)
	self.touch_temp = 140.
	if config.Has_section("leviQ3") {
		self.touch_temp = config.Getsection("leviQ3").Getfloat("extru_end_temp", 140., 0, 0, 0, 0, false)
	}
	self.wipe_temp = 205.
	if config.Has_section("multi_material_temp") {
		self.wipe_temp = config.Getsection("multi_material_temp").Getfloat(
			"default_leveling_swiping_temp", 205., 0, 0, 0, 0, false)
	}

	self.z_max = 250.
	if config.Has_section("stepper_z") {
		self.z_max = config.Getsection("stepper_z").Getfloat("position_max", 250., 0, 0, 0, 0, false)
	}

	self.gcode.Register_command("G9111", self.Cmd_G9111, false, "Get ready to print: heat, home, clean, load the bed map")
	self.gcode.Register_command("G9112", self.Cmd_G9112, false, "Brush the nozzle and cool it to the touch temperature")
	self.gcode.Register_command("M900", self.Cmd_M900, false, "Set pressure advance (K)")
	self.gcode.Register_command("SNAPSHOT", self.Cmd_SNAPSHOT, false, "Accepted, does nothing")
	if !self.has("M117") {
		self.gcode.Register_command("M117", self.Cmd_M117, true, "Note a message for the screen")
	}
	self.gcode.Register_command("SDCARD_RESUME_PRINT", self.Cmd_SDCARD_RESUME_PRINT, false,
		"Continue (enable=1) or drop (enable=0) a print that lost power")
	self.gcode.Register_command("PA_AUTO_CALIBRATE", self.Cmd_PA_AUTO_CALIBRATE, false,
		"Measure pressure advance with the force gauge, over the waste chute")
	self.gcode.Register_command("TOUCH_CHECK", self.Cmd_TOUCH_CHECK, false,
		"Watch the nozzle's touch sensor for SECONDS (10) without moving: a tap on the nozzle must show")

	webhooks := self.printer.Load_object(config, "webhooks", object.Sentinel{}).(*WebHooks)
	webhooks.Register_endpoint("level/auto_level", self.handle_auto_level)
	webhooks.Register_endpoint("reson/resonance_detect", self.handle_resonance)
	webhooks.Register_endpoint("flow/flow_cali", self.handle_flow)
	webhooks.Register_endpoint("print/set_extru_diameter", self.handle_set_extru_diameter)
	webhooks.Register_endpoint("print/query_resume_print", self.handle_query_resume)
	// A measurement of the bed takes minutes and nothing gets past the
	// command that is running.  This request does: it is answered at once
	// and the measurement ends at its next point (see s1_abort_requested).
	webhooks.Register_endpoint("s1/abort", func(web_request *WebRequest) (interface{}, error) {
		s1_note_abort()
		web_request.Send(map[string]interface{}{"aborting": true})
		return nil, nil
	})
	self.printer.Register_event_handler("s1_hub:nozzle_filled", func([]interface{}) error {
		self.flow_in_print()
		return nil
	})
	self.printer.Register_event_handler("project:pre_cancel", func([]interface{}) error {
		s1_note_abort()
		return nil
	})

	// The program announces a cancel before it queues behind the command
	// that is running.  That is the moment to stop waiting for a heater.
	self.printer.Register_event_handler("project:pre_cancel", self.handle_pre_cancel)
	// A job that was cancelled or that failed leaves the printer safe.
	self.printer.Register_event_handler("virtual_sdcard:after_cancel", self.handle_job_stopped)
	self.printer.Register_event_handler("virtual_sdcard:after_error", self.handle_job_stopped)

	// The place of the print is kept for the case that the power goes.
	self.gcode_move, _ = self.printer.Lookup_object("gcode_move", nil).(*GCodeMove)
	self.printer.Register_event_handler("project:ready", self.power_ready)
	self.printer.Register_event_handler("virtual_sdcard:start_print", self.power_new_job)
	self.printer.Register_event_handler("virtual_sdcard:paused", self.power_paused)
	self.printer.Register_event_handler("virtual_sdcard:cancel_print", self.power_job_over)
	self.printer.Register_event_handler("virtual_sdcard:finish_print", self.power_job_over)
	self.printer.Register_event_handler("virtual_sdcard:error_print", func([]interface{}) error {
		// a printer that has shut down still stands where it was
		self.power.keep = self.printer.Is_shutdown()
		return self.power_job_over(nil)
	})
	return self
}

// handle_job_stopped runs after a print job was cancelled or ran into an
// error, once the other parts are through with it (the filament hub pulls the
// filament back first, and needs the heat for it).  The stock program does
// this inside its own cancel; a print file only does it at its regular end.
// Heaters and part fan go off, and a homed nozzle is lifted off the part.
// Nothing in here may stop the program, so every failure is only noted.
func (self *S1Print) handle_job_stopped([]interface{}) error {
	self.flow_pending = false
	step := func(what string, do func()) {
		defer func() {
			if err := recover(); err != nil {
				if err == "exit" {
					panic(err)
				}
				logger.Errorf("after a stopped job, %s: %v", what, err)
			}
		}()
		do()
	}
	step("heaters off", func() { self.run("M104 S0") })
	step("bed off", func() { self.run("M140 S0") })
	if self.has("M106") {
		step("part fan off", func() { self.run("M106 S0") })
	}
	step("lift", func() {
		toolhead := MustLookupToolhead(self.printer)
		homed, _ := toolhead.Get_status(self.printer.Get_reactor().Monotonic())["homed_axes"].(string)
		if !strings.Contains(homed, "z") {
			return
		}
		z := toolhead.Get_position()[2]
		if target := math.Min(z+5., self.z_max-1.); target > z+0.1 {
			toolhead.Manual_move([]interface{}{nil, nil, target}, 10.)
		}
	})
	logger.Infof("a print job was stopped: heaters and part fan off")
	return nil
}

func (self *S1Print) handle_pre_cancel([]interface{}) error {
	self.cancelled = true
	return nil
}

func (self *S1Print) Get_status(eventtime float64) map[string]interface{} {
	return map[string]interface{}{
		"stage":           self.stage,
		"message":         self.message,
		"auto_level":      self.auto_level,
		"resonance":       self.resonance,
		"flow":            self.flow,
		"nozzle_diameter": self.nozzle_diameter,
		"material":        self.material,
		"tests":           self.tests(),
	}
}

// tests names the measurements this program and this printer can do, for a
// front end that also works with programs that cannot.
func (self *S1Print) tests() []string {
	out := []string{}
	if gauge, _ := self.printer.Lookup_object("cs1237", nil).(*cs1237); gauge != nil {
		out = append(out, "flow")
	}
	if self.has("SHAPER_CALIBRATE") {
		out = append(out, "vibration")
	}
	return out
}

// ---- small helpers -------------------------------------------------------

// s1_number reads name=<number> from a command line, whatever its case.
// G9111 looks like a G command, so the usual parameter reading does not
// apply to it.
func s1_number(line string, name string, fallback float64) float64 {
	if i := strings.IndexByte(line, ';'); i >= 0 {
		line = line[:i]
	}
	re := regexp.MustCompile(`(?i)(?:^|\s)` + regexp.QuoteMeta(name) + `\s*=\s*(-?[0-9]*\.?[0-9]+)`)
	m := re.FindStringSubmatch(line)
	if m == nil {
		return fallback
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return fallback
	}
	return v
}

var s1_letter_value = map[string]*regexp.Regexp{
	"K": regexp.MustCompile(`(?i)(?:^|\s)K\s*=?\s*(-?[0-9]*\.?[0-9]+)`),
	"S": regexp.MustCompile(`(?i)(?:^|\s)S\s*=?\s*(-?[0-9]*\.?[0-9]+)`),
}

// s1_letter reads a one-letter parameter such as K0.03 or S1 from the part
// of the line behind the command word.
func s1_letter(line string, letter string) (float64, bool) {
	if i := strings.IndexByte(line, ';'); i >= 0 {
		line = line[:i]
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0, false
	}
	m := s1_letter_value[letter].FindStringSubmatch(strings.Join(fields[1:], " "))
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	return v, err == nil
}

func s1_truthy(v interface{}) bool {
	switch t := v.(type) {
	case bool:
		return t
	case int:
		return t != 0
	case float64:
		return t != 0
	}
	return false
}

func (self *S1Print) run(format string, args ...interface{}) {
	self.gcode.Run_script_from_command(fmt.Sprintf(format, args...))
}

func (self *S1Print) has(cmds ...string) bool {
	for _, cmd := range cmds {
		if self.gcode.Gcode_handlers[cmd] == nil {
			return false
		}
	}
	return true
}

func (self *S1Print) say(format string, args ...interface{}) {
	self.stage = fmt.Sprintf(format, args...)
	logger.Infof("print start: %s", self.stage)
	self.gcode.Respond_info("Print start: "+self.stage, false)
}

// wait blocks until the heater is where "how" wants it.  It gives up at once
// when a cancel comes in and reports that with false.
func (self *S1Print) wait(name string, target float64, how int) bool {
	if self.printer.Get_start_args()["debugoutput"] != nil {
		return true
	}
	pheaters := self.printer.Lookup_object("heaters", object.Sentinel{}).(*PrinterHeaters)
	heater := pheaters.Lookup_heater(name)
	toolhead := MustLookupToolhead(self.printer)
	reactor := self.printer.Get_reactor()
	eventtime := reactor.Monotonic()
	since := s1_abort_since(time.Now().UnixNano())
	for !self.printer.Is_shutdown() && !self.cancelled && !s1_abort_requested(since) {
		temp, _ := heater.Get_temp(eventtime)
		if how == s1_wait_cool && temp <= target+s1_cool_margin {
			break
		}
		if how == s1_wait_reach && temp >= target-2. {
			break
		}
		if how == s1_wait_settle && !s1_truthy(heater.Check_busy(eventtime)) {
			break
		}
		toolhead.Get_last_move_time()
		eventtime = reactor.Pause(eventtime + 0.5)
	}
	return !self.cancelled && !s1_abort_requested(since)
}

func (self *S1Print) can_brush() bool {
	return self.start_wipe && self.has("WIPE_ENTER", "WIPE_NOZZLE", "WIPE_EXIT")
}

func (self *S1Print) nozzle_temp() float64 {
	pheaters := self.printer.Lookup_object("heaters", object.Sentinel{}).(*PrinterHeaters)
	temp, _ := pheaters.Lookup_heater("extruder").Get_temp(self.printer.Get_reactor().Monotonic())
	return temp
}

// to_touch_temp brings the nozzle to the touch temperature, with the part
// fan when it has to come down.
func (self *S1Print) to_touch_temp(touch float64) bool {
	self.run("M104 S%.0f", touch)
	if self.nozzle_temp() <= touch+s1_cool_margin {
		return self.wait("extruder", touch, s1_wait_reach)
	}
	self.run("M106 S255")
	ok := self.wait("extruder", touch, s1_wait_cool)
	self.run("M107")
	return ok
}

// brush_and_cool brushes the nozzle at brush temperature (0: as hot as it
// is) and brings it down to the touch temperature, brushing once more at
// the end to take off what came out while it cooled.  The head must know X
// and Y.
func (self *S1Print) brush_and_cool(brush float64, touch float64) bool {
	if brush > 0 {
		self.run("M104 S%.0f", brush)
		if !self.wait("extruder", brush, s1_wait_reach) {
			return false
		}
	}
	self.run("WIPE_ENTER\nWIPE_NOZZLE")
	ok := true
	if touch > 0 && self.nozzle_temp() > touch+s1_cool_margin {
		ok = self.to_touch_temp(touch)
		if ok {
			self.run("WIPE_NOZZLE")
		}
	}
	self.run("WIPE_EXIT")
	return ok
}

// load_bed_map leaves a bed map that is in use alone and otherwise loads
// the saved whole-bed one.
func (self *S1Print) load_bed_map() {
	bed_mesh, _ := self.printer.Lookup_object("bed_mesh", nil).(*BedMesh)
	if bed_mesh == nil || bed_mesh.Get_mesh() != nil {
		return
	}
	if _, ok := bed_mesh.Pmgr.Get_profiles()["default"]; ok {
		self.run("BED_MESH_PROFILE LOAD=default")
		return
	}
	self.gcode.Respond_info("Print start: no saved bed map, printing without one", true)
}

// ---- commands ------------------------------------------------------------

// Cmd_G9111 gets the printer ready for the file that follows:
//
//  1. start the bed, home X and Y
//  2. brush the nozzle hot, cool it to the touch temperature, brush again
//  3. wait for the bed, then find zero by touching the bed (G28 Z)
//  4. measure things that were asked for by web request, load the bed map
//  5. heat to print temperature over the waste chute and brush once more
//
// A cancel ends it at the next wait; the cancel itself then switches
// everything off.
func (self *S1Print) Cmd_G9111(argv interface{}) error {
	gcmd := argv.(*GCodeCommand)
	line := gcmd.Get_commandline()
	bed := s1_number(line, "bedTemp", 0)
	nozzle := s1_number(line, "extruderTemp", 0)
	touch := math.Min(self.touch_temp, nozzle)
	// never brush hotter than the print temperature, never colder than the touch
	brush := math.Max(touch, math.Min(s1_number(line, "wipeTemp", self.wipe_temp), nozzle))

	self.cancelled = false
	self.flow_pending = self.flow != 0
	defer func() {
		self.stage = ""
		self.auto_level, self.resonance, self.flow = 0, 0, 0
	}()

	self.say("homing X and Y")
	if bed > 0 {
		self.run("M140 S%.0f", bed)
	}
	if brush > 0 {
		self.run("M104 S%.0f", brush)
	}
	self.run("G28 X Y")
	if self.cancelled {
		return nil
	}

	if self.can_brush() && nozzle > 0 {
		self.say("brushing the nozzle at %.0f, then cooling to %.0f", brush, touch)
		if !self.brush_and_cool(brush, touch) {
			return nil
		}
	} else if touch > 0 {
		self.say("bringing the nozzle to %.0f", touch)
		if !self.to_touch_temp(touch) {
			return nil
		}
	}

	if bed > 0 {
		self.say("waiting for the bed to reach %.0f", bed)
		if !self.wait("heater_bed", bed, s1_wait_reach) {
			return nil
		}
	}
	self.say("touching the bed to find zero")
	self.run("G28 Z")
	if self.cancelled {
		return nil
	}

	if self.resonance != 0 {
		if self.has("SHAPER_CALIBRATE") {
			self.say("measuring vibrations")
			self.run("SHAPER_CALIBRATE")
		} else {
			self.gcode.Respond_info("Print start: no vibration sensor set up, skipped", true)
		}
	}
	if self.auto_level != 0 && self.has("BED_MESH_CALIBRATE") {
		self.say("measuring the bed")
		self.run("BED_MESH_CALIBRATE")
	} else {
		self.load_bed_map()
	}
	if self.cancelled {
		return nil
	}

	if nozzle > 0 {
		self.say("heating the nozzle to %.0f", nozzle)
		if self.start_park && self.has("TO_THROW_POSITION") {
			self.run("TO_THROW_POSITION")
		}
		self.run("M104 S%.0f", nozzle)
		if !self.wait("extruder", nozzle, s1_wait_settle) {
			return nil
		}
		// With an ACE the file's T command fills the nozzle, and the test
		// comes after that (see handle_nozzle_filled).
		if hub, _ := self.printer.Lookup_object("filament_hub", nil).(*S1Hub); hub == nil || !hub.connected() {
			self.flow_in_print()
		}
		if self.can_brush() {
			self.run("WIPE_ENTER\nWIPE_NOZZLE\nWIPE_EXIT")
		}
	}
	if bed > 0 && !self.wait("heater_bed", bed, s1_wait_settle) {
		return nil
	}
	self.say("ready")
	return nil
}

// Cmd_G9112 is the brush on its own.  It heats nothing: the nozzle is
// brushed as hot as it is and then cooled to the touch temperature.
func (self *S1Print) Cmd_G9112(argv interface{}) error {
	if !self.has("WIPE_ENTER", "WIPE_NOZZLE", "WIPE_EXIT") {
		panic("G9112 needs the macros WIPE_ENTER, WIPE_NOZZLE and WIPE_EXIT")
	}
	self.cancelled = false
	self.brush_and_cool(0, math.Min(self.touch_temp, self.nozzle_temp()))
	return nil
}

// Cmd_M900 takes Marlin's "M900 K0.03" and hands it to pressure advance.
func (self *S1Print) Cmd_M900(argv interface{}) error {
	k, ok := s1_letter(argv.(*GCodeCommand).Get_commandline(), "K")
	if !ok {
		return nil
	}
	if k < 0 {
		panic(fmt.Sprintf("M900: K must be 0 or more, got %g", k))
	}
	self.run("SET_PRESSURE_ADVANCE ADVANCE=%.5f", k)
	return nil
}

func (self *S1Print) Cmd_SNAPSHOT(argv interface{}) error {
	return nil
}

// Cmd_M117 keeps the text for whoever asks; this printer's screen is not
// driven from here.
func (self *S1Print) Cmd_M117(argv interface{}) error {
	fields := strings.Fields(argv.(*GCodeCommand).Get_commandline())
	self.message = ""
	if len(fields) > 1 {
		self.message = strings.Join(fields[1:], " ")
	}
	return nil
}

// Cmd_TOUCH_CHECK proves the nozzle's touch sensor without moving
// anything.  It switches the sensor on the way a touch does, watches the
// line the sensor drives, and says how often that line went high.  The
// sensor answers to a change of force, so a tap on the nozzle with a
// finger must show, and a nozzle left alone must not.  It is meant for the
// first run on a printer: nothing stops the nozzle at the bed when this
// line stays low.
func (self *S1Print) Cmd_TOUCH_CHECK(argv interface{}) error {
	gcmd := argv.(*GCodeCommand)
	seconds := math.Max(1, math.Min(60, s1_number(gcmd.Get_commandline(), "SECONDS", 10)))
	probe, _ := self.printer.Lookup_object("probe", nil).(*PrinterProbe)
	if probe == nil {
		panic("TOUCH_CHECK: this printer has no [probe]")
	}
	line, _ := probe.Mcu_probe.(*ProbeEndstopWrapper)
	if line == nil {
		panic("TOUCH_CHECK: the probe is not read through a pin")
	}
	reactor := self.printer.Get_reactor()
	// as before a touch: sensor on, half a second for it to settle, then a
	// fresh reference reading
	probe.Multi_probe_begin()
	defer probe.Multi_probe_end()
	gauge, _ := self.printer.Lookup_object("cs1237", nil).(*cs1237)
	if gauge != nil {
		gauge.Reset_cs(0)
		reactor.Pause(reactor.Monotonic() + 0.1)
		gauge.Reset_cs(3)
		reactor.Pause(reactor.Monotonic() + 0.2)
		defer gauge.Reset_cs(1)
	}
	gcmd.Respond_info(fmt.Sprintf("Touch check: watching for %.0f seconds, tap the nozzle now", seconds), true)
	touches, looks, high, first := 0, 0, false, false
	now := reactor.Monotonic()
	for end := now + seconds; now < end && !self.printer.Is_shutdown(); now = reactor.Pause(now + 0.02) {
		// time 0: read the line now, not behind the moves that are planned
		is_high := line.Query_endstop(0.) == 1
		if looks == 0 {
			first = is_high
		}
		looks++
		if is_high && !high {
			touches++
			gcmd.Respond_info(fmt.Sprintf("Touch check: the sensor answered after %.1f seconds", seconds-(end-now)), true)
		}
		high = is_high
	}
	// one tap can show twice: once for the press, once for the release
	word := map[bool]string{true: "high", false: "low"}
	text := fmt.Sprintf("Touch check: the sensor answered %d times in %d looks; its line was %s at the start and %s at the end",
		touches, looks, word[first], word[high])
	logger.Infof("%s", text)
	gcmd.Respond_info(text, true)
	return nil
}

// ---- web requests --------------------------------------------------------

func (self *S1Print) handle_auto_level(web_request *WebRequest) (interface{}, error) {
	self.auto_level = web_request.Get_int("S", 0)
	return nil, nil
}

func (self *S1Print) handle_resonance(web_request *WebRequest) (interface{}, error) {
	self.resonance = web_request.Get_int("S", 0)
	return nil, nil
}

func (self *S1Print) handle_flow(web_request *WebRequest) (interface{}, error) {
	self.flow = web_request.Get_int("S", 0)
	return nil, nil
}

func (self *S1Print) handle_set_extru_diameter(web_request *WebRequest) (interface{}, error) {
	diameter := web_request.Get_float("S", 0.)
	self.material = web_request.Get_str("M", "")
	if diameter <= 0 {
		return nil, nil
	}
	self.nozzle_diameter = diameter
	// The limit on how thick a line may be is its own option in this
	// printer's config, so only the reported size changes.
	if extruder, ok := self.printer.Lookup_object("extruder", nil).(*PrinterExtruder); ok && extruder != nil {
		extruder.Nozzle_diameter = diameter
	}
	return nil, nil
}

func (self *S1Print) handle_query_resume(web_request *WebRequest) (interface{}, error) {
	web_request.Send(self.power_offer())
	return nil, nil
}

// The moment the last stop was asked for, in ns; 0 is never.
var s1_abort_stamp int64

func s1_note_abort() { atomic.StoreInt64(&s1_abort_stamp, time.Now().UnixNano()) }

// s1_abort_requested says whether a stop was asked for since the given moment
// (ns): a command that takes long notes its start and asks between its steps.
func s1_abort_requested(since int64) bool { return atomic.LoadInt64(&s1_abort_stamp) > since }

// The moment the script that runs for the web interface began, in ns; 0
// while none runs.  A stop counts for the whole script, also when it came
// before the script reached its measurement (while it homed, say).
var s1_web_script_began int64

func s1_abort_since(fallback int64) int64 {
	if began := atomic.LoadInt64(&s1_web_script_began); began != 0 {
		return began
	}
	return fallback
}

func Load_config_s1_print(config *ConfigWrapper) interface{} {
	return NewS1Print(config)
}

// ---- the chamber light ---------------------------------------------------

// The light hangs on a pin of the Linux board, not on one of the chips, so
// it is switched through /sys/class/gpio.  S1_GPIO_ROOT in the environment
// names another folder, for trying this on a PC.
type S1Led struct {
	printer *Printer
	gpio    int
	root    string
	on      int
}

func NewS1Led(config *ConfigWrapper) *S1Led {
	self := &S1Led{}
	self.printer = config.Get_printer()
	self.gpio = config.Getint("gpio", 117, 0, 0, true)
	self.root = os.Getenv("S1_GPIO_ROOT")
	if self.root == "" {
		self.root = "/sys/class/gpio"
	}
	if raw, err := os.ReadFile(filepath.Join(self.pin_dir(), "value")); err == nil && strings.TrimSpace(string(raw)) == "1" {
		self.on = 1
	}
	gcode := self.printer.Lookup_object("gcode", object.Sentinel{}).(*GCodeDispatch)
	gcode.Register_command("M1011", self.Cmd_M1011, true, "Chamber light: M1011 S1 on, S0 off")
	webhooks := self.printer.Load_object(config, "webhooks", object.Sentinel{}).(*WebHooks)
	webhooks.Register_endpoint("led/set_led", self.handle_set_led)
	return self
}

func (self *S1Led) pin_dir() string {
	return filepath.Join(self.root, fmt.Sprintf("gpio%d", self.gpio))
}

// set switches the light.  The pin is claimed on first use, and its
// direction is only written when it is not an output yet, because writing
// "out" would switch a burning light off for a moment.
func (self *S1Led) set(on int) error {
	dir := self.pin_dir()
	if _, err := os.Stat(dir); err != nil {
		if err := os.WriteFile(filepath.Join(self.root, "export"), []byte(strconv.Itoa(self.gpio)), 0644); err != nil {
			return fmt.Errorf("light: cannot claim pin %d: %v", self.gpio, err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "direction")); err != nil || strings.TrimSpace(string(raw)) != "out" {
		if err := os.WriteFile(filepath.Join(dir, "direction"), []byte("out"), 0644); err != nil {
			return fmt.Errorf("light: cannot make pin %d an output: %v", self.gpio, err)
		}
	}
	value := "0"
	if on != 0 {
		value = "1"
	}
	if err := os.WriteFile(filepath.Join(dir, "value"), []byte(value), 0644); err != nil {
		return fmt.Errorf("light: cannot switch pin %d: %v", self.gpio, err)
	}
	self.on = 0
	if on != 0 {
		self.on = 1
	}
	return nil
}

func (self *S1Led) Cmd_M1011(argv interface{}) error {
	on, ok := s1_letter(argv.(*GCodeCommand).Get_commandline(), "S")
	if !ok {
		on = 1
	}
	if err := self.set(int(on)); err != nil {
		panic(err.Error())
	}
	return nil
}

func (self *S1Led) handle_set_led(web_request *WebRequest) (interface{}, error) {
	if err := self.set(web_request.Get_int("S", 0)); err != nil {
		logger.Error(err)
		return nil, err
	}
	return nil, nil
}

func (self *S1Led) Get_status(eventtime float64) map[string]interface{} {
	return map[string]interface{}{"on": self.on}
}

func Load_config_s1_led(config *ConfigWrapper) interface{} {
	return NewS1Led(config)
}
