package project

import (
	"errors"
	"fmt"
	"k3c/common/constants"
	"k3c/common/value"
	"k3c/project/chelper"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

// ---- Minimal in-process Klipper protocol fake MCU for TMC UART tests ----

const testTMCIdentifyJSON = `{
  "commands": {"tmcuart_send oid=%c write=%*s read=%c": 1},
  "responses": {"tmcuart_response oid=%c read=%*s": 2},
  "version": "test",
  "build_versions": "test"
}`

func testCRC16(buf []byte) uint16 {
	var crc uint16 = 0xFFFF
	for _, data := range buf {
		data ^= byte(crc & 0xFF)
		data ^= (data & 0x0F) << 4
		crc = ((uint16(data) << 8) | (crc >> 8)) ^ (uint16(data) >> 4) ^ (uint16(data) << 3)
	}
	return crc
}

func testDecInt(buf []byte, pos int) (int64, int) {
	c := buf[pos]
	pos++
	v := int64(c & 0x7F)
	if (c & 0x60) == 0x60 {
		v |= -0x20
	}
	for (c & 0x80) != 0 {
		c = buf[pos]
		pos++
		v = (v << 7) | int64(c&0x7F)
	}
	return v, pos
}

func testEncInt(v int64, out *[]byte) {
	if v >= 0xC000000 || v < -0x4000000 {
		*out = append(*out, byte(((v>>28)&0x7F)|0x80))
	}
	if v >= 0x180000 || v < -0x80000 {
		*out = append(*out, byte(((v>>21)&0x7F)|0x80))
	}
	if v >= 0x3000 || v < -0x1000 {
		*out = append(*out, byte(((v>>14)&0x7F)|0x80))
	}
	if v >= 0x60 || v < -0x20 {
		*out = append(*out, byte(((v>>7)&0x7F)|0x80))
	}
	*out = append(*out, byte(v&0x7F))
}

func testWrapBlock(seq byte, payload []byte) []byte {
	blk := make([]byte, 0, len(payload)+5)
	blk = append(blk, byte(len(payload)+5), seq)
	blk = append(blk, payload...)
	crc := testCRC16(blk)
	blk = append(blk, byte(crc>>8), byte(crc&0xFF), 0x7E)
	return blk
}

func testTMCUnbits(data []byte) []byte {
	// Unpack 10-bit UART frames (start=0, 8 data bits LSB-first, stop=1)
	nBytes := (len(data) * 8) / 10
	out := make([]byte, nBytes)
	for i := 0; i < nBytes; i++ {
		var b byte
		bitBase := i*10 + 1
		for k := 0; k < 8; k++ {
			bitIdx := bitBase + k
			if (data[bitIdx/8]>>uint(bitIdx%8))&1 != 0 {
				b |= 1 << uint(k)
			}
		}
		out[i] = b
	}
	return out
}

func testEncodeTMCReply(bb *MCU_TMC_uart_bitbang, reg, val int64) []byte {
	enc := bb._encode_write(0x05, 0xFF, reg, val)
	out := make([]byte, len(enc))
	for i, b := range enc {
		out[i] = byte(b)
	}
	return out
}

// runWithFakeTMCUart wires a real MCU_TMC_uart + CommandQueryWrapper + SerialReader
// over an in-process Unix socketpair to a deterministic fake TMC2209 handler,
// running testFn inside an EPollReactor callback.
func runWithFakeTMCUart(
	t *testing.T,
	handler func(bb *MCU_TMC_uart_bitbang, oid int64, write []byte, readLen int64) []byte,
	testFn func(u *MCU_TMC_uart),
) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	reactor := NewEPollReactor(false)
	sr := NewSerialReader(reactor, "test ")
	mp := NewMessageParser("test ")
	mp.Process_identify([]byte(testTMCIdentifyJSON), false)
	sr.Msgparser = mp
	sr.Serialqueue = chelper.Serialqueue_alloc(uintptr(fds[0]), 'n', 0)
	go sr.bg_thread()

	bb := &MCU_TMC_uart_bitbang{
		oid:   0,
		mutex: NewReactorMutex(reactor, false),
		tmcuart_send_cmd: NewCommandQueryWrapper(
			sr,
			"tmcuart_send oid=%c write=%*s read=%c",
			"tmcuart_response oid=%c read=%*s",
			0,
			sr.Get_default_command_queue(),
			true,
			nil,
		),
	}
	printer := &Printer{
		Start_args:     map[string]interface{}{},
		reactor:        reactor,
		event_handlers: map[string][]func([]interface{}) error{},
		objects:        map[string]interface{}{},
	}
	u := &MCU_TMC_uart{
		printer: printer,
		name:    "stepper_x",
		name_to_reg: map[string]int64{
			"GCONF":     0x00,
			"IFCNT":     0x02,
			"SLAVECONF": 0x03,
			"CHOPCONF":  0x6C,
		},
		ifcnt:    value.None,
		addr:     3,
		mcu_uart: bb,
		mutex:    bb.mutex,
	}

	// Fake MCU loop serving Klipper framed tmcuart_send -> tmcuart_response
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		buf := make([]byte, 0, 256)
		tmp := make([]byte, 256)
		// serialqueue_alloc initializes sq->send_seq = 1 -> 0x11 on the wire
		var expectedSeq byte = 0x11
		for {
			n, rerr := syscall.Read(fds[1], tmp)
			if rerr != nil || n <= 0 {
				return
			}
			buf = append(buf, tmp[:n]...)
			for len(buf) >= 5 {
				blen := int(buf[0])
				if blen < 5 || blen > 64 {
					buf = buf[1:]
					continue
				}
				if len(buf) < blen {
					break
				}
				blk := buf[:blen]
				crc := testCRC16(blk[:blen-3])
				if blk[blen-1] != 0x7E || blk[blen-3] != byte(crc>>8) || blk[blen-2] != byte(crc&0xFF) {
					buf = buf[1:]
					continue
				}
				buf = buf[blen:]
				if blk[1] != expectedSeq {
					_, _ = syscall.Write(fds[1], testWrapBlock(expectedSeq, nil))
					continue
				}
				expectedSeq = ((blk[1] + 1) & 0x0F) | 0x10
				payload := blk[2 : blen-3]
				pos := 0
				for pos < len(payload) {
					var mid, oid, readLen int64
					mid, pos = testDecInt(payload, pos)
					if mid != 1 {
						break
					}
					oid, pos = testDecInt(payload, pos)
					wlen := int(payload[pos])
					pos++
					wbytes := append([]byte(nil), payload[pos:pos+wlen]...)
					pos += wlen
					readLen, pos = testDecInt(payload, pos)

					reply := handler(bb, oid, wbytes, readLen)
					resp := make([]byte, 0, len(reply)+4)
					testEncInt(2, &resp)
					testEncInt(oid, &resp)
					resp = append(resp, byte(len(reply)))
					resp = append(resp, reply...)
					_, _ = syscall.Write(fds[1], testWrapBlock(expectedSeq, resp))
				}
				// Trailing empty ACK block (len == MESSAGE_MIN) wakes serialqueue notify_queue
				// (see chelper/serialqueue.c wake_seq = rseq - 1 - (len > MESSAGE_MIN ? 1 : 0))
				_, _ = syscall.Write(fds[1], testWrapBlock(expectedSeq, nil))
			}
		}
	}()

	var testErr error
	reactor.Register_timer(func(float64) float64 {
		testErr = errors.New("fake TMC UART test timed out after 5s")
		reactor.End()
		return constants.NEVER
	}, reactor.Monotonic()+5.0)
	reactor.Register_callback(func(interface{}) interface{} {
		defer func() {
			if r := recover(); r != nil {
				testErr = fmt.Errorf("unexpected panic in test callback: %v", r)
			}
			reactor.End()
		}()
		testFn(u)
		return nil
	}, constants.NOW)
	_ = reactor.Run()

	sr.Disconnect()
	_ = syscall.Shutdown(fds[1], syscall.SHUT_RDWR)
	_ = syscall.Close(fds[0])
	<-peerDone
	_ = syscall.Close(fds[1])

	if testErr != nil {
		t.Fatal(testErr)
	}
}

