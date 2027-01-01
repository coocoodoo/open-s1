package project

import (
	"k3c/common/logger"
	"k3c/common/utils/object"
)

type FilamentTracker struct {
	printer          *Printer
	reactor          IReactor
	gcode            *GCodeDispatch
	detect_adc       *MCU_adc
	encoder_adc      *MCU_adc
	block_pin_state  SigalStatus
	break_pin_state  SigalStatus
	filament_present int
	safe_unwind_len  float64
	length_per_pulse float64
	signal_type      string
	trackerStatus    *FilamentTrackerStatus
	lastPosMap       map[string]float64
	callback         func(float64, int)
	errorCount       int
}

type FilamentTrackerStatus struct {
	Detection_length     float64 `json:"detection_length"`
	Filament_present     int     `json:"filament_present"`
	Encoder_pulse        int     `json:"encoder_pulse"`
	Encoder_signal_state int     `json:"encoder_signal_state"`
}

type SigalStatus struct {
	raw_adc_value    float64
	filteredAdcValue float64
	event_time       float64
}

var (
	// The published values (a report every 5 ms, each from 31 samples 1 ms apart) kept the
	// main chip sampling these two pins without a pause.  On the real printer the answers of
	// the motor drivers, read by the same chip bit by bit, were then lost in about three of
	// four tries and no motor could be switched on.  Proven on the printer 2026-12-29: with
	// these values 720 of 720 driver reads work.
	ADC_REPORT_TIME   = 0.015
	ADC_SAMPLE_TIME   = 0.001
	ADC_SAMPLE_COUNT  = 3
	ADC_REFER_VOLTAGE = 0.70
	ADC_LOW_VOLTAGE   = 0.30
	ADC_ERROR_LOW     = 0.45
	ADC_ERROR_HIGH    = 0.55
	ADC_ERROR_COUNT   = 200
)

func NewFilamentTracker(config *ConfigWrapper) *FilamentTracker {
	self := new(FilamentTracker)
	self.printer = config.Get_printer()
	self.reactor = self.printer.Get_reactor()
	gcode := self.printer.Lookup_object("gcode", object.Sentinel{})
	self.gcode = gcode.(*GCodeDispatch)

	self.trackerStatus = new(FilamentTrackerStatus)

	self.trackerStatus.Filament_present = 0
	self.trackerStatus.Encoder_pulse = 0
	self.trackerStatus.Encoder_signal_state = 0
	self.trackerStatus.Detection_length = -1.0

	self.lastPosMap = make(map[string]float64)

	self.block_pin_state.event_time = 0
	self.block_pin_state.raw_adc_value = 0
	self.block_pin_state.filteredAdcValue = 0

	self.break_pin_state.event_time = 0
	self.break_pin_state.raw_adc_value = 0
	self.break_pin_state.filteredAdcValue = 0

	// The Kobra S1's stock config names these two pins tracker_detect_pin
	// and tracker_encoder_pin; the names of the published code are still
	// read.  A config that names neither gets a tracker without pins.
	break_pin := tracker_pin_option(config, "tracker_detect_pin", "tracker_break_pin")
	block_pin := tracker_pin_option(config, "tracker_encoder_pin", "tracker_block_pin")
	self.safe_unwind_len = config.Getfloat("safe_unwind_len", 100.0, 0, 0, 0, 0, true)
	self.length_per_pulse = config.Getfloat("length_per_pulse", 0.0, 0, 0, 0, 0, true)
	self.signal_type = config.Get("signal_type", "gpio", true).(string)
	if break_pin == "" || block_pin == "" {
		return self
	}

	if self.signal_type == "adc" {
		ppins := self.printer.Lookup_object("pins", object.Sentinel{})
		self.detect_adc = ppins.(*PrinterPins).Setup_pin("adc", break_pin).(*MCU_adc)
		self.detect_adc.Setup_adc_callback(ADC_REPORT_TIME, self._break_button_adc_handler)
		self.detect_adc.Setup_minmax(ADC_SAMPLE_TIME, ADC_SAMPLE_COUNT, 0, 1, 0)
		self.encoder_adc = ppins.(*PrinterPins).Setup_pin("adc", block_pin).(*MCU_adc)
		self.encoder_adc.Setup_adc_callback(ADC_REPORT_TIME, self._block_button_adc_handler)
		self.encoder_adc.Setup_minmax(ADC_SAMPLE_TIME, ADC_SAMPLE_COUNT, 0, 1, 0)
	} else if self.signal_type == "gpio" {
		buttons := self.printer.Load_object(config, "buttons", object.Sentinel{})
		buttons.(*PrinterButtons).Register_buttons([]string{break_pin, block_pin}, self._break_button_io_handler)
	}

	return self
}

