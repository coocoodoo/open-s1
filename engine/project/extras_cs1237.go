package project

import (
	"fmt"
	"k3c/common/constants"
	"k3c/common/logger"
	"k3c/common/utils/cast"
	"k3c/common/utils/maths"
	"k3c/common/utils/object"
	"k3c/project/chelper"
	"sync"
)

type cs1237 struct {
	dout_pin             interface{}
	sclk_pin             interface{}
	level_pin            interface{}
	register             int
	sensitivity          int
	mcu                  *MCU
	oid                  int
	trdispatch           interface{}
	trsyncs              []*MCU_trsync
	reset_cs_cmd         *CommandWrapper
	enable_cs_cmd        *CommandWrapper
	cs_report_cmd        *CommandWrapper
	query_cs_diff        *CommandWrapper
	cs_calibration_phase *CommandWrapper
	cs_calibration_val   *CommandWrapper
	checkself_cs1237     *CommandWrapper
	printer              *Printer
	adc_value            int64
	raw_value            int64
	sensor_state         int64
	checkself_flag       int64
	report               bool
	query_comple         *ReactorCompletion
	enable_count         int
	// set while a touch move runs that nobody switched the gauge on for
	forced_on bool
	// watch for the first step toward the bed of a touch move
	drip_timer   *ReactorTimer
	drip_polls   int
	drip_old_pos int
	// every reading of the flow test, with the moment it came in
	stream_lock sync.Mutex
	streaming   bool
	stream      []cs1237_reading
}

type cs1237_reading struct {
	came float64 // the host's clock
	raw  int64   // a single reading, not an average
}

// stream_begin has the chip send a reading every so many seconds.  It says
// how far apart they are on the clock the moves are planned with.
func (c *cs1237) stream_begin(period float64) float64 {
	c.stream_lock.Lock()
	c.stream, c.streaming = make([]cs1237_reading, 0, 6000), true
	c.stream_lock.Unlock()
	ticks := c.mcu.Seconds_to_clock(period)
	c.cs_report_cmd.Send([]int64{int64(c.oid), 1, ticks, 0, 0}, 0, 0)
	now := c.mcu.Print_time_to_clock(c.mcu.Estimated_print_time(c.printer.Get_reactor().Monotonic()))
	return (c.mcu.Clock_to_print_time(now+10000*ticks) - c.mcu.Clock_to_print_time(now)) / 10000
}

func (c *cs1237) stream_end() []cs1237_reading {
	c.cs1237_check_stop(0)
	c.stream_lock.Lock()
	defer c.stream_lock.Unlock()
	out := c.stream
	c.stream, c.streaming = nil, false
	return out
}

func NewCs1237(config *ConfigWrapper) *cs1237 {
	c := &cs1237{}
	c.register = config.Getint("register", object.Sentinel{}, 0, 0, true)
	c.sensitivity = config.Getint("sensitivity", object.Sentinel{}, 0, 0, true)
	ppins := MustLookupPins(config.Get_printer())
	dout_pin := cast.ToString(config.Get("dout_pin", object.Sentinel{}, true))
	dout_pin_params := ppins.Lookup_pin(dout_pin, true, true, nil)
	c.dout_pin = dout_pin_params["pin"]

	sclk_pin := cast.ToString(config.Get("sclk_pin", object.Sentinel{}, true))
	sclk_pin_params := ppins.Lookup_pin(sclk_pin, true, true, nil)
	c.sclk_pin = sclk_pin_params["pin"]

	level_pin := cast.ToString(config.Get("level_pin", object.Sentinel{}, true))
	level_pin_params := ppins.Lookup_pin(level_pin, true, true, nil)
	c.level_pin = level_pin_params["pin"]

	c.mcu = sclk_pin_params["chip"].(*MCU)
	c.trdispatch = chelper.Trdispatch_alloc()
	c.trsyncs = []*MCU_trsync{NewMCU_trsync(c.mcu, c.trdispatch)}
	c.printer = config.Get_printer()
	c.mcu.Register_config_callback(c.Build_config)
	c.printer.Register_event_handler("homing:multi_probe_begin", c.enable_cs1237)
	c.printer.Register_event_handler("homing:multi_probe_end", c.disable_cs1237)
	c.printer.Register_event_handler("homing:homing_move_begin", c.homing_move_begin)
	c.printer.Register_event_handler("homing:homing_move_end", c.homing_move_end)
	c.drip_timer = c.printer.Get_reactor().Register_timer(c.check_drip_handler, constants.NEVER)

	return c
}

