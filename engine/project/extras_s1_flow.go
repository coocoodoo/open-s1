package project

import (
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"k3c/common/logger"
	"k3c/common/utils/cast"
	"k3c/common/utils/object"
)

// Flow test: how fast the pressure in the nozzle follows the extruder.
//
//	PA_AUTO_CALIBRATE [EXTRUDERTEMP=<C>] [BEDTEMP=<C>] [CYCLES=<n>]
//
// Melted plastic and the filament above it give way like a spring.  When the
// extruder speeds up, the pressure, and with it what comes out, follows only
// after a while: P(t) goes to its new level as 1 - exp(-t/K).  That K, in
// seconds, is the number pressure advance needs, because pressure advance
// pushes K times the speed ahead.
//
// The gauge in the head that feels the bed also feels this pressure.  So the
// head stands still over the waste chute, pressure advance is off, and the
// extruder changes between a slow and a fast speed.  The gauge is read all
// the time, and the K is looked for with which the steps the extruder really
// made explain the readings best.  Nothing is taken from a table, so nothing
// has to be tuned for a nozzle or a filament.

const (
	flow_period   = 0.004 // seconds between two readings of the gauge
	flow_grid     = 0.001 // seconds between two looks at the extruder
	flow_segment  = 0.353 // seconds at one speed; does not go evenly into flow_period
	flow_cycles   = 18
	flow_skip     = 2   // cycles at the start that are not used: the plastic warms up
	flow_lead     = 0.4 // seconds of readings before the first and after the last step
	flow_ratio    = 6.0 // fast speed over slow speed
	flow_slow     = 1.0 // seconds; the slow part of the pressure's answer (heat in the melt)
	flow_k_min    = 0.003
	flow_k_max    = 0.200
	flow_file     = "/tmp/open-s1-flow.csv"
	flow_filament = math.Pi * 1.75 * 1.75 / 4
)

type flow_result struct {
	K       float64 // seconds
	Delay   float64 // seconds the readings are late
	Quality float64 // how much of the readings the model explains, 0 to 1
	Signal  float64 // height of a pressure step, in counts of the gauge
	Noise   float64 // what the model leaves unexplained, in the same counts
	Up      float64 // K from the area of the rising steps alone
	Down    float64 // and of the falling ones
}

func (r flow_result) String() string {
	return fmt.Sprintf("K=%.4f (rise %.4f, fall %.4f), readings %.1f ms late, step %.0f, noise %.0f, explained %.1f%%",
		r.K, r.Up, r.Down, r.Delay*1000, r.Signal, r.Noise, r.Quality*100)
}

// flow_stored is the filament, in mm, that is pushed in and has not come out
// yet, when it leaves with the time constant tau.  pos is where the extruder
// was every dt seconds.
func flow_stored(pos []float64, dt, tau float64) []float64 {
	out := make([]float64, len(pos))
	keep, half := math.Exp(-dt/tau), math.Exp(-dt/(2*tau))
	have := 0.
	for i := 1; i < len(pos); i++ {
		have = have*keep + (pos[i]-pos[i-1])*half
		out[i] = have
	}
	return out
}

func flow_at(line []float64, dt, t float64) float64 {
	x := t / dt
	i := int(math.Floor(x))
	if i < 0 {
		return line[0]
	}
	if i >= len(line)-1 {
		return line[len(line)-1]
	}
	return line[i] + (line[i+1]-line[i])*(x-float64(i))
}

// flow_solve finds c with a*c = b for a small symmetric system; false when it
// has no single answer.
func flow_solve(a [4][4]float64, b [4]float64) ([4]float64, bool) {
	for i := 0; i < 4; i++ {
		p := i
		for r := i + 1; r < 4; r++ {
			if math.Abs(a[r][i]) > math.Abs(a[p][i]) {
				p = r
			}
		}
		if math.Abs(a[p][i]) < 1e-12 {
			return b, false
		}
		a[i], a[p] = a[p], a[i]
		b[i], b[p] = b[p], b[i]
		for r := 0; r < 4; r++ {
			if r == i {
				continue
			}
			f := a[r][i] / a[i][i]
			for c := i; c < 4; c++ {
				a[r][c] -= f * a[i][c]
			}
			b[r] -= f * b[i]
		}
	}
	for i := 0; i < 4; i++ {
		b[i] /= a[i][i]
	}
	return b, true
}

