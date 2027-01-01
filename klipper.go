package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const klipperETX = 0x03

type KlipperRequest struct {
	ID     int64          `json:"id"`
	Method string         `json:"method"`
	Params map[string]any `json:"params,omitempty"`
}

type KlipperResponse struct {
	ID     int64           `json:"id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Method string          `json:"method,omitempty"`
}

type GcodeLogEntry struct {
	Message string  `json:"message"`
	Time    float64 `json:"time"`
	Type    string  `json:"type"` // "command" or "response"
}

type TempSample struct {
	Time         float64 `json:"time"`
	ExtruderTemp float64 `json:"extruder"`
	ExtruderTgt  float64 `json:"extruder_target"`
	BedTemp      float64 `json:"bed"`
	BedTgt       float64 `json:"bed_target"`
}

type KlipperClient struct {
	reconnect time.Duration // pause before a new connection; shorter in tests
	addr      string

	mu         sync.RWMutex
	conn       net.Conn
	connected  bool
	klippyInfo map[string]any
	status     map[string]any
	objects    []string
	aceInfo    map[string]any
	aceSlots   map[string]any

	dryerSeconds map[int]bool // the ACEs that count the rest of the drying in seconds; guarded by mu

	pendingMu sync.Mutex
	pending   map[int64]chan KlipperResponse
	nextID    atomic.Int64

	// writeMu lets one request at a time onto the socket. It is never held together with mu:
	// before 1.1.12 the request was written under mu, and an engine that had stopped reading
	// made every question about the status wait behind it, the touchscreen first of all.
	writeMu sync.Mutex
	heard   atomic.Int64 // when the engine last said anything, in nanoseconds
	silent  atomic.Bool  // it has said nothing for engineQuiet

	pauseAsked atomic.Int64 // when Open S1 last asked for a pause, in nanoseconds; see tickPause

	logMu    sync.RWMutex
	gcodeLog []GcodeLogEntry
	temps    []TempSample

	onStatusUpdate func(map[string]any)
	onGcodeOutput  func(string)
	onScriptDone   func(string) // a script the engine finished without an error
}

func NewKlipperClient(addr string) *KlipperClient {
	kc := &KlipperClient{
		reconnect:  1500 * time.Millisecond,
		addr:       addr,
		pending:    make(map[int64]chan KlipperResponse),
		klippyInfo: map[string]any{"state": "startup", "state_message": "Connecting to gklib..."},
		status:     make(map[string]any),
	}
	kc.nextID.Store(100)
	return kc
}

func (kc *KlipperClient) Start(ctx context.Context) {
	go kc.connectionLoop(ctx)
	go kc.pollLoop(ctx)
}

func (kc *KlipperClient) dial() (net.Conn, error) {
	if strings.HasPrefix(kc.addr, "tcp://") {
		return net.DialTimeout("tcp", strings.TrimPrefix(kc.addr, "tcp://"), 3*time.Second)
	}
	return net.DialTimeout("unix", kc.addr, 3*time.Second)
}

func (kc *KlipperClient) connectionLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		conn, err := kc.dial()
		if err != nil {
			kc.setDisconnected(fmt.Sprintf("Waiting for gklib (%s): %v", kc.addr, err))
			time.Sleep(2 * time.Second)
			continue
		}

		kc.heard.Store(time.Now().UnixNano())
		kc.silent.Store(false)
		kc.mu.Lock()
		kc.conn = conn
		kc.connected = true
		kc.mu.Unlock()
		log.Printf("[klipper] connected to %s", kc.addr)

		// Kick off initial discovery and gcode output subscription
		go kc.initializeSession()

		// Read loop (ETX 0x03 delimited JSON messages)
		reader := bufio.NewReaderSize(conn, 256*1024)
		for {
			line, err := reader.ReadBytes(klipperETX)
			if err != nil {
				log.Printf("[klipper] read error: %v", err)
				break
			}
			kc.heard.Store(time.Now().UnixNano())
			line = bytes.TrimSuffix(line, []byte{klipperETX})
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			kc.handleIncoming(line)
		}

		conn.Close()
		kc.setDisconnected("Disconnected from gklib, reconnecting...")
		kc.failAllPending(errors.New("klipper socket disconnected"))
		time.Sleep(kc.reconnect)
	}
}

func (kc *KlipperClient) setDisconnected(msg string) {
	kc.mu.Lock()
	kc.connected = false
	kc.conn = nil
	kc.klippyInfo = map[string]any{
		"state":         "disconnected",
		"state_message": msg,
	}
	kc.mu.Unlock()
}

func (kc *KlipperClient) failAllPending(err error) {
	kc.pendingMu.Lock()
	defer kc.pendingMu.Unlock()
	rawErr, _ := json.Marshal(map[string]any{"message": err.Error()})
	for id, ch := range kc.pending {
		select {
		case ch <- KlipperResponse{ID: id, Error: rawErr}:
		default:
		}
		delete(kc.pending, id)
	}
}

func (kc *KlipperClient) handleIncoming(raw []byte) {
	var msg KlipperResponse
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}

	if msg.ID != 0 {
		kc.pendingMu.Lock()
		ch, ok := kc.pending[msg.ID]
		if ok {
			delete(kc.pending, msg.ID)
		}
		kc.pendingMu.Unlock()
		if ok {
			select {
			case ch <- msg:
			default:
			}
			return
		}
	}

	// Async notification from Klipper (gcode output or subscription updates)
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return
	}
	if params, ok := envelope["params"].(map[string]any); ok {
		if resp, ok := params["response"].(string); ok {
			kc.appendGcodeLog(resp, "response")
			if kc.onGcodeOutput != nil {
				kc.onGcodeOutput(resp)
			}
		}
		if st, ok := params["status"].(map[string]any); ok {
			kc.mergeStatus(st)
		}
	}
}

func (kc *KlipperClient) Call(method string, params map[string]any, timeout time.Duration) (json.RawMessage, error) {
	kc.mu.RLock()
	conn := kc.conn
	kc.mu.RUnlock()
	if conn == nil {
		return nil, errors.New("klipper not connected")
	}

	id := kc.nextID.Add(1)
	req := KlipperRequest{ID: id, Method: method, Params: params}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	payload = append(payload, klipperETX)

	ch := make(chan KlipperResponse, 1)
	kc.pendingMu.Lock()
	kc.pending[id] = ch
	kc.pendingMu.Unlock()

	kc.writeMu.Lock()
	kc.mu.RLock()
	conn = kc.conn
	kc.mu.RUnlock()
	if conn == nil {
		kc.writeMu.Unlock()
		kc.pendingMu.Lock()
		delete(kc.pending, id)
		kc.pendingMu.Unlock()
		return nil, errors.New("klipper disconnected")
	}
	_ = conn.SetWriteDeadline(time.Now().Add(writeLimit))
	_, werr := conn.Write(payload)
	kc.writeMu.Unlock()

	if werr != nil {
		kc.pendingMu.Lock()
		delete(kc.pending, id)
		kc.pendingMu.Unlock()
		// Half a request may be on the wire, and the next one would be glued to it. The reader
		// notices that the connection is gone, fails whoever waits, and connects anew.
		_ = conn.Close()
		return nil, werr
	}

	if timeout == 0 {
		timeout = 10 * time.Second
	}
	var timerCh <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timerCh = t.C
	}
	select {
	case resp := <-ch:
		if len(resp.Error) > 0 && string(resp.Error) != "null" {
			var errObj struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(resp.Error, &errObj) == nil && errObj.Message != "" {
				return nil, fmt.Errorf("klipper error: %s", errObj.Message)
			}
			return nil, fmt.Errorf("klipper error: %s", string(resp.Error))
		}
		return resp.Result, nil
	case <-timerCh:
		kc.pendingMu.Lock()
		delete(kc.pending, id)
		kc.pendingMu.Unlock()
		return nil, fmt.Errorf("klipper call %q timed out", method)
	}
}

func (kc *KlipperClient) initializeSession() {
	if raw, err := kc.Call("info", nil, 5*time.Second); err == nil {
		var info map[string]any
		if json.Unmarshal(raw, &info) == nil {
			kc.mu.Lock()
			kc.klippyInfo = info
			kc.mu.Unlock()
		}
	}
	if raw, err := kc.Call("objects/list", nil, 5*time.Second); err == nil {
		var objResp struct {
			Objects []string `json:"objects"`
		}
		if json.Unmarshal(raw, &objResp) == nil {
			kc.mu.Lock()
			kc.objects = objResp.Objects
			kc.mu.Unlock()
		}
	}
	// Subscribe to live G-code output
	_, _ = kc.Call("gcode/subscribe_output", map[string]any{
		"response_template": map[string]any{"method": "gcode_output"},
	}, 5*time.Second)

	kc.pollOnce()
}

func (kc *KlipperClient) pollLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	var tick int
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !kc.IsConnected() {
				continue
			}
			kc.pollOnce()
			tick++
			back := kc.noteSilence(time.Now())
			if tick%5 == 0 || back {
				kc.pollInfoAndACE()
			}
		}
	}
}

// writeLimit is how long a request may take to get onto the socket; engineQuiet is how long the
// engine may say nothing at all. It answers a question about its status within milliseconds, also
// while it homes, heats or prints.
var (
	writeLimit  = 5 * time.Second
	engineQuiet = 20 * time.Second
)

const engineSilentText = "The motion system does not answer. Restart it; if that does not help, turn the printer off and on."

// noteSilence looks at when the engine was last heard. Without it the last state stayed for ever:
// a "ready" from memory, with temperatures that no longer moved. It returns true when the engine
// has just come back, so that its real state is asked for at once.
func (kc *KlipperClient) noteSilence(now time.Time) (back bool) {
	quiet := now.Sub(time.Unix(0, kc.heard.Load())) >= engineQuiet
	if quiet == kc.silent.Load() {
		return false
	}
	kc.silent.Store(quiet)
	if !quiet {
		log.Printf("[klipper] the engine answers again")
		return true
	}
	log.Printf("[klipper] the engine has said nothing for %.0f s", engineQuiet.Seconds())
	kc.mu.Lock()
	if kc.connected {
		kc.klippyInfo = map[string]any{"state": "error", "state_message": engineSilentText}
	}
	kc.mu.Unlock()
	return false
}

func (kc *KlipperClient) pollInfoAndACE() {
	if raw, err := kc.Call("info", nil, 4*time.Second); err == nil {
		var info map[string]any
		if json.Unmarshal(raw, &info) == nil {
			kc.mu.Lock()
			kc.klippyInfo = info
			kc.mu.Unlock()
		}
	}
	// Retry objects/list if still empty (gklib may still have been booting on initial connect)
	kc.mu.RLock()
	needObjs := len(kc.objects) == 0
	kc.mu.RUnlock()
	if needObjs {
		if raw, err := kc.Call("objects/list", nil, 4*time.Second); err == nil {
			var objResp struct {
				Objects []string `json:"objects"`
			}
			if json.Unmarshal(raw, &objResp) == nil && len(objResp.Objects) > 0 {
				kc.mu.Lock()
				kc.objects = objResp.Objects
				kc.mu.Unlock()
			}
		}
	}
	// Query ACE Pro hub info & live slot/RFID info
	if raw, err := kc.Call("filament_hub/info", nil, 2*time.Second); err == nil {
		var ace map[string]any
		if json.Unmarshal(raw, &ace) == nil {
			kc.mu.Lock()
			kc.aceInfo = ace
			kc.mu.Unlock()
		}
	}
	if raw, err := kc.Call("filament_hub/filament_info", map[string]any{"id": 0}, 2*time.Second); err == nil {
		var slots map[string]any
		if json.Unmarshal(raw, &slots) == nil {
			kc.mu.Lock()
			kc.aceSlots = slots
			kc.mu.Unlock()
		}
	}
}

func (kc *KlipperClient) pollOnce() {
	queryObjs := map[string]any{
		"webhooks":                   nil,
		"extruder":                   nil,
		"heater_bed":                 nil,
		"toolhead":                   nil,
		"gcode_move":                 nil,
		"print_stats":                nil,
		"virtual_sdcard":             nil,
		"pause_resume":               nil,
		"fan":                        nil,
		"fan_generic box_fan":        nil,
		"fan_generic air_filter_fan": nil,
		"bed_mesh":                   nil,
		"exclude_object":             nil,
		"display_status":             nil,
		"motion_report":              nil,
		"idle_timeout":               nil,
		"filament_hub":               nil,
		// Never "filament_tracker": Anycubic's engine has one too, and dies when asked for it.
	}

	// Only request objects actually reported by gklib if we have objects/list
	kc.mu.RLock()
	known := kc.objects
	kc.mu.RUnlock()
	if len(known) > 0 {
		knownSet := make(map[string]bool, len(known))
		for _, k := range known {
			knownSet[k] = true
		}
		filtered := make(map[string]any)
		for k, v := range queryObjs {
			if knownSet[k] {
				filtered[k] = v
			}
		}
		if len(filtered) > 0 {
			queryObjs = filtered
		}
	}

	raw, err := kc.Call("objects/query", map[string]any{"objects": queryObjs}, 4*time.Second)
	if err != nil {
		return
	}
	var resp struct {
		Status    map[string]any `json:"status"`
		Eventtime float64        `json:"eventtime"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Status == nil {
		return
	}
	kc.mergeStatus(resp.Status)
	kc.recordTempSample(resp.Status)
	if kc.onStatusUpdate != nil {
		kc.onStatusUpdate(resp.Status)
	}
}