// tracker_pin_option returns the first of the named options that is set.
func tracker_pin_option(config *ConfigWrapper, names ...string) string {
	for _, name := range names {
		if v, ok := config.Get(name, "", true).(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func (self *FilamentTracker) _note_filament_present(is_filament_present int) {

	if is_filament_present == self.trackerStatus.Filament_present {
		return
	}
	self.trackerStatus.Filament_present = is_filament_present
	logger.Infof("filament tracker: filament present %d (detect reading %.3f, encoder reading %.3f)",
		is_filament_present, self.break_pin_state.raw_adc_value, self.block_pin_state.raw_adc_value)
	if self.callback != nil {
		self.callback(self.reactor.Monotonic(), is_filament_present)
	}

}

// Is_filament_present
func (self *FilamentTracker) Is_filament_present() bool {
	return self.trackerStatus.Filament_present == 1
}

// The detect pin alone says whether filament is in the feed path: a high
// reading means present, a low one means empty, and a reading in between
// keeps the last answer.  (The published code asked both pins and took a low
// detect pin for filament; on the Kobra S1 an empty path reads about 0.04
// on the detect pin and 0.94 on the encoder pin, so every print stopped
// with "unknown filament in tracker".)
func (self *FilamentTracker) _break_button_adc_handler(read_time, read_value float64) {
	self.break_pin_state.raw_adc_value = read_value
	self.break_pin_state.event_time = read_time
	// A reading that stays in the middle means a broken sensor or wire.
	if read_value > ADC_ERROR_LOW && read_value < ADC_ERROR_HIGH {
		self.errorCount++
	} else {
		self.errorCount = 0
	}
	if read_value > ADC_REFER_VOLTAGE {
		self._note_filament_present(1)
	} else if read_value < ADC_LOW_VOLTAGE {
		self._note_filament_present(0)
	}
}

// The encoder pin is a wheel turned by the filament: each change from low
// to high is one pulse.
func (self *FilamentTracker) _block_button_adc_handler(read_time, read_value float64) {
	self.block_pin_state.raw_adc_value = read_value
	self.block_pin_state.event_time = read_time
	level := self.trackerStatus.Encoder_signal_state
	if read_value > ADC_REFER_VOLTAGE {
		level = 1
	} else if read_value < ADC_LOW_VOLTAGE {
		level = 0
	}
	if level == self.trackerStatus.Encoder_signal_state {
		return
	}
	self.trackerStatus.Encoder_signal_state = level
	if level == 1 {
		self.trackerStatus.Encoder_pulse++
		self.trackerStatus.Detection_length = float64(self.trackerStatus.Encoder_pulse) * self.length_per_pulse
		if self.trackerStatus.Encoder_pulse%20 == 0 {
			logger.Debug("filament tracker encoder pulse:", self.trackerStatus.Encoder_pulse)
		}
	}
}

// Is_tracker_error reports a detect reading stuck in the middle for about
// three seconds.
func (self *FilamentTracker) Is_tracker_error() bool {
	return self.signal_type == "adc" && self.errorCount > ADC_ERROR_COUNT
}

func (self *FilamentTracker) Register_callback(callback func(float64, int)) {
	self.callback = callback
}

func (self *FilamentTracker) _break_button_io_handler(eventtime float64, state int) {
	current_state := 0
	if state == 0 {
		current_state = 0
	} else {
		current_state = 1
	}
	if self.filament_present != current_state {
		logger.Debug("filament state gpio:", state)
		self.filament_present = current_state
		if self.callback != nil {
			self.callback(eventtime, current_state)
		}
	}
}

func (self *FilamentTracker) Get_safe_unwind_len() int {
	return int(self.safe_unwind_len)
}
func (self *FilamentTracker) Get_detection_length() float64 {
	return self.trackerStatus.Detection_length
}

// wheel_length is what went past the wheel, in mm.  A config that does not
// say how much one pulse is gets the value the printer's own config has.
func (self *FilamentTracker) wheel_length() float64 {
	per := self.length_per_pulse
	if per <= 0 {
		per = 1.865
	}
	return float64(self.trackerStatus.Encoder_pulse) * per
}

func (self *FilamentTracker) StartPosRecord(label string) {
	self.lastPosMap[label] = self.trackerStatus.Detection_length
}

func (self *FilamentTracker) GetPosRecord(label string) float64 {
	return self.trackerStatus.Detection_length - self.lastPosMap[label]
}

func (self *FilamentTracker) Get_status(eventtime float64) map[string]interface{} {
	return map[string]interface{}{
		"detection_length":     self.trackerStatus.Detection_length,
		"filament_present":     self.trackerStatus.Filament_present,
		"encoder_pulse":        self.trackerStatus.Encoder_pulse,
		"encoder_signal_state": self.trackerStatus.Encoder_signal_state,
		// The two raw readings (0..1), so a wrong threshold can be seen from outside.
		"detect_adc":  self.break_pin_state.raw_adc_value,
		"encoder_adc": self.block_pin_state.raw_adc_value,
	}
}

func Load_config_filament_tracker(config *ConfigWrapper) interface{} {
	return NewFilamentTracker(config)
}