// ---- Test 1: Bug U2 - Get_register unlocks mutex on panic ----

func TestTMCUartGetRegisterUnlocksMutexOnPanic(t *testing.T) {
	u := &MCU_TMC_uart{
		printer:     &Printer{Start_args: map[string]interface{}{}},
		name:        "stepper_x",
		name_to_reg: map[string]int64{"IFCNT": 0x02},
		mutex:       NewReactorMutex(nil, false),
		// nil tmcuart_send_cmd forces a panic inside reg_read
		mcu_uart: &MCU_TMC_uart_bitbang{tmcuart_send_cmd: nil},
	}

	var recovered interface{}
	func() {
		defer func() {
			recovered = recover()
		}()
		_, _ = u.Get_register("IFCNT")
	}()

	if recovered == nil {
		t.Fatal("expected Get_register to panic when tmcuart_send_cmd is nil")
	}
	if u.mutex.Test() {
		t.Fatal("Get_register leaked self.mutex locked after panic (Bug U2)")
	}
	// Confirm the mutex can be cleanly acquired and released afterwards
	u.mutex.Lock()
	u.mutex.Unlock()
}

// ---- Test 2: Bug U1 & Fault F - Set_register transient IFCNT recovery and 5-failure panic ----

func TestTMCUartSetRegisterRecoversAfterTransientIFCNTFailure(t *testing.T) {
	var (
		ifcnt          int64 = 10
		ifcntReads     int
		writtenReg     int64
		writtenVal     int64
		writeCount     int
		corruptPreRead = 5 // fail all 5 retries of attempt 0's pre-write IFCNT read
	)

	handler := func(bb *MCU_TMC_uart_bitbang, oid int64, write []byte, readLen int64) []byte {
		msg := testTMCUnbits(write)
		if len(msg) >= 8 && (msg[2]&0x80) != 0 {
			writtenReg = int64(msg[2] & 0x7F)
			writtenVal = (int64(msg[3]) << 24) | (int64(msg[4]) << 16) | (int64(msg[5]) << 8) | int64(msg[6])
			ifcnt = (ifcnt + 1) & 0xFF
			writeCount++
			return nil
		}
		reg := int64(msg[2] & 0x7F)
		if reg == 0x02 {
			ifcntReads++
			if ifcntReads <= corruptPreRead {
				return []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
			}
			return testEncodeTMCReply(bb, 0x02, ifcnt)
		}
		return testEncodeTMCReply(bb, reg, 0)
	}

	runWithFakeTMCUart(t, handler, func(u *MCU_TMC_uart) {
		// 1) Pre-write IFCNT read fails on attempt 0; attempt 1 must re-read IFCNT cleanly and succeed
		if err := u.Set_register("CHOPCONF", 0x34010053, nil); err != nil {
			t.Fatalf("Set_register failed after transient pre-write IFCNT failure: %v", err)
		}
		if writeCount != 1 {
			t.Fatalf("expected 1 write (not writing on failed pre-read), got %d", writeCount)
		}
		if writtenReg != 0x6C || writtenVal != 0x34010053 {
			t.Fatalf("unexpected write reg=0x%x val=0x%x", writtenReg, writtenVal)
		}
		if u.ifcnt != int64(11) {
			t.Fatalf("u.ifcnt = %v, want 11 (must not be poisoned to -1)", u.ifcnt)
		}
		if u.mutex.Test() {
			t.Fatal("mutex still locked after Set_register")
		}
	})
}

