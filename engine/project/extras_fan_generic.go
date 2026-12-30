// Support fans that are controlled by gcode
//
// Copyright (C) 2016-2020  Kevin O"Connor <kevin@koconnor.net>
//
// This file may be distributed under the terms of the GNU GPLv3 license.
package project

import (
	"fmt"
	"k3c/common/utils/object"
	"strconv"
	"strings"
)

const (
	cmd_SET_FAN_SPEED_help = "Sets the speed of a fan"
)

type PrinterFanGeneric struct {
	printer  *Printer
	fan      *Fan
	fan_name string
	// pwm_table holds pairs "asked speed, power to send", both 0..1 and
	// rising.  The Kobra S1's stock config has one for its box fan, whose
	// air flow is far from linear in the power sent.  Empty: no mapping.
	pwm_table []float64
	// speed is the speed that was asked for, before the table.
	speed float64
}

func NewPrinterFanGeneric(config *ConfigWrapper) *PrinterFanGeneric {
	var self = PrinterFanGeneric{}
	self.printer = config.Get_printer()
	self.fan = NewFan(config, 0.)
	fan_name := strings.Split(config.Get_name(), " ")
	self.fan_name = fan_name[len(fan_name)-1]
	table, _ := config.Get("pwm_table", "", true).(string)
	self.pwm_table = parse_pwm_table(config.Get_name(), table)

	var gcode = self.printer.Lookup_object("gcode", object.Sentinel{})
	gcode.(*GCodeDispatch).Register_mux_command("SET_FAN_SPEED", "FAN",
		self.fan_name,
		self.cmd_SET_FAN_SPEED,
		cmd_SET_FAN_SPEED_help)
	return &self
}

// parse_pwm_table reads "x0,y0,x1,y1,..." and refuses a table that is not
// made of pairs within 0..1 with rising x.
func parse_pwm_table(section, text string) []float64 {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	table := []float64{}
	for _, part := range strings.Split(text, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		v, err := strconv.ParseFloat(part, 64)
		if err != nil || v < 0. || v > 1. {
			panic(fmt.Sprintf("Option 'pwm_table' in section '%s' must hold numbers from 0 to 1", section))
		}
		table = append(table, v)
	}
	if len(table) < 4 || len(table)%2 != 0 {
		panic(fmt.Sprintf("Option 'pwm_table' in section '%s' must hold at least two pairs", section))
	}
	for i := 2; i < len(table); i += 2 {
		if table[i] <= table[i-2] {
			panic(fmt.Sprintf("Option 'pwm_table' in section '%s' must have rising speeds", section))
		}
	}
	return table
}

// get_pwm maps an asked speed to the power to send, by straight lines
// between the pairs of the table.
func (self *PrinterFanGeneric) get_pwm(speed float64) float64 {
	t := self.pwm_table
	if len(t) < 4 {
		return speed
	}
	if speed <= t[0] {
		return t[1]
	}
	for i := 2; i < len(t); i += 2 {
		if speed <= t[i] {
			x0, y0, x1, y1 := t[i-2], t[i-1], t[i], t[i+1]
			return y0 + (y1-y0)*(speed-x0)/(x1-x0)
		}
	}
	return t[len(t)-1]
}

func (self *PrinterFanGeneric) Get_status(eventtime float64) map[string]interface{} {
	res := map[string]interface{}{}
	for k, v := range self.fan.Get_status(eventtime) {
		res[k] = v
	}
	if len(self.pwm_table) > 0 {
		res["pwm"] = res["speed"]
		res["speed"] = self.speed
	}
	return res
}

func (self *PrinterFanGeneric) cmd_SET_FAN_SPEED(argv interface{}) error {
	gcmd := argv.(*GCodeCommand)
	var speed = gcmd.Get_float("SPEED", 0., nil, nil, nil, nil)
	if speed < 0. {
		speed = 0.
	} else if speed > 1. {
		speed = 1.
	}
	self.speed = speed
	self.fan.Set_speed_from_command(self.get_pwm(speed))
	return nil
}

func Load_config_prefix(config *ConfigWrapper) *PrinterFanGeneric {
	return NewPrinterFanGeneric(config)
}

// Load_config_fan_generic is the entry the module table uses for every
// "[fan_generic <name>]" section.
func Load_config_fan_generic(config *ConfigWrapper) interface{} {
	return NewPrinterFanGeneric(config)
}