func (c *cs1237) Build_config() {
	c.oid = c.mcu.Create_oid()
	c.mcu.Add_config_cmd(fmt.Sprintf("config_cs1237 oid=%d level_pin=%s dout_pin=%s sclk_pin=%s register=%d sensitivity=%d",
		c.oid, c.level_pin, c.dout_pin, c.sclk_pin, c.register, c.sensitivity), false, false)
	c.reset_cs_cmd, _ = c.mcu.Lookup_command("reset_cs1237 oid=%c count=%c", c.trsyncs[0].Get_command_queue())
	c.cs_report_cmd, _ = c.mcu.Lookup_command("start_cs1237_report oid=%c enable=%c ticks=%i print_state=%c sensitivity=%i", c.trsyncs[0].Get_command_queue())
	c.enable_cs_cmd, _ = c.mcu.Lookup_command("enable_cs1237 oid=%c state=%c", c.trsyncs[0].Get_command_queue())

	c.mcu.Register_response(c.cs1237_query_handle, "cs1237_state", c.oid)

	c.query_cs_diff, _ = c.mcu.Lookup_command("query_cs1237_diff oid=%c", c.trsyncs[0].Get_command_queue())
	c.mcu.Register_response(c.cs1237_diff_handle, "cs1237_diff", c.oid)

	c.cs_calibration_phase, _ = c.mcu.Lookup_command("cs1237_calibration_phase oid=%c cali_state=%c speed_state=%c", c.trsyncs[0].Get_command_queue())
	c.cs_calibration_val, _ = c.mcu.Lookup_command("cs1237_calibration_DataProcess oid=%c", c.trsyncs[0].Get_command_queue())
	c.mcu.Register_response(c.cs1237_calibration_DataProcess_handle, "cs1237_calibration_Val", c.oid)
}

func (c *cs1237) cs1237_check_start(check_period float64, check_type int64,
	sensitivity int64, delay_send_time float64) {
	tick := c.mcu.Seconds_to_clock(check_period)
	delay_t := c.mcu.Seconds_to_clock(delay_send_time)
	c.cs_report_cmd.Send([]int64{int64(c.oid), int64(1), int64(tick),
		int64(check_type), int64(sensitivity)}, delay_t, 0)
}

func (c *cs1237) cs1237_check_stop(check_type int64) {
	c.cs_report_cmd.Send([]int64{int64(c.oid), int64(0), int64(0),
		int64(check_type), int64(0)}, 0, 0)
}

func (c *cs1237) cs1237_query_handle(params map[string]interface{}) error {
	c.adc_value = maths.Int64_conversion(params["adc"].(int64))
	c.raw_value = maths.Int64_conversion(params["raw"].(int64))
	c.sensor_state = params["state"].(int64)
	c.stream_lock.Lock()
	if c.streaming {
		c.stream = append(c.stream, cs1237_reading{chelper.CdoubleTofloat64(params["#receive_time"]), c.raw_value})
		c.stream_lock.Unlock()
		return nil
	}
	c.stream_lock.Unlock()
	logger.Debug("params ", params, c.raw_value, c.adc_value)
	return nil
}

func (c *cs1237) cs1237_diff() (int64, int64, error) {
	defer func() {
		c.query_comple = nil
	}()
	if c.query_comple == nil {
		c.query_comple = c.printer.Get_reactor().Completion()
	}
	c.query_cs_diff.Send([]int64{int64(c.oid)}, 0, 0)
	timeout := c.printer.Get_reactor().Monotonic() + 2
	params := c.query_comple.Wait(timeout, nil)
	if params != nil {
		_params := params.(map[string]interface{})
		return _params["diff"].(int64), _params["raw"].(int64), nil
	} else {
		logger.Debug("cs1237_query response timeout")
		return -1, -1, fmt.Errorf("cs1237_query response timeout")
	}

	return 0, 0, nil
}

