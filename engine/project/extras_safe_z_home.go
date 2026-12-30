/*
# Perform Z Homing at specific XY coordinates.
#
# Copyright (C) 2019 Florian Heilmann <Florian.Heilmann@gmx.net>
# Copyright (C) 2026 Open S1 contributors (homing order, acceleration, bed
#   height limit and the HOME_Y / HOME_XY commands of the Kobra S1)
#
# This file may be distributed under the terms of the GNU GPLv3 license.
*/
package project

import (
	"fmt"
	"k3c/common/logger"
	"k3c/common/utils/object"
	"k3c/common/utils/reflects"
	//"k3c/common/value"

	"strings"
	//"reflect"
	//"strings"
)

type SafeZHoming struct {
	Printer              *Printer
	Home_x_pos           float64
	Home_y_pos           float64
	Custom_Home_x_re_pos float64
	Custom_Home_y_re_pos float64
	Z_hop                float64
	Z_hop_speed          float64
	Max_z                float64
	Speed                float64
	Move_to_previous     bool
	Home_accel           float64
	Z_homed_pos          float64
	Pre_home_retract     float64
	Axes_map             []string
	Tmc_home_mode        int
	Platform_z           float64
	Last_z               *LastZKeeper
	Gcode                *GCodeDispatch
	Prev_G28             func(interface{}) error
	Prev_L28             func(interface{}) error
}

func NewSafeZHoming(config *ConfigWrapper) *SafeZHoming {
	self := SafeZHoming{}
	self.Printer = config.Get_printer()
	pos := config.Getfloatlist("home_xy_position", nil, ",", 2, true)
	self.Home_x_pos = pos[0]
	self.Home_y_pos = pos[1]
	self.Z_hop = config.Getfloat("z_hop", 0.0, 0, 0, 0.0, 0, true)
	self.Z_hop_speed = config.Getfloat("z_hop_speed", 15., 0, 0, 0.0, 0, true)
	zconfig := config.Getsection("stepper_z")
	self.Max_z = zconfig.Getfloat("position_max", 0, 0, 0, 0, 0, false)
	self.Speed = config.Getfloat("speed", 120.0, 0, 0, 0.0, 0, true)
	self.Move_to_previous = config.Getboolean("move_to_previous", false, false)
	// The Kobra S1 homes gently: a short step away from the end stops, a
	// low acceleration for the whole command, and Y before X.
	self.Home_accel = config.Getfloat("home_accel", 1000.0, 0, 0, 0.0, 0, true)
	self.Z_homed_pos = config.Getfloat("z_homed_pos", 10.0, 0, 0, 0, 0, true)
	self.Pre_home_retract = config.Getfloat("pre_home_retract", 2.0, 0, 0, 0, 0, true)
	self.Tmc_home_mode = config.Getint("tmc_home_mode", 0, 0, 1, true)
	self.Axes_map = []string{"X", "Y"}
	if list, ok := config.Getlist("axes_map", nil, ",", 0, true).([]interface{}); ok && len(list) > 0 {
		self.Axes_map = self.Axes_map[:0]
		for _, item := range list {
			self.Axes_map = append(self.Axes_map, strings.ToUpper(strings.TrimSpace(fmt.Sprint(item))))
		}
	}
	if len(self.Axes_map) != 2 || self.Axes_map[0] == self.Axes_map[1] ||
		(self.Axes_map[0] != "X" && self.Axes_map[0] != "Y") ||
		(self.Axes_map[1] != "X" && self.Axes_map[1] != "Y") {
		panic("Option 'axes_map' in section 'safe_z_home' must name x and y, in the order they are homed")
	}
	self.Platform_z = config.Getsection("printer").Getfloat("platform_z_size", 250.0, 0, 0, 0, 0, true)
	self.Last_z = NewLastZKeeper(self.Printer)
	self.Printer.Load_object(config, "homing", object.Sentinel{})
	self.Gcode = MustLookupGcode(self.Printer)
	Prev_G28 := self.Gcode.Register_command("G28", nil, false, "")
	self.Prev_G28 = Prev_G28.(func(interface{}) error)

	self.Gcode.Register_command("G28", self.Cmd_G28, false, "")
	self.Gcode.Register_command("H28", self.Cmd_H28, false, "")
	self.Gcode.Register_command("HOME_Y", self.Cmd_HOME_Y, false, "Home Y (and X), then step away from the end stop")
	self.Gcode.Register_command("HOME_XY", self.Cmd_HOME_XY, false, "Home X and Y, then step away from the end stops")

	if config.Has_section("homing_override") {
		panic("homing_override and safe_z_homing cannot be used simultaneously")
	}
	return &self
}