func TestTMCUartSetRegisterPanicsWithStringAndResetsIFCNTAfterFiveFailures(t *testing.T) {
	handler := func(bb *MCU_TMC_uart_bitbang, oid int64, write []byte, readLen int64) []byte {
		if readLen > 0 {
			return []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
		}
		return nil
	}

	runWithFakeTMCUart(t, handler, func(u *MCU_TMC_uart) {
		u.ifcnt = int64(7)
		var recovered interface{}
		func() {
			defer func() {
				recovered = recover()
			}()
			_ = u.Set_register("CHOPCONF", 0x34010053, nil)
		}()

		msg, ok := recovered.(string)
		if !ok {
			t.Fatalf("expected string panic after 5 failures, got %T (%v)", recovered, recovered)
		}
		if !strings.Contains(msg, "Unable to write tmc uart 'stepper_x' register CHOPCONF") {
			t.Fatalf("unexpected panic message: %q", msg)
		}
		if !value.IsNone(u.ifcnt) {
			t.Fatalf("expected u.ifcnt to be reset to value.None after failure, got %v", u.ifcnt)
		}
		if u.mutex.Test() {
			t.Fatal("mutex still locked after Set_register panic")
		}
	})
}

// ---- Test 3 & 4: Bugs U5 & U4 - _init_registers order and _do_enable toff handling ----