func (c *cs1237) cs1237_calibration(calibration_state int64, speed_state int64) {
	c.cs_calibration_phase.Send([]int64{int64(c.oid), calibration_state, speed_state}, 0, 0)
}

func (c *cs1237) cs1237_calibration_DataProcess_handle(params map[string]interface{}) error {
	if params["BlockPreVal"] == nil {
		params["BlockPreVal"] = 0
	}
	if params["TargetVal"] == nil {
		params["TargetVal"] = 0
	}
	if params["RealVal"] == nil {
		params["RealVal"] = 0
	}

	params["BlockPreVal"] = maths.Int64_conversion(params["BlockPreVal"].(int64))
	params["TargetVal"] = maths.Int64_conversion(params["TargetVal"].(int64))
	params["RealVal"] = maths.Int64_conversion(params["RealVal"].(int64))
	tc := c.query_comple
	if (tc) != nil {
		c.printer.Get_reactor().Async_complete(tc, params)
	}
	return nil
}

func (c *cs1237) cs1237_calibration_Val() (int64, int64, int64) {
	defer func() {
		c.query_comple = nil
	}()
	if c.query_comple == nil {
		c.query_comple = c.printer.Get_reactor().Completion()
	}
	c.cs_calibration_val.Send([]int64{int64(c.oid)}, 0, 0)
	timeout := c.printer.Get_reactor().Monotonic() + 2
	params := c.query_comple.Wait(timeout, nil)
	if params != nil {
		_params := params.(map[string]interface{})
		return _params["BlockPreVal"].(int64), _params["TargetVal"].(int64), _params["RealVal"].(int64)
	} else {
		logger.Error("cs1237_calibration_Val response timeout")
		return -1, -1, -1
	}

	return 0, 0, 0
}

func (c *cs1237) cs1237_diff_handle(params map[string]interface{}) error {
	params["raw"] = maths.Int64_conversion(params["raw"].(int64))
	tc := c.query_comple
	if (tc) != nil {
		c.printer.Get_reactor().Async_complete(tc, params)
	}
	return nil
}

func (c *cs1237) Get_status(eventtime float64) map[string]interface{} {
	resp := make(map[string]interface{})
	if !c.report {
		return resp
	}
	resp["adc"] = c.adc_value
	resp["raw"] = c.raw_value
	resp["state"] = c.sensor_state

	return resp
}

// Reset_cs tells the chip to take a fresh reference reading.  The stock
// program sends 0 when a touch move begins, 3 once the nozzle is on its way
// down and 1 when the move has ended; a negative number stands for 3.
func (c *cs1237) Reset_cs(num int) {
	if c.reset_cs_cmd == nil {
		return
	}
	count := num
	if num < 0 {
		count = 3
	}
	c.reset_cs_cmd.Send([]int64{int64(c.oid), int64(count)}, 0, 0)
}

// Force_disable switches the gauge off whatever the count says.  It is for
// the way out of a failed Z home, where the "end" that pairs with a "begin"
// never comes.
func (c *cs1237) Force_disable() {
	c.enable_count = 0
	c.forced_on = false
	if c.enable_cs_cmd != nil {
		c.enable_cs_cmd.Send([]int64{int64(c.oid), int64(0)}, 0, 0)
	}
}

// is_touch_move reports whether a homing move ends on the nozzle touch.
func (c *cs1237) is_touch_move(argv []interface{}) bool {
	if len(argv) == 0 {
		return false
	}
	hmove, ok := argv[0].(*HomingMove)
	if !ok {
		return false
	}
	for _, l := range hmove.Endstops {
		if name, _ := l.Back().Value.(string); name == "z" || name == "probe" {
			return true
		}
	}
	return false
}