// RefreshPrintState asks the engine for the print state now. The regular poll can be a second
// old, which is long enough to home the printer just after a print has started.
func (kc *KlipperClient) RefreshPrintState() {
	raw, err := kc.Call("objects/query", map[string]any{"objects": map[string]any{"print_stats": nil}}, 2*time.Second)
	if err != nil {
		return // keep the last known state
	}
	var resp struct {
		Status map[string]any `json:"status"`
	}
	if json.Unmarshal(raw, &resp) == nil {
		if ps, ok := resp.Status["print_stats"]; ok {
			kc.mergeStatus(map[string]any{"print_stats": ps})
		}
	}
}

func (kc *KlipperClient) mergeStatus(st map[string]any) {
	kc.mu.Lock()
	defer kc.mu.Unlock()
	for k, v := range st {
		if k == "filament_hub" {
			kc.dryerMinutes(v)
		}
		kc.status[k] = v
	}
}

// dryerMinutes makes minutes of the time the dryer has left. The ACE gives the length of the drying
// in minutes and what is left of it in seconds, so more left than the whole can only be seconds.
// Near the end that cannot be told any more, so it is remembered until the dryer stops.
func (kc *KlipperClient) dryerMinutes(hub any) {
	fh, _ := hub.(map[string]any)
	hubs, _ := fh["filament_hubs"].([]any)
	for i, h := range hubs {
		m, _ := h.(map[string]any)
		d, _ := m["dryer_status"].(map[string]any)
		left, whole := toFloat(d["remain_time"]), toFloat(d["duration"])
		if left <= 0 {
			delete(kc.dryerSeconds, i)
			continue
		}
		if whole > 0 && left > whole {
			if kc.dryerSeconds == nil {
				kc.dryerSeconds = map[int]bool{}
			}
			kc.dryerSeconds[i] = true
		}
		if kc.dryerSeconds[i] {
			d["remain_time"] = math.Ceil(left / 60)
		}
	}
}