func (self *SafeZHoming) homed(toolhead *Toolhead, axis string) bool {
	curtime := self.Printer.Get_reactor().Monotonic()
	kin_status := toolhead.Get_kinematics().(IKinematics).Get_status(curtime)
	return strings.Contains(kin_status["homed_axes"].(string), axis)
}

// hop_before_homing moves the bed away from the nozzle by z_hop before the
// head travels.  It never asks for more than the bed has left: without a
// homed Z the last recorded height stands in for the real one.
func (self *SafeZHoming) hop_before_homing(toolhead *Toolhead) {
	pos := toolhead.Get_position()
	if self.homed(toolhead, "z") {
		target := self.Platform_z
		if self.Platform_z-self.Z_hop > pos[2] {
			target = pos[2] + self.Z_hop
		}
		toolhead.Manual_move([]interface{}{nil, nil, target}, self.Z_hop_speed)
		return
	}
	last := read_last_z()
	dist := self.Z_hop
	target := last + dist
	if target > self.Platform_z {
		logger.Infof("z too high, set to max_z: last %.3f hop %.3f", last, self.Z_hop)
		target = self.Platform_z
		dist = target - last
	}
	if target < 0 {
		target = 0
		dist = -last
	}
	if dist*self.Z_hop > 0 {
		pos[2] = 0
		toolhead.Set_position(pos, []int{2})
		toolhead.Manual_move([]interface{}{nil, nil, dist}, self.Z_hop_speed)
		toolhead.Wait_moves()
		if self.Printer.Is_shutdown() {
			panic("Homing failed due to printer shutdown")
		}
	}
	// Z now counts as known at the remembered height, as it does in the
	// stock program, until a real Z home replaces it.
	pos = toolhead.Get_position()
	pos[2] = target
	toolhead.Set_position(pos, []int{2})
	self.Last_z.Note(target)
}