// flow_analyse works out K.  pos is the extruder's position every flow_grid
// seconds from time 0 on, when and raw are the readings of the gauge, and
// first is the moment the first slow step began.  It touches nothing but its
// arguments, so it can run beside the program.
func flow_analyse(pos, when, raw []float64, first, segment float64, cycles int) (flow_result, error) {
	var res flow_result
	if cycles <= flow_skip+2 {
		return res, errors.New("too few steps to measure from")
	}
	from, to := first+2*segment*flow_skip, first+2*segment*float64(cycles)
	var t, f []float64
	for i, w := range when {
		if w >= from && w <= to {
			t, f = append(t, w), append(f, raw[i])
		}
	}
	if len(t) < 200 {
		return res, fmt.Errorf("the gauge gave only %d readings", len(t))
	}
	mean, middle := 0., (from+to)/2
	for _, v := range f {
		mean += v
	}
	mean /= float64(len(f))
	total := 0.
	for i := range f {
		f[i] -= mean
		total += f[i] * f[i]
	}
	if total == 0 {
		return res, errors.New("the gauge gave the same number all the time")
	}

	slow := flow_stored(pos, flow_grid, flow_slow)
	best, best_tau, best_d := math.Inf(1), 0., 0.
	var best_c [4]float64
	try := func(tau, d float64, y []float64) {
		var a [4][4]float64
		var b [4]float64
		for i, at := range t {
			x := [4]float64{1, at - middle, flow_at(y, flow_grid, at-d), flow_at(slow, flow_grid, at-d)}
			for r := 0; r < 4; r++ {
				for c := r; c < 4; c++ {
					a[r][c] += x[r] * x[c]
				}
				b[r] += x[r] * f[i]
			}
		}
		for r := 1; r < 4; r++ {
			for c := 0; c < r; c++ {
				a[r][c] = a[c][r]
			}
		}
		c, ok := flow_solve(a, b)
		if !ok {
			return
		}
		left := total
		for r := 0; r < 4; r++ {
			left -= c[r] * b[r]
		}
		if left < best {
			best, best_tau, best_d, best_c = left, tau, d, c
		}
	}
	const n = 22
	for i := 0; i < n; i++ {
		tau := flow_k_min / 1.5 * math.Pow(flow_k_max*1.5/(flow_k_min/1.5), float64(i)/(n-1))
		y := flow_stored(pos, flow_grid, tau)
		for d := -0.004; d < 0.0165; d += 0.004 {
			try(tau, d, y)
		}
	}
	if math.IsInf(best, 1) {
		return res, errors.New("the readings do not follow the extruder")
	}
	for wide, late := 0.13, 0.002; wide > 0.002; wide, late = wide/2, late/2 {
		mid_tau, mid_d := best_tau, best_d
		for _, k := range []float64{1 - wide, 1, 1 + wide} {
			y := flow_stored(pos, flow_grid, mid_tau*k)
			for _, d := range []float64{mid_d - late, mid_d, mid_d + late} {
				if d >= -0.006 && d <= 0.020 {
					try(mid_tau*k, d, y)
				}
			}
		}
	}
	res.K, res.Delay = best_tau, best_d
	res.Quality = 1 - best/total
	res.Noise = math.Sqrt(best / float64(len(t)))
	// what the main part of the pressure does between the two speeds
	speed := func(a, b float64) float64 {
		return (flow_at(pos, flow_grid, b) - flow_at(pos, flow_grid, a)) / (b - a)
	}
	edge := segment * 0.1
	low := speed(from+edge, from+segment-edge)
	high := speed(from+segment+edge, from+2*segment-edge)
	res.Signal = math.Abs(best_c[2]) * res.K * (high - low)
	res.Up, res.Down = flow_areas(pos, t, f, from, segment, cycles-flow_skip, res.Delay)
	return res, nil
}