func (kc *KlipperClient) recordTempSample(st map[string]any) {
	sample := TempSample{Time: float64(time.Now().Unix())}
	if ext, ok := st["extruder"].(map[string]any); ok {
		sample.ExtruderTemp = toFloat(ext["temperature"])
		sample.ExtruderTgt = toFloat(ext["target"])
	}
	if bed, ok := st["heater_bed"].(map[string]any); ok {
		sample.BedTemp = toFloat(bed["temperature"])
		sample.BedTgt = toFloat(bed["target"])
	}
	kc.logMu.Lock()
	kc.temps = append(kc.temps, sample)
	if len(kc.temps) > 600 { // Keep 10 minutes @ 1Hz
		kc.temps = kc.temps[len(kc.temps)-600:]
	}
	kc.logMu.Unlock()
}

func (kc *KlipperClient) appendGcodeLog(msg, kind string) {
	kc.logMu.Lock()
	defer kc.logMu.Unlock()
	kc.gcodeLog = append(kc.gcodeLog, GcodeLogEntry{
		Message: msg,
		Time:    float64(time.Now().UnixNano()) / 1e9,
		Type:    kind,
	})
	if len(kc.gcodeLog) > 500 {
		kc.gcodeLog = kc.gcodeLog[len(kc.gcodeLog)-500:]
	}
}