func (self *SafeZHoming) Cmd_G28(cmd interface{}) error {

	gcmd := cmd.(*GCodeCommand)
	toolhead := MustLookupToolhead(self.Printer)
	// Determine which axes we need to home
	need_x := gcmd.Has("X")
	need_y := gcmd.Has("Y")
	need_z := gcmd.Has("Z")

	if !need_x && !need_y && !need_z {
		need_x, need_y, need_z = true, true, true
	}
	// X and Y are always homed as a pair, and a Z home brings them along
	// when either is unknown: Z is homed at a fixed spot of the bed.
	if need_x || need_y {
		need_x, need_y = true, true
	} else if !self.homed(toolhead, "x") || !self.homed(toolhead, "y") {
		need_x, need_y = true, true
	}
	toolhead.Wait_moves()
	if self.Printer.Is_shutdown() {
		panic("Homing failed due to printer shutdown")
	}
	// Home with a low acceleration, and put the normal one back afterwards
	// whatever happens; on panic, disable motors so invented pre-home
	// coordinates are not left marked homed.
	saved_accel := toolhead.Max_accel
	defer func() {
		toolhead.Max_accel = saved_accel
		if r := recover(); r != nil {
			if se, ok := self.Printer.Lookup_object("stepper_enable", nil).(*PrinterStepperEnable); ok && se != nil {
				func() {
					defer func() { recover() }()
					se.Motor_off()
				}()
			}
			if self.Printer.Is_shutdown() {
				panic("Homing failed due to printer shutdown")
			}
			panic(r)
		}
	}()
	if need_x {
		// Step away from the end stops, so neither is already pressed
		pos := toolhead.Get_position()
		pos[0], pos[1] = 0, 0
		toolhead.Set_position(pos, []int{0, 1})
		toolhead.Manual_move([]interface{}{self.Pre_home_retract, self.Pre_home_retract, nil}, self.Speed)
		toolhead.Wait_moves()
		if self.Printer.Is_shutdown() {
			panic("Homing failed due to printer shutdown")
		}
	}
	toolhead.Max_accel = self.Home_accel
	// Perform Z Hop if necessary
	if self.Z_hop != 0.0 {
		self.hop_before_homing(toolhead)
		if self.Printer.Is_shutdown() {
			panic("Homing failed due to printer shutdown")
		}
	}
	// Home X and Y one at a time, in the configured order
	if need_x {
		for i, axis := range self.Axes_map {
			g28_gcmd := self.Gcode.Create_gcode_command("G28", "G28", map[string]string{axis: "0"})
			self.Prev_G28(g28_gcmd)
			if self.Printer.Is_shutdown() {
				panic("Homing failed due to printer shutdown")
			}
			if i == 0 && self.Tmc_home_mode == 1 {
				if axis == "Y" {
					toolhead.Manual_move([]interface{}{nil, 10.0, nil}, 120.0)
				} else {
					toolhead.Manual_move([]interface{}{10.0, nil, nil}, 120.0)
				}
			}
			toolhead.Wait_moves()
			if self.Printer.Is_shutdown() {
				panic("Homing failed due to printer shutdown")
			}
		}
	}
	// Home Z axis if necessary
	if need_z {
		// Throw an error if X or Y are not homed
		if !self.homed(toolhead, "x") || !self.homed(toolhead, "y") {
			panic("Must home X and Y axes first")
		}
		// Move to safe XY homing position
		prevpos := toolhead.Get_position()
		home_x_pos, home_y_pos := self.Home_x_pos, self.Home_y_pos
		toolhead.Manual_move([]interface{}{home_x_pos, home_y_pos}, self.Speed)
		// Come to rest before the nozzle goes down to touch
		toolhead.Wait_moves()
		if self.Printer.Is_shutdown() {
			panic("Homing failed due to printer shutdown")
		}
		toolhead.Dwell(Z_HOME_SETTLE_TIME)
		// Home Z
		g28_gcmd := self.Gcode.Create_gcode_command("G28", "G28", map[string]string{"Z": "0"})
		self.Prev_G28(g28_gcmd)
		if self.Printer.Is_shutdown() {
			panic("Homing failed due to printer shutdown")
		}
		// Leave the nozzle clear of the bed
		if self.Z_hop != 0.0 {
			toolhead.Manual_move([]interface{}{nil, nil, self.Z_homed_pos}, self.Z_hop_speed)
		}
		// Move XY back to previous positions
		if self.Move_to_previous {
			aa := []interface{}{}
			for _, v := range prevpos[:2] {
				aa = append(aa, v)
			}
			toolhead.Manual_move(aa, self.Speed)
		}
	}
	toolhead.Wait_moves()
	if self.Printer.Is_shutdown() {
		panic("Homing failed due to printer shutdown")
	}
	return nil
}

// HOME_Y and HOME_XY are what the touchscreen program of the Kobra S1 sends.
func (self *SafeZHoming) Cmd_HOME_Y(cmd interface{}) error {
	self.Gcode.Run_script_from_command("G28 Y\nG91\nG1 F2000 Y15\nM400\nG90")
	return nil
}