type recordingTMC struct {
	fields    *FieldHelper
	writes    []string
	written   map[string]int64
	failOnReg string
}

func (r *recordingTMC) Get_fields() *FieldHelper {
	return r.fields
}

func (r *recordingTMC) Get_register(reg string) (int64, error) {
	return 0, nil
}

func (r *recordingTMC) Set_register(reg string, val int64, _ *float64) error {
	r.writes = append(r.writes, reg)
	if r.written == nil {
		r.written = map[string]int64{}
	}
	if r.failOnReg != "" && reg == r.failOnReg {
		panic(fmt.Sprintf("Unable to write tmc uart 'stepper_x' register %s", reg))
	}
	r.written[reg] = val
	return nil
}

func testTMCFieldHelper() *FieldHelper {
	allFields := map[string]map[string]int64{
		"GCONF":      {"pdn_disable": 1 << 6, "mstep_reg_select": 1 << 7},
		"SLAVECONF":  {"senddelay": 0x0F << 8},
		"CHOPCONF":   {"toff": 0x0F, "mres": 0x0F << 24},
		"IHOLD_IRUN": {"ihold": 0x1F, "irun": 0x1F << 8},
		"PWMCONF":    {"pwm_ofs": 0xFF},
		"SGTHRS":     {"sgthrs": 0xFF},
		"TPOWERDOWN": {"tpowerdown": 0xFF},
		"TPWMTHRS":   {"tpwmthrs": 0xFFFFF},
		"DRV_STATUS": {"ot": 1 << 1, "cs_actual": 0x1F << 16},
	}
	regs := map[string]interface{}{
		"GCONF":      int64(0xC0),
		"SLAVECONF":  int64(0x200),
		"CHOPCONF":   int64(0x34010050), // toff=0
		"IHOLD_IRUN": int64(0x00080505),
		"PWMCONF":    int64(0xC80D0E24),
		"SGTHRS":     int64(0),
		"TPOWERDOWN": int64(20),
		"TPWMTHRS":   int64(0),
	}
	return NewFieldHelper(allFields, nil, nil, &regs)
}

func TestTMCInitRegistersWritesGCONFAndSLAVECONFFirst(t *testing.T) {
	want := []string{
		"GCONF",
		"SLAVECONF",
		"CHOPCONF",
		"IHOLD_IRUN",
		"PWMCONF",
		"SGTHRS",
		"TPOWERDOWN",
		"TPWMTHRS",
	}
	for iter := 0; iter < 20; iter++ {
		fh := testTMCFieldHelper()
		rec := &recordingTMC{fields: fh}
		h := &TMCCommandHelper{
			fields:  fh,
			mcu_tmc: rec,
		}
		h._init_registers(nil)
		if !reflect.DeepEqual(rec.writes, want) {
			t.Fatalf("iter %d: _init_registers write order = %v, want %v", iter, rec.writes, want)
		}
	}
}