// flow_areas gets K another way, from no model at all: the area between a
// step of the extruder and the pressure that follows it, both scaled to go
// from 0 to 1.  Plastic that thins with speed makes the rising steps look
// shorter and the falling ones longer, so only their mean says something.
func flow_areas(pos, t, f []float64, from, segment float64, cycles int, late float64) (float64, float64) {
	level := func(a, b float64) (float64, bool) {
		sum, n := 0., 0
		for i := flow_index(t, a+late); i < len(t) && t[i] <= b+late; i++ {
			sum += f[i]
			n++
		}
		return sum / math.Max(1, float64(n)), n >= 5
	}
	var up, down []float64
	for k := 1; k < 2*cycles; k++ {
		start := from + float64(k)*segment
		before, ok1 := level(start-0.35*segment, start-0.02)
		after, ok2 := level(start+0.65*segment, start+segment-0.02)
		if !ok1 || !ok2 || before == after {
			continue
		}
		v0 := (flow_at(pos, flow_grid, start-0.02) - flow_at(pos, flow_grid, start-0.35*segment)) / (0.35*segment - 0.02)
		v1 := (flow_at(pos, flow_grid, start+segment-0.02) - flow_at(pos, flow_grid, start+0.65*segment)) / (0.35*segment - 0.02)
		if v0 == v1 {
			continue
		}
		pushed := (flow_at(pos, flow_grid, start+segment) - flow_at(pos, flow_grid, start) - v0*segment) / (v1 - v0)
		followed := 0.
		for i := flow_index(t, start+late); i+1 < len(t) && t[i] < start+segment+late; i++ {
			followed += ((f[i]+f[i+1])/2 - before) / (after - before) * (t[i+1] - t[i])
		}
		if k%2 == 1 {
			up = append(up, pushed-followed)
		} else {
			down = append(down, pushed-followed)
		}
	}
	return flow_median(up), flow_median(down)
}