func (kc *KlipperClient) RunGcode(script string) error {
	script = strings.TrimSpace(script)
	if script == "" {
		return nil
	}
	kc.appendGcodeLog(script, "command")
	if strings.EqualFold(strings.Fields(script)[0], "PAUSE") {
		kc.pauseAsked.Store(time.Now().UnixNano())
	}
	// Match official Moonraker: gcode/script can take minutes (G28 Z-homing,
	// BED_MESH_CALIBRATE, M109/M190, PID_CALIBRATE, ACE filament load/unload).
	// Wait until gklib completes the command or disconnects (timeout < 0).
	_, err := kc.Call("gcode/script", map[string]any{"script": script}, -1)
	if err != nil {
		kc.appendGcodeLog("!! "+err.Error(), "response")
	} else if kc.onScriptDone != nil {
		kc.onScriptDone(script)
	}
	return err
}

func (kc *KlipperClient) EmergencyStop() error {
	kc.appendGcodeLog("M112 (EMERGENCY STOP)", "command")
	_, err := kc.Call("emergency_stop", nil, 5*time.Second)
	return err
}

func (kc *KlipperClient) IsConnected() bool {
	kc.mu.RLock()
	defer kc.mu.RUnlock()
	return kc.connected
}

func (kc *KlipperClient) GetInfo() map[string]any {
	kc.mu.RLock()
	defer kc.mu.RUnlock()
	out := make(map[string]any, len(kc.klippyInfo))
	for k, v := range kc.klippyInfo {
		out[k] = v
	}
	return out
}