func TestTMCDoEnableRestoresToffAndRevertsOnFailure(t *testing.T) {
	// Success path: restores self.toff (3), not hardcoded 1
	t.Run("restores_configured_toff", func(t *testing.T) {
		reactor := NewEPollReactor(false)
		printer := &Printer{
			Start_args:     map[string]interface{}{},
			reactor:        reactor,
			state_message:  message_ready,
			event_handlers: map[string][]func([]interface{}) error{},
			objects:        map[string]interface{}{},
		}
		fh := testTMCFieldHelper()
		rec := &recordingTMC{fields: fh}
		echeck := &TMCErrorCheck{
			printer:             printer,
			stepper_name:        "stepper_x",
			mcu_tmc:             rec,
			fields:              fh,
			drv_status_reg_info: []interface{}{0, "DRV_STATUS", int64(0), int64(0), int64(0)},
		}
		moff := 0
		h := &TMCCommandHelper{
			printer:          printer,
			stepper_name:     "stepper_x",
			name:             "stepper_x",
			mcu_tmc:          rec,
			echeck_helper:    echeck,
			fields:           fh,
			toff:             int64(3),
			mcu_phase_offset: &moff,
		}

		h._do_enable(nil)

		if printer.Is_shutdown() {
			t.Fatalf("unexpected shutdown during _do_enable: %s", printer.state_message)
		}
		gotToff := fh.Get_field("toff", nil, nil)
		if gotToff != 3 {
			t.Fatalf("toff after _do_enable = %d, want 3", gotToff)
		}
		if gotChipToff := rec.written["CHOPCONF"] & 0x0F; gotChipToff != 3 {
			t.Fatalf("CHOPCONF written with toff = %d, want 3 (Bug U4)", gotChipToff)
		}
	})

	// Failure path: reverts toff=0 and invokes printer shutdown cleanly
	t.Run("reverts_toff_and_shuts_down_on_failure", func(t *testing.T) {
		reactor := NewEPollReactor(false)
		printer := &Printer{
			Start_args:     map[string]interface{}{},
			reactor:        reactor,
			state_message:  message_ready,
			event_handlers: map[string][]func([]interface{}) error{},
			objects:        map[string]interface{}{},
		}
		shutdownEvents := 0
		printer.Register_event_handler("project:shutdown", func([]interface{}) error {
			shutdownEvents++
			return nil
		})
		fh := testTMCFieldHelper()
		rec := &recordingTMC{fields: fh, failOnReg: "CHOPCONF"}
		echeck := &TMCErrorCheck{
			printer:             printer,
			stepper_name:        "stepper_x",
			mcu_tmc:             rec,
			fields:              fh,
			drv_status_reg_info: []interface{}{0, "DRV_STATUS", int64(0), int64(0), int64(0)},
		}
		moff := 0
		h := &TMCCommandHelper{
			printer:          printer,
			stepper_name:     "stepper_x",
			name:             "stepper_x",
			mcu_tmc:          rec,
			echeck_helper:    echeck,
			fields:           fh,
			toff:             int64(3),
			mcu_phase_offset: &moff,
		}

		h._do_enable(nil)

		if !printer.Is_shutdown() {
			t.Fatal("expected printer to enter shutdown state on _do_enable failure")
		}
		if shutdownEvents != 1 {
			t.Fatalf("expected project:shutdown handler to run once, ran %d times", shutdownEvents)
		}
		if gotToff := fh.Get_field("toff", nil, nil); gotToff != 0 {
			t.Fatalf("toff after failed _do_enable = %d, want 0 (reverted)", gotToff)
		}
	})
}

// ---- Test 5: Fault F - Printer.Invoke_shutdown handles error, string, float64 ----

func TestPrinterInvokeShutdownHandlesAnyMessageType(t *testing.T) {
	cases := []struct {
		name       string
		msg        interface{}
		wantSubstr string
	}{
		{"error", errors.New("tmc write error"), "tmc write error"},
		{"string", "tmc write string", "tmc write string"},
		{"float64", float64(42.5), "42.5"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			printer := &Printer{
				Start_args:     map[string]interface{}{},
				reactor:        NewEPollReactor(false),
				state_message:  message_ready,
				event_handlers: map[string][]func([]interface{}) error{},
				objects:        map[string]interface{}{},
			}
			shutdownRan := 0
			printer.Register_event_handler("project:shutdown", func([]interface{}) error {
				shutdownRan++
				return nil
			})

			printer.Invoke_shutdown(tc.msg)

			if !printer.Is_shutdown() {
				t.Fatal("Is_shutdown() must be true after Invoke_shutdown")
			}
			if shutdownRan != 1 {
				t.Fatalf("project:shutdown handler ran %d times, want 1", shutdownRan)
			}
			msg, cat := printer.get_state_message()
			if cat != "shutdown" {
				t.Fatalf("get_state_message() category = %q, want \"shutdown\"", cat)
			}
			if !strings.Contains(msg, tc.wantSubstr) {
				t.Fatalf("state_message %q does not contain %q", msg, tc.wantSubstr)
			}
		})
	}

	// Guard: even if state_message were somehow still message_ready, in_shutdown_state wins
	t.Run("shutdown_flag_overrides_ready_message", func(t *testing.T) {
		printer := &Printer{
			state_message:     message_ready,
			in_shutdown_state: true,
		}
		_, cat := printer.get_state_message()
		if cat != "shutdown" {
			t.Fatalf("get_state_message() with in_shutdown_state=true returned %q, want \"shutdown\"", cat)
		}
	})
}