func flow_index(t []float64, at float64) int {
	lo, hi := 0, len(t)
	for lo < hi {
		mid := (lo + hi) / 2
		if t[mid] < at {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func flow_median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64{}, v...)
	for i := 1; i < len(s); i++ {
		for k := i; k > 0 && s[k] < s[k-1]; k-- {
			s[k], s[k-1] = s[k-1], s[k]
		}
	}
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// check says why a result cannot be used, or nothing.
func (r flow_result) check() string {
	switch {
	case r.Signal < 4*r.Noise || r.Quality < 0.80:
		return "the pressure in the nozzle does not follow the extruder clearly. Is filament loaded, and the nozzle free?"
	case r.K < flow_k_min || r.K > flow_k_max:
		return fmt.Sprintf("%.4f cannot be right", r.K)
	}
	if mean := (r.Up + r.Down) / 2; math.Abs(mean-r.K) > math.Max(0.008, 0.4*r.K) {
		return fmt.Sprintf("two ways to work it out do not agree (%.4f and %.4f)", r.K, mean)
	}
	return ""
}

// flow_times gives each reading its moment.  The chip sends them at an even
// pace and does not say when, and on the way they are held up now and then,
// but never early: the ones that came quickest show the pace.  lost is true
// when some never came, which moves everything after them.
func flow_times(came []float64, pace float64) (when []float64, lost bool) {
	if len(came) < 20 {
		return nil, true
	}
	least := func(a, b int) float64 {
		m := math.Inf(1)
		for i := a; i < b; i++ {
			m = math.Min(m, came[i]-float64(i)*pace)
		}
		return m
	}
	n := len(came)
	start := least(0, n)
	when = make([]float64, n)
	for i := range when {
		when[i] = start + float64(i)*pace
	}
	return when, math.Abs(least(n-n/5, n)-least(0, n/5)) > 0.6*pace
}

// flow_speed is the fast speed of the filament in mm/s: a flow the nozzle
// takes without the filament slipping, and near what a fast print needs.
func flow_speed(nozzle float64) float64 {
	flow := 14.5 // mm3/s
	switch {
	case nozzle <= 0.21:
		flow = 2
	case nozzle <= 0.26:
		flow = 3
	case nozzle <= 0.45:
		flow = 11
	}
	return flow / flow_filament
}

// flow_measure does one measurement where the head stands.  The nozzle must
// be hot and filament in it.
func (self *S1Print) flow_measure(cycles int) (flow_result, error) {
	var none flow_result
	gauge, _ := self.printer.Lookup_object("cs1237", nil).(*cs1237)
	if gauge == nil || gauge.cs_report_cmd == nil {
		return none, errors.New("this printer has no force gauge set up")
	}
	extruder, _ := self.printer.Lookup_object("extruder", nil).(*PrinterExtruder)
	if extruder == nil || extruder.Extruder_stepper == nil {
		return none, errors.New("this printer has no extruder set up")
	}
	stepper := extruder.Extruder_stepper
	toolhead := MustLookupToolhead(self.printer)
	reactor := self.printer.Get_reactor()
	started := time.Now().UnixNano()

	k_before, smooth := cast.ToFloat64(stepper.Pressure_advance), stepper.Pressure_advance_smooth_time
	toolhead.Wait_moves()
	self.run("SET_PRESSURE_ADVANCE ADVANCE=0 SMOOTH_TIME=0")
	defer self.run("SET_PRESSURE_ADVANCE ADVANCE=%.5f SMOOTH_TIME=%.4f", k_before, smooth)

	gauge.enable_cs1237(nil)
	defer gauge.disable_cs1237(nil)
	toolhead.Wait_moves()
	pace := gauge.stream_begin(flow_period)
	streaming := true
	defer func() {
		if streaming {
			gauge.stream_end()
		}
	}()
	reactor.Pause(reactor.Monotonic() + 0.1)
	toolhead.Dwell(flow_lead)

	fast := flow_speed(extruder.Nozzle_diameter)
	pos := toolhead.Get_position()
	first := toolhead.Get_last_move_time()
	for i := 0; i < cycles; i++ {
		if s1_abort_requested(s1_abort_since(started)) {
			toolhead.Manual_move([]interface{}{nil, nil, nil, pos[3] - 1}, fast)
			toolhead.Wait_moves()
			return none, errors.New("The measurement was stopped")
		}
		for _, v := range []float64{fast / flow_ratio, fast} {
			pos[3] += v * flow_segment
			toolhead.Move(append([]float64{}, pos...), v)
		}
	}
	last := toolhead.Get_last_move_time()
	toolhead.Dwell(flow_lead)
	toolhead.Wait_moves()
	reactor.Pause(reactor.Monotonic() + 0.1)
	readings := gauge.stream_end()
	streaming = false

	// where the extruder really was, from the steps that were sent
	begin := first - flow_lead/2
	line := make([]float64, int((last-first+flow_lead)/flow_grid))
	for i := range line {
		line[i] = extruder.Find_past_position(begin + float64(i)*flow_grid)
	}
	came, raw := make([]float64, len(readings)), make([]float64, len(readings))
	for i, r := range readings {
		came[i], raw[i] = gauge.mcu.Estimated_print_time(r.came)-begin, float64(r.raw)
	}
	when, lost := flow_times(came, pace)
	flow_keep(line, when, raw)
	// a pull back takes the pressure off, so that nothing drips on the way
	toolhead.Manual_move([]interface{}{nil, nil, nil, pos[3] - 1}, 25)
	if lost {
		return none, fmt.Errorf("readings of the force gauge got lost on the way (%d came)", len(readings))
	}
	segment := (last - first) / float64(2*cycles)
	res := none
	out := s1_background(self.printer, func() interface{} {
		var err error
		res, err = flow_analyse(line, when, raw, first-begin, segment, cycles)
		return err
	})
	if err, _ := out.(error); err != nil {
		return res, err
	}
	logger.Infof("flow test: %s", res)
	if why := res.check(); why != "" {
		return res, errors.New(why)
	}
	return res, nil
}

// flow_keep leaves the last measurement in a file, to look into when a
// result is in doubt: the extruder every 5 ms, then every reading.
func flow_keep(line, when, raw []float64) {
	var b strings.Builder
	b.WriteString("kind,time,value\n")
	for i := 0; i < len(line); i += 5 {
		fmt.Fprintf(&b, "e,%.3f,%.4f\n", float64(i)*flow_grid, line[i])
	}
	for i := range when {
		fmt.Fprintf(&b, "g,%.4f,%.0f\n", when[i], raw[i])
	}
	if err := os.WriteFile(flow_file, []byte(b.String()), 0644); err != nil {
		logger.Error("flow test: the readings were not kept: ", err)
	}
}

// Cmd_PA_AUTO_CALIBRATE measures the filament in the nozzle over the waste
// chute and puts the result to use.
func (self *S1Print) Cmd_PA_AUTO_CALIBRATE(argv interface{}) error {
	line := argv.(*GCodeCommand).Get_commandline()
	toolhead := MustLookupToolhead(self.printer)
	homed := cast.ToString(toolhead.Get_kinematics().(IKinematics).Get_status(self.printer.Get_reactor().Monotonic())["homed_axes"])
	for _, axis := range []string{"x", "y", "z"} {
		if !strings.Contains(homed, axis) {
			panic("Flow test: home the printer first")
		}
	}
	pheaters := self.printer.Lookup_object("heaters", object.Sentinel{}).(*PrinterHeaters)
	_, now := pheaters.Lookup_heater("extruder").Get_temp(self.printer.Get_reactor().Monotonic())
	temp := s1_number(line, "EXTRUDERTEMP", now)
	if temp < 170 {
		panic("Flow test: say how hot the nozzle has to be, with EXTRUDERTEMP")
	}
	self.cancelled = false
	if self.has("TO_THROW_POSITION") {
		self.run("TO_THROW_POSITION")
	}
	if bed := s1_number(line, "BEDTEMP", 0); bed > 0 {
		self.run("M140 S%.0f", bed)
	}
	self.run("M104 S%.0f", temp)
	if !self.wait("extruder", temp, s1_wait_settle) {
		panic("Flow test: stopped")
	}
	cycles := int(math.Max(6, math.Min(40, s1_number(line, "CYCLES", flow_cycles))))
	if err := self.flow_run(cycles); err != nil {
		panic("Flow test: " + err.Error())
	}
	return nil
}

// flow_run measures over the waste chute, gets rid of what came out, and
// puts the result to use.
func (self *S1Print) flow_run(cycles int) error {
	res, err := self.flow_measure(cycles)
	if self.printer.Is_shutdown() {
		return errors.New("the printer has stopped")
	}
	// The string that hangs on the nozzle has to be stiff to be shaken off.
	if self.has("M106", "MOVE_TO_PRE_SWEEP_POSITION", "MOVE_TO_SWEEP_POSITION") {
		self.run("M106 S255\nG4 P3000\nM106 S0\nG90\nMOVE_TO_PRE_SWEEP_POSITION\nMOVE_TO_SWEEP_POSITION")
	}
	if self.can_brush() {
		self.run("G90\nWIPE_ENTER\nWIPE_NOZZLE\nWIPE_EXIT")
	}
	if err != nil {
		return err
	}
	k := math.Round(res.K*1e4) / 1e4
	self.run("SET_PRESSURE_ADVANCE ADVANCE=%.4f", k)
	self.gcode.Respond_info(fmt.Sprintf("Flow test: pressure advance %.4f is measured and in use. %s", k, res), true)
	return nil
}

// flow_in_print is the test at the start of a print, when it was asked for.
// The head stands over the waste chute, and the nozzle is hot and full.  A
// test that fails is no reason to stop a print: it goes on with the value
// it has.
func (self *S1Print) flow_in_print() {
	if !self.flow_pending {
		return
	}
	self.flow_pending = false
	defer func() {
		if r := recover(); r != nil {
			if r == "exit" || self.printer.Is_shutdown() {
				panic(r)
			}
			self.gcode.Respond_info(fmt.Sprintf("Flow test: not measured, the print goes on with the value it has (%v)", r), true)
		}
	}()
	self.say("measuring the flow")
	if err := self.flow_run(flow_cycles); err != nil {
		panic(err)
	}
}