func (kc *KlipperClient) GetObjects() []string {
	kc.mu.RLock()
	defer kc.mu.RUnlock()
	if len(kc.objects) > 0 {
		out := make([]string, len(kc.objects))
		copy(out, kc.objects)
		return out
	}
	// Fallback to all live queried objects if gklib's objects/list returned empty
	out := make([]string, 0, len(kc.status))
	for k := range kc.status {
		out = append(out, k)
	}
	return out
}

func (kc *KlipperClient) GetStatusSnapshot() map[string]any {
	kc.mu.RLock()
	defer kc.mu.RUnlock()
	out := make(map[string]any, len(kc.status))
	for k, v := range kc.status {
		out[k] = v
	}
	return out
}

func (kc *KlipperClient) GetACEInfo() map[string]any {
	kc.mu.RLock()
	defer kc.mu.RUnlock()
	out := map[string]any{}
	if kc.aceInfo != nil {
		for k, v := range kc.aceInfo {
			out[k] = v
		}
	}
	if kc.aceSlots != nil {
		out["filament_info"] = kc.aceSlots
	}
	if fh, ok := kc.status["filament_hub"]; ok {
		out["hub_status"] = fh
	}
	if len(out) == 0 {
		return map[string]any{"connected": false}
	}
	return out
}