// ---- Test 6: Fault G - Check_no_movement and PrinterHoming._home string panics ----

type panicKinematics struct {
	panicVal interface{}
}

func (k *panicKinematics) Set_position([]float64, []int)              {}
func (k *panicKinematics) Check_move(*Move)                           {}
func (k *panicKinematics) Get_status(float64) map[string]interface{}  { return nil }
func (k *panicKinematics) Get_steppers() []interface{}                { return nil }
func (k *panicKinematics) Note_z_not_homed()                          {}
func (k *panicKinematics) Calc_position(map[string]float64) []float64 { return nil }
func (k *panicKinematics) Home(*Homing)                               { panic(k.panicVal) }

func newTestToolheadForMotorOff(printer *Printer) *Toolhead {
	reactor := NewEPollReactor(false)
	th := &Toolhead{
		Printer:              printer,
		Reactor:              reactor,
		Mcu:                  &MCU{_fileoutput_unpaced: true},
		Extruder:             NewDummyExtruder(printer),
		Trapq_finalize_moves: func(interface{}, float64, float64) {},
		Print_time:           1.0,
		Need_check_pause:     constants.NEVER,
		Can_pause:            false,
	}
	th.lookahead = NewMoveQueue(th)
	return th
}

func TestHomingCheckNoMovementAndStringPanicHandling(t *testing.T) {
	t.Run("check_no_movement_fires_when_debuginput_is_nil", func(t *testing.T) {
		printer := &Printer{Start_args: map[string]interface{}{}}
		hm := &HomingMove{
			Printer: printer,
			Stepper_positions: []*StepperPosition{
				{Endstop_name: "x", Start_pos: 100, Trig_pos: 100},
			},
		}
		if got := hm.Check_no_movement(); got != "x" {
			t.Fatalf("Check_no_movement() = %q, want \"x\" when debuginput is nil", got)
		}

		hm.Stepper_positions[0].Trig_pos = 250
		if got := hm.Check_no_movement(); got != "" {
			t.Fatalf("Check_no_movement() = %q, want \"\" when stepper moved", got)
		}

		hm.Stepper_positions[0].Trig_pos = 100
		printer.Start_args["debuginput"] = "script.gcode"
		if got := hm.Check_no_movement(); got != "" {
			t.Fatalf("Check_no_movement() = %q, want \"\" when debuginput is set", got)
		}
	})

	t.Run("home_runs_motor_off_on_string_panic", func(t *testing.T) {
		printer := &Printer{
			Start_args:     map[string]interface{}{},
			event_handlers: map[string][]func([]interface{}) error{},
			objects:        map[string]interface{}{},
		}
		motorOffEvents := 0
		printer.Register_event_handler("stepper_enable:motor_off", func([]interface{}) error {
			motorOffEvents++
			return nil
		})
		printer.objects["toolhead"] = newTestToolheadForMotorOff(printer)
		printer.objects["stepper_enable"] = &PrinterStepperEnable{
			printer:      printer,
			enable_lines: map[string]*EnableTracking{},
		}

		ph := &PrinterHoming{Printer: printer}
		var recovered interface{}
		func() {
			defer func() {
				recovered = recover()
			}()
			ph._home(&panicKinematics{panicVal: "No trigger on x after full movement"}, nil)
		}()

		if recovered != "No trigger on x after full movement" {
			t.Fatalf("recovered = %v, want original string panic", recovered)
		}
		if motorOffEvents != 1 {
			t.Fatalf("Motor_off() did not run on string panic (motor_off events = %d, want 1)", motorOffEvents)
		}
	})

	t.Run("home_reports_shutdown_on_string_panic_when_shutdown", func(t *testing.T) {
		printer := &Printer{
			Start_args:        map[string]interface{}{},
			in_shutdown_state: true,
			event_handlers:    map[string][]func([]interface{}) error{},
			objects:           map[string]interface{}{},
		}
		ph := &PrinterHoming{Printer: printer}
		var recovered interface{}
		func() {
			defer func() {
				recovered = recover()
			}()
			ph._home(&panicKinematics{panicVal: "some homing string panic"}, nil)
		}()

		if recovered != "Homing failed due to printer shutdown" {
			t.Fatalf("recovered = %v, want \"Homing failed due to printer shutdown\"", recovered)
		}
	})
}