func (c *cs1237) z_step_position() int {
	toolhead := c.printer.Lookup_object("toolhead", object.Sentinel{}).(*Toolhead)
	steppers := toolhead.Get_kinematics().(IKinematics).Get_steppers()
	if len(steppers) < 3 {
		return 0
	}
	stepper := steppers[2].(*MCU_stepper)
	print_time := stepper.Get_mcu().Estimated_print_time(c.printer.Get_reactor().Monotonic())
	return stepper.Get_past_mcu_position(print_time)
}

func (c *cs1237) homing_move_begin(argv []interface{}) error {
	if !c.is_touch_move(argv) {
		return nil
	}
	toolhead := c.printer.Lookup_object("toolhead", object.Sentinel{}).(*Toolhead)
	toolhead.Wait_moves()
	// The chip only raises the touch line while the gauge is on.  Every
	// known way into a touch move switches it on first; if one ever does
	// not, switch it on here rather than drive the nozzle into the bed.
	if c.enable_cs_cmd != nil && c.enable_count <= 0 {
		logger.Warn("cs1237: a touch move began with the strain gauge off, switching it on")
		c.enable_count = 0
		c.forced_on = true
		c.enable_cs_cmd.Send([]int64{int64(c.oid), int64(1)}, 0, 0)
		toolhead.Dwell(0.5)
	}
	c.Reset_cs(0)
	c.drip_polls = 2
	c.drip_old_pos = c.z_step_position()
	c.printer.Get_reactor().Update_timer(c.drip_timer, constants.NOW)
	return nil
}

func (c *cs1237) check_drip_handler(eventtime float64) float64 {
	cur := c.z_step_position()
	if c.drip_old_pos > cur {
		logger.Debug("cs1237 drip detected, reset cs")
		c.Reset_cs(3)
		return constants.NEVER
	}
	c.drip_polls--
	if c.drip_polls <= 0 {
		logger.Debug("cs1237 drip detected timeout,reset cs")
		c.Reset_cs(3)
		return constants.NEVER
	}
	c.drip_old_pos = cur
	return eventtime + 0.05
}

func (c *cs1237) homing_move_end(argv []interface{}) error {
	if !c.is_touch_move(argv) {
		return nil
	}
	c.printer.Get_reactor().Update_timer(c.drip_timer, constants.NEVER)
	c.Reset_cs(1)
	if c.forced_on {
		c.forced_on = false
		if c.enable_cs_cmd != nil && c.enable_count <= 0 {
			c.enable_cs_cmd.Send([]int64{int64(c.oid), int64(0)}, 0, 0)
		}
	}
	return nil
}

func (c *cs1237) enable_cs1237(argv []interface{}) error {
	gcode := MustLookupGcode(c.printer)
	if c.enable_cs_cmd != nil {
		if c.enable_count < 0 {
			// an "end" without its "begin" must not leave the gauge off
			c.enable_count = 0
		}
		if c.enable_count == 0 && !c.forced_on {
			c.enable_cs_cmd.Send([]int64{int64(c.oid), int64(1)}, 0, 0)
		}
		c.forced_on = false
		c.enable_count++
	}
	gcode.Run_script_from_command("G4 P500")
	return nil
}

func (c *cs1237) disable_cs1237(argv []interface{}) error {
	if c.enable_cs_cmd != nil {
		if c.enable_count <= 0 {
			// nothing to end: keep the count at zero
			c.enable_count = 0
			return nil
		}
		c.enable_count--
		if c.enable_count == 0 {
			c.enable_cs_cmd.Send([]int64{int64(c.oid), int64(0)}, 0, 0)
		}
	}
	return nil
}

func (c *cs1237) Stats(eventtime float64) (bool, string) {
	return true, fmt.Sprintf("cs1237:adc_value=%d raw_value=%d sensor_state=%d", c.adc_value, c.raw_value, c.sensor_state)
}

func Load_config_cs1237(config *ConfigWrapper) interface{} {
	return NewCs1237(config)
}