// StartACEDrying sends the exact gklib FilamentHub.handle_start_drying RPC parameters
// verified via Ghidra/gopclntab: {id, temp, duration (minutes), fan_speed (RPM)}
func (kc *KlipperClient) StartACEDrying(hubID, tempC, durationMin, fanRPM int) (json.RawMessage, error) {
	if tempC < 25 {
		tempC = 45
	}
	if tempC > 55 {
		tempC = 55
	}
	if durationMin <= 0 {
		durationMin = 240
	}
	if fanRPM <= 0 {
		fanRPM = 7000
	}
	return kc.Call("filament_hub/start_drying", map[string]any{
		"id":        hubID,
		"temp":      tempC,
		"duration":  durationMin,
		"fan_speed": fanRPM,
	}, 6*time.Second)
}

// StopACEDrying sends the exact gklib FilamentHub.handle_stop_drying RPC parameter: {id}
func (kc *KlipperClient) StopACEDrying(hubID int) (json.RawMessage, error) {
	return kc.Call("filament_hub/stop_drying", map[string]any{
		"id": hubID,
	}, 6*time.Second)
}

func (kc *KlipperClient) GetGcodeLog(count int) []GcodeLogEntry {
	kc.logMu.RLock()
	defer kc.logMu.RUnlock()
	if count <= 0 || count > len(kc.gcodeLog) {
		count = len(kc.gcodeLog)
	}
	out := make([]GcodeLogEntry, count)
	copy(out, kc.gcodeLog[len(kc.gcodeLog)-count:])
	return out
}

func (kc *KlipperClient) GetTempStore() map[string]any {
	kc.logMu.RLock()
	defer kc.logMu.RUnlock()
	n := len(kc.temps)
	extT := make([]float64, n)
	extG := make([]float64, n)
	bedT := make([]float64, n)
	bedG := make([]float64, n)
	for i, s := range kc.temps {
		extT[i] = s.ExtruderTemp
		extG[i] = s.ExtruderTgt
		bedT[i] = s.BedTemp
		bedG[i] = s.BedTgt
	}
	return map[string]any{
		"extruder":   map[string]any{"temperatures": extT, "targets": extG},
		"heater_bed": map[string]any{"temperatures": bedT, "targets": bedG},
	}
}

// Kobra S1 direct hardware helpers (from stock printer.cfg & update.sh RE)

func SetChamberLED(on bool) error {
	// Export GPIO 117 if not yet exported
	if _, err := os.Stat("/sys/class/gpio/gpio117"); os.IsNotExist(err) {
		_ = os.WriteFile("/sys/class/gpio/export", []byte("117"), 0644)
		_ = os.WriteFile("/sys/class/gpio/gpio117/direction", []byte("out"), 0644)
	}
	val := "0"
	if on {
		val = "1"
	}
	return os.WriteFile("/sys/class/gpio/gpio117/value", []byte(val), 0644)
}

func GetChamberLED() bool {
	b, err := os.ReadFile("/sys/class/gpio/gpio117/value")
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(b)) == "1"
}

func TriggerBuzzer(ms int) {
	if ms <= 0 || ms > 2000 {
		ms = 120
	}
	go func() {
		_ = os.WriteFile("/sys/class/pwm/pwmchip0/pwm0/enable", []byte("1"), 0644)
		time.Sleep(time.Duration(ms) * time.Millisecond)
		_ = os.WriteFile("/sys/class/pwm/pwmchip0/pwm0/enable", []byte("0"), 0644)
	}()
}

func toFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	}
	return 0
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func nonEmpty(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