func (self *SafeZHoming) Cmd_HOME_XY(cmd interface{}) error {
	self.Gcode.Run_script_from_command("G28 X Y\nG91\nG1 F7200 X15 Y15\nM400\nG90")
	return nil
}

func (self *SafeZHoming) Cmd_H28(cmd interface{}) error {
	gcmd := cmd.(*GCodeCommand)
	toolhead := MustLookupToolhead(self.Printer)
	// Perform Z Hop if necessary
	if self.Z_hop != 0.0 {
		// Check if Z axis is homed and its last known position
		curtime := self.Printer.Get_reactor().Monotonic()
		kin_status := toolhead.Get_kinematics().(IKinematics).Get_status(curtime)
		pos := toolhead.Get_position()

		if strings.Index(kin_status["homed_axes"].(string), "z") == -1 {
			pos[2] = 0
			toolhead.Set_position(pos, []int{2})
			toolhead.Manual_move([]interface{}{nil, nil, self.Z_hop}, self.Z_hop_speed)
			if reflects.Hasattr(toolhead.Get_kinematics(), "Note_z_not_homed") {
				toolhead.Get_kinematics().(IKinematics).Note_z_not_homed()
			}
		} else if pos[2] < self.Z_hop {
			// If the Z axis is homed, and below z_hop, lift it to z_hop
			toolhead.Manual_move([]interface{}{nil, nil, self.Z_hop}, self.Z_hop_speed)
		}
	}
	// Determine which axes we need to home
	need_x := gcmd.Has("X")
	need_y := gcmd.Has("Y")
	need_z := gcmd.Has("Z")

	if !need_x && !need_y && !need_z {
		need_x, need_y, need_z = true, true, true
	}
	curtime := self.Printer.Get_reactor().Monotonic()
	kin_status := toolhead.Get_kinematics().(IKinematics).Get_status(curtime)
	// Home XY axes if necessary
	new_params := map[string]string{}
	if need_x && strings.Index(kin_status["homed_axes"].(string), "x") == -1 {
		new_params["X"] = "0"
	}
	if need_y && strings.Index(kin_status["homed_axes"].(string), "y") == -1 {
		new_params["Y"] = "0"
	}

	if len(new_params) > 0 {
		g28_gcmd := self.Gcode.Create_gcode_command("G28", "G28", new_params)
		self.Prev_G28(g28_gcmd)
	}
	// Home Z axis if necessary
	if need_z && strings.Index(kin_status["homed_axes"].(string), "z") == -1 {
		kin_status = toolhead.Get_kinematics().(IKinematics).Get_status(curtime)
		// Throw an error if X or Y are not homed
		if strings.Index(kin_status["homed_axes"].(string), "x") == -1 ||
			strings.Index(kin_status["homed_axes"].(string), "y") == -1 {
			panic("Must home X and Y axes first")
		}
		// Move to safe XY homing position
		prevpos := toolhead.Get_position()
		home_x_pos, home_y_pos := self.Home_x_pos, self.Home_y_pos
		toolhead.Manual_move([]interface{}{home_x_pos, home_y_pos}, self.Speed)
		// Home Z
		g28_gcmd := self.Gcode.Create_gcode_command("G28", "G28", map[string]string{"Z": "0"})
		self.Prev_G28(g28_gcmd)
		// Perform Z Hop again for pressure-based probes
		if self.Z_hop != 0.0 {
			toolhead.Manual_move([]interface{}{nil, nil, self.Z_hop}, self.Z_hop_speed)
		}
		// Move XY back to previous positions
		if self.Move_to_previous {
			aa := []interface{}{}
			for _, v := range prevpos[:2] {
				aa = append(aa, v)
			}
			toolhead.Manual_move(aa, self.Speed)
		}
	}
	return nil
}
func Load_config_safe_z_home(config *ConfigWrapper) interface{} {
	return NewSafeZHoming(config)
}
