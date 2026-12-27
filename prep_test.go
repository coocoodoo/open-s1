package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEngine enforces the same rules as gklib's FilamentHub.check_ready and SD worker.
type fakeEngine struct {
	mu       sync.Mutex
	status   map[string]any
	gcodeDir string
	scripts  []string
	calls    []KlipperRequest
	record   map[string]any // what the engine saved before a power cut
}

var reToolLine = regexp.MustCompile(`(?m)^T\d+`)

func (e *fakeEngine) startPrint(script string) string {
	name := strings.Trim(strings.TrimPrefix(script, "SDCARD_PRINT_FILE FILENAME="), `"`)
	full := filepath.Join(e.gcodeDir, name)
	b, err := os.ReadFile(full)
	if err != nil {
		return "Gcode file is not exist"
	}
	if _, active := aceSlots(e.status); active && !reToolLine.Match(b) {
		if _, err := os.Stat(acmPath(full)); err != nil {
			return "The device cannot parse the file"
		}
	}
	return ""
}

func (e *fakeEngine) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadBytes(klipperETX)
		if err != nil {
			return
		}
		var req KlipperRequest
		if json.Unmarshal(bytes.TrimSuffix(line, []byte{klipperETX}), &req) != nil {
			continue
		}
		e.mu.Lock()
		e.calls = append(e.calls, req)
		var result any = map[string]any{}
		failure := ""
		switch req.Method {
		case "info":
			result = map[string]any{"state": "ready"}
		case "objects/query":
			result = map[string]any{"eventtime": 1.0, "status": e.status}
		case "print/query_resume_print":
			if e.record == nil {
				failure = "Print record does not exist"
			} else {
				result = e.record
			}
		case "gcode/script":
			script := req.Params["script"].(string)
			e.scripts = append(e.scripts, script)
			for _, l := range strings.Split(script, "\n") {
				if strings.HasSuffix(l, "_STEALTHCHOP") {
					failure = "Error on '" + l + "': missing STEPPER" // as in the user's printer log
				}
				if pct, ok := strings.CutPrefix(l, "M220 S"); ok {
					v, _ := strconv.ParseFloat(pct, 64)
					e.setLocked("gcode_move", "speed_factor", v/100)
				}
			}
			if strings.HasPrefix(script, "SDCARD_RESUME_PRINT") {
				e.record = nil
			}
			if strings.HasPrefix(script, "SDCARD_PRINT_FILE") {
				failure = e.startPrint(script)
			}
		}
		resp := map[string]any{"id": req.ID, "result": result}
		if failure != "" {
			resp = map[string]any{"id": req.ID, "error": map[string]any{"message": failure}}
		}
		b, _ := json.Marshal(resp)
		e.mu.Unlock()
		_, _ = c.Write(append(b, klipperETX))
	}
}

// setLocked changes one status value; the caller holds the lock.
func (e *fakeEngine) setLocked(object, key string, v any) {
	next := map[string]any{}
	for k, o := range e.status {
		next[k] = o
	}
	obj := map[string]any{}
	if old, ok := next[object].(map[string]any); ok {
		for k, o := range old {
			obj[k] = o
		}
	}
	obj[key] = v
	next[object] = obj
	e.status = next
}

func (e *fakeEngine) sent() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.scripts, "\n---\n")
}

func (e *fakeEngine) lastParams(method string) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := len(e.calls) - 1; i >= 0; i-- {
		if e.calls[i].Method == method {
			return e.calls[i].Params
		}
	}
	return nil
}

func aceStatus(current string, slots ...[2]string) map[string]any {
	var list []any
	for i, s := range slots {
		list = append(list, map[string]any{"index": i, "status": s[0], "type": s[1], "color": []any{255, 255, 255}})
	}
	return map[string]any{
		"print_stats":  map[string]any{"state": "standby"},
		"extruder":     map[string]any{"temperature": 25.0, "Nozzle_diameter": 0.6},
		"heater_bed":   map[string]any{"temperature": 60.0},
		"filament_hub": map[string]any{"ext_spool": 0, "current_filament": current, "filament_hubs": []any{map[string]any{"id": 0, "slots": list}}},
	}
}

func newTestServer(t *testing.T, status map[string]any) (*OpenS1Server, *fakeEngine, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	eng := &fakeEngine{status: status, gcodeDir: filepath.Join(dir, "gcodes")}
	if err := os.MkdirAll(eng.gcodeDir, 0755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go eng.serve(c)
		}
	}()
	cfg := filepath.Join(dir, "printer.cfg")
	_ = os.WriteFile(cfg, []byte("[virtual_sdcard]\nwhite_lists:\n    SET_VELOCITY_LIMIT\n    EXCLUDE_OBJECT\n\n[flow_calibration]\npa_min_nozzled_comp:0.01  #note\n"), 0644)
	srv := &OpenS1Server{
		klipper: NewKlipperClient("tcp://" + ln.Addr().String()), camera: NewCameraService(), ota: NewOTAManager(dir),
		settings: NewSettingsStore(dir), metaCache: NewGcodeMetaCache(), gcodeDir: eng.gcodeDir, printerCfg: cfg, startedAt: time.Now(),
	}
	srv.ws = NewWSHub(srv)
	srv.vision = NewVisionService(srv, dir)
	srv.hms = NewHMSService(srv, dir)
	ctx, cancel := context.WithCancel(context.Background())
	srv.klipper.Start(ctx)
	mux := http.NewServeMux()
	srv.registerAllRoutes(mux)
	ts := httptest.NewServer(corsMiddleware(mux))
	t.Cleanup(func() { ts.Close(); cancel(); ln.Close() })
	waitFor(t, "engine status", func() bool { return len(srv.klipper.GetStatusSnapshot()) > 0 })
	return srv, eng, ts
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func post(t *testing.T, url, body string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// Same shape as the file from the bug report: Generic Klipper Printer profile, one colour.
const genericKlipperFile = `; HEADER_BLOCK_START
; generated by OrcaSlicer 2.5.4 on 2026-12-26
; total layer number: 2
; HEADER_BLOCK_END
M190 S65
M109 S220
PRINT_START EXTRUDER=220 BED=65
G90
G21
M83 ; use relative distances for extrusion
;LAYER_CHANGE
G1 X100 Y100 F12000
G1 X120 Y100 E1.5
SET_FAN_SPEED FAN=box_fan SPEED=0.5
G1 X120 Y120 E1.5
PRINT_END
; filament_type = PLA
; filament_colour = #FF0000
; nozzle_diameter = 0.6
; nozzle_temperature_initial_layer = 220
`

const reportedName = "Twisted-vase_0.2mm_PLA_Generic Klipper Printer_4h33m.gcode"

func writeGcode(t *testing.T, e *fakeEngine, name, content string) string {
	t.Helper()
	p := filepath.Join(e.gcodeDir, name)
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReportedPrintIsRejectedRawAndStartsAfterPreparation(t *testing.T) {
	srv, eng, _ := newTestServer(t, aceStatus("", [2]string{"ready", ""}, [2]string{"ready", ""}))
	path := writeGcode(t, eng, reportedName, genericKlipperFile)

	// Sent as sliced, the engine answers exactly what the user saw.
	err := srv.klipper.RunGcode(`SDCARD_PRINT_FILE FILENAME="` + reportedName + `"`)
	if err == nil || !strings.Contains(err.Error(), "cannot parse the file") {
		t.Fatalf("expected the reported rejection, got %v", err)
	}

	if err := srv.startPrintFile(reportedName); err != nil {
		t.Fatalf("print should start: %v", err)
	}
	b, _ := os.ReadFile(path)
	got := string(b)
	for _, want := range []string{"\nG9111 bedTemp=65 extruderTemp=220\n", "\nT0\n", "\nM84\n", "G1 X120 Y120 E1.5\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("prepared file is missing %q", want)
		}
	}
	if regexp.MustCompile(`(?m)^PRINT_(START|END)`).MatchString(got) {
		t.Error("macros the engine would skip are still in the file")
	}
	if strings.Index(got, "G9111") > strings.Index(got, "\nT0") || strings.Index(got, "\nT0") > strings.Index(got, "X158.835") {
		t.Error("order must be: heat and home, select spool, purge")
	}
	var acm acmFile
	ab, err := os.ReadFile(filepath.Join(eng.gcodeDir, "Twisted-vase_0.2mm_PLA_Generic Klipper Printer_4h33m.acm"))
	if err != nil || json.Unmarshal(ab, &acm) != nil || !acm.UseAMS || len(acm.Mapping) != 1 {
		t.Fatalf("bad slot mapping: %v %s", err, ab)
	}
	if ign := srv.prep.snapshot()["ignored"].([]string); len(ign) != 1 || ign[0] != "SET_FAN_SPEED" {
		t.Errorf("skipped commands should be reported, got %v", ign)
	}

	// Printing it again must not stack a second start sequence.
	if err := srv.startPrintFile(reportedName); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(again, b) {
		t.Error("preparing twice changed the file")
	}
}

func TestExtrusionModeIsRestoredAfterPurge(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{{"M82", "G92 E0\nM82\n"}, {"M83", "G92 E0\nG90\n"}} {
		p := filepath.Join(t.TempDir(), "a.gcode")
		_ = os.WriteFile(p, []byte(tc.mode+"\nPRINT_START EXTRUDER=210 BED=60\nG90\nG1 X1 Y1 E1\n"), 0644)
		a, err := AnalyzeGcode(p, defaultSDWhitelist)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := PrepareGcode(p, a, false); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); !strings.Contains(string(b), tc.want) {
			t.Errorf("%s: wrong extrusion mode after the purge line:\n%s", tc.mode, b)
		}
	}
}

func TestNativeAndExternalSpoolFilesAreLeftAlone(t *testing.T) {
	st := aceStatus("")
	st["filament_hub"] = map[string]any{"ext_spool": 1, "filament_hubs": []any{}}
	srv, eng, _ := newTestServer(t, st)
	native := "G9111 bedTemp=60 extruderTemp=220\nG1 X9 Y9 E1\n; nozzle_diameter = 0.6\n"
	p := writeGcode(t, eng, "native.gcode", native)
	if err := srv.startPrintFile("native.gcode"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != native {
		t.Errorf("file changed without need:\n%s", b)
	}
	if fileExists(acmPath(p)) {
		t.Error("no slot mapping expected for the external spool")
	}
}

func TestStartMacroWithoutTemperatureIsRefused(t *testing.T) {
	srv, eng, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "x.gcode", "PRINT_START\nG1 X1 Y1 E1\n")
	if err := srv.startPrintFile("x.gcode"); err == nil || !strings.Contains(err.Error(), "temperature") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") {
		t.Error("print was sent anyway")
	}
}

func TestSlotMapping(t *testing.T) {
	mk := func(i int, typ, status string, c [3]int, loaded bool) AceSlot {
		return AceSlot{Index: i, Type: typ, Status: status, Color: c, Loaded: loaded}
	}
	red, blue := [3]int{255, 0, 0}, [3]int{0, 0, 255}
	slots := []AceSlot{mk(0, "PETG", "ready", red, true), mk(1, "PLA", "ready", blue, false), mk(2, "PLA+", "ready", red, false), mk(3, "", "empty", red, false)}

	m, err := MapToolsToSlots(&GcodeAnalysis{Tools: []int{0, 1}, FilamentTypes: []string{"PLA", "PLA"}, FilamentColors: [][3]int{red, blue}}, slots, nil)
	if err != nil || m[0] != 2 || m[1] != 1 {
		t.Fatalf("colours should pick slots 3 and 2: %v %v", m, err)
	}
	var mismatch *SlotMismatchError
	abs := &GcodeAnalysis{FilamentTypes: []string{"ABS"}}
	if _, err := MapToolsToSlots(abs, slots, nil); !errors.As(err, &mismatch) {
		t.Fatalf("ABS must not be printed from a PLA or PETG slot: %v", err)
	}
	if m, err := MapToolsToSlots(abs, slots, map[int]int{0: 1}); err != nil || m[0] != 1 {
		t.Fatalf("a manual choice must win: %v %v", m, err)
	}
	if _, err := MapToolsToSlots(abs, slots, map[int]int{0: 3}); err == nil {
		t.Fatal("an empty slot must be refused")
	}
	if m, _ := MapToolsToSlots(&GcodeAnalysis{}, []AceSlot{mk(0, "", "ready", red, false), mk(1, "", "ready", red, true)}, nil); m[0] != 1 {
		t.Fatalf("the loaded spool should be preferred: %v", m)
	}
	for in, want := range map[string]int{"0-2": 2, "1-1": 5, "3": 3, "": -1, "-1": -1, "-1--1": -1} {
		if got := parseCurrentFilament(in); got != want {
			t.Errorf("parseCurrentFilament(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestNozzleMismatchAndNozzleSetting(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "n.gcode", "G9111 bedTemp=60 extruderTemp=220\nT0\n; nozzle_diameter = 0.4\n")
	if err := srv.startPrintFile("n.gcode"); err == nil || !strings.Contains(err.Error(), "0.4 mm nozzle but the printer is set to 0.6 mm") {
		t.Fatalf("got %v", err)
	}
	if code, m := post(t, ts.URL+"/opens1/nozzle", `{"diameter":0.6}`); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	if p := eng.lastParams("print/set_extru_diameter"); p["S"] != 0.6 || p["M"] != "standard" {
		t.Errorf("wrong engine parameters: %v", p)
	}
	if b, _ := os.ReadFile(srv.printerCfg); !strings.Contains(string(b), "pa_min_nozzled_comp:0.005  #note") {
		t.Errorf("printer.cfg not tuned for 0.6 mm:\n%s", b)
	}
	if code, _ := post(t, ts.URL+"/opens1/nozzle", `{"diameter":1.7}`); code != 400 {
		t.Errorf("a 1.7 mm nozzle was accepted")
	}
}

func TestEngineCallsUseTheParametersGklibReads(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	post(t, ts.URL+"/opens1/led", `{"on":true}`)
	if p := eng.lastParams("led/set_led"); p["S"] != 1.0 {
		t.Errorf("light: engine reads S, got %v", p)
	}
	post(t, ts.URL+"/opens1/ace/slot/info", `{"id":0,"index":1,"type":"petg","color":[1,2,3]}`)
	c, _ := eng.lastParams("filament_hub/set_filament_info")["color"].(map[string]any)
	if c["R"] != 1.0 || c["G"] != 2.0 || c["B"] != 3.0 {
		t.Errorf("slot colour: engine reads R/G/B keys, got %v", c)
	}
	srv.settings.Update(func(c *OpenS1Settings) { c.PrintAutoLevel, c.PrintFlowCal = true, true })
	writeGcode(t, eng, "f.gcode", "G9111 bedTemp=60 extruderTemp=220\nT0\n")
	if err := srv.startPrintFile("f.gcode"); err != nil {
		t.Fatal(err)
	}
	for method, want := range map[string]float64{"level/auto_level": 1, "flow/flow_cali": 1, "reson/resonance_detect": 0} {
		if p := eng.lastParams(method); p["S"] != want {
			t.Errorf("%s = %v, want %v", method, p, want)
		}
	}
	// The 7x7 button used to send nothing because of a shadowed variable.
	if code, m := post(t, ts.URL+"/opens1/mesh/adaptive", `{"high_res":true,"home_first":true}`); code != 200 {
		t.Fatal(m)
	}
	if !strings.Contains(eng.sent(), "G28\nBED_MESH_CALIBRATE ROUND_PROBE_COUNT=7") {
		t.Errorf("high-res mesh command missing:\n%s", eng.sent())
	}
}

func TestNothingDangerousRunsDuringAPrint(t *testing.T) {
	st := aceStatus("0-0", [2]string{"ready", "PLA"})
	st["print_stats"] = map[string]any{"state": "flow_cali", "filename": "p.gcode"} // engine sub-state, not "printing"
	srv, eng, ts := newTestServer(t, st)
	for path, body := range map[string]string{
		"/opens1/hms/fix":       `{"action":"level_7x7"}`,
		"/opens1/calibrate/run": `{"kind":"input_shaper"}`,
		"/opens1/mesh/adaptive": `{"high_res":true}`,
		"/opens1/mesh/grid":     `{"size":7,"run_now":true}`,
		"/opens1/ace/action":    `{"action":"cut"}`,
		"/opens1/ace/slot":      `{"action":"switch","index":1}`,
		"/opens1/nozzle":        `{"diameter":0.4}`,
		"/printer/gcode/script": `{"script":"g28"}`,
		"/printer/print/start":  `{"filename":"p.gcode"}`,
	} {
		if code, _ := post(t, ts.URL+path, body); code < 400 {
			t.Errorf("%s %s was allowed during a print (%d)", path, body, code)
		}
	}
	if s := eng.sent(); s != "" {
		t.Errorf("commands reached the engine:\n%s", s)
	}
	for _, ok := range []string{"M220 S80", "SET_GCODE_OFFSET Z_ADJUST=0.010 MOVE=1", "M104 S215", "PAUSE"} {
		if err := srv.RunUserGcode(ok); err != nil {
			t.Errorf("live tuning must work while printing: %v", err)
		}
	}
	for script, blocked := range map[string]bool{"G91\nG1 Z5\nG90": false, "T1": false, "G28 X Y": true, "SAVE_CONFIG": true, "M84": true} {
		if got := unsafeCommand(script, true) != ""; got != blocked {
			t.Errorf("paused: %q blocked=%v, want %v", script, got, blocked)
		}
	}
}

func TestAdaptiveMeshHeatsFirstRunsInBackgroundAndCancels(t *testing.T) {
	prepPollInterval = 5 * time.Millisecond
	st := aceStatus("0-0", [2]string{"ready", "PLA"})
	st["heater_bed"] = map[string]any{"temperature": 25.0}
	srv, eng, ts := newTestServer(t, st)
	srv.settings.Update(func(c *OpenS1Settings) { c.AdaptiveMeshEnabled = true })
	writeGcode(t, eng, "m.gcode", "G9111 bedTemp=60 extruderTemp=220\nT0\nG1 X100 Y100 E1\nG1 X140 Y140 E1\n")

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("print", "true")
	fw, _ := mw.CreateFormFile("file", "up.gcode")
	_, _ = io.WriteString(fw, "G9111 bedTemp=60 extruderTemp=220\nT0\nG1 X100 Y100 E1\n")
	mw.Close()
	begin := time.Now()
	resp, err := http.Post(ts.URL+"/server/files/upload", mw.FormDataContentType(), &body)
	if err != nil || resp.StatusCode != 201 || time.Since(begin) > 3*time.Second {
		t.Fatalf("upload must return while the bed heats: %v %v", err, time.Since(begin))
	}
	resp.Body.Close()
	waitFor(t, "bed heating", func() bool { return strings.Contains(eng.sent(), "M140 S60") })
	if strings.Contains(eng.sent(), "BED_MESH_CALIBRATE") {
		t.Fatal("probed a cold bed")
	}
	if code, _ := post(t, ts.URL+"/printer/print/cancel", ""); code != 200 {
		t.Fatal("cancel failed")
	}
	waitFor(t, "heaters off", func() bool { return strings.HasSuffix(eng.sent(), "M104 S0\nM140 S0") })
	waitFor(t, "idle", func() bool { return srv.busyReason() == "" })
	if strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") {
		t.Fatal("cancelled print started anyway")
	}

	eng.mu.Lock()
	eng.status["heater_bed"] = map[string]any{"temperature": 60.0}
	eng.mu.Unlock()
	if err := srv.startPrintFile("m.gcode"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "print start", func() bool { return strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") })
	s := eng.sent()
	if strings.Index(s, "BED_MESH_CALIBRATE") > strings.Index(s, "SDCARD_PRINT_FILE") {
		t.Error("mesh must finish before the print starts")
	}
}

func TestWebsitesCannotControlThePrinter(t *testing.T) {
	_, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	do := func(method, path, origin string) int {
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(`{"script":"M104 S250"}`))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, bad := range []string{"https://evil.example", "null", "http://192.168.1.5.evil.example"} {
		if c := do("POST", "/printer/gcode/script", bad); c != 403 {
			t.Errorf("%s got %d", bad, c)
		}
		if c := do("GET", "/websocket", bad); c != 403 {
			t.Errorf("websocket from %s got %d", bad, c)
		}
	}
	if c := do("GET", "/printer/gcode/script?script=M104%20S250", ""); c != 405 {
		t.Errorf("GET must not run commands, got %d", c)
	}
	if s := eng.sent(); s != "" {
		t.Fatalf("a website reached the printer: %s", s)
	}
	for _, good := range []string{"", "http://192.168.1.50", "http://kobra.local", "http://localhost:3000"} {
		if c := do("POST", "/printer/gcode/script", good); c != 200 {
			t.Errorf("%q should be allowed, got %d", good, c)
		}
	}
}

func TestSpaghettiAlertRearmsForTheNextPrint(t *testing.T) {
	srv, _, _ := newTestServer(t, aceStatus(""))
	v := srv.vision
	set := func(state, file string) {
		srv.klipper.mergeStatus(map[string]any{"print_stats": map[string]any{"state": state, "filename": file}})
		v.step()
	}
	set("printing", "a.gcode")
	v.mu.Lock()
	v.alertActive, v.anomalyStreak, v.baselineSamples = true, 3, 5
	v.mu.Unlock()
	set("printing", "a.gcode")
	if v.GetSpaghettiStatus()["alert_active"] != true {
		t.Fatal("the alert must stay up during the same print")
	}
	set("complete", "a.gcode")
	set("printing", "a.gcode")
	if s := v.GetSpaghettiStatus(); s["alert_active"] != false || s["baseline_samples"] != 0 {
		t.Fatalf("the next print is not protected: %v", s)
	}
}

func TestPausedThenCancelledPrintIsCounted(t *testing.T) {
	srv, _, _ := newTestServer(t, aceStatus(""))
	for _, st := range []string{"printing", "paused", "cancelled", "standby"} {
		srv.klipper.mergeStatus(map[string]any{"print_stats": map[string]any{"state": st}})
		srv.hms.tick(5)
	}
	if srv.hms.stats.PrintsCanceled != 1 || srv.hms.stats.PrintsCompleted != 0 {
		t.Fatalf("got %+v", srv.hms.stats)
	}
}

func TestInterlockDoesNotTrustAStaleStatus(t *testing.T) {
	srv, eng, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "b.gcode", "G9111 bedTemp=60 extruderTemp=220\nT0\n")
	eng.mu.Lock()
	eng.status["print_stats"] = map[string]any{"state": "printing", "filename": "a.gcode"}
	eng.mu.Unlock()
	// No waiting for the next poll here: that is the point.
	if err := srv.RunUserGcode("G28"); err == nil {
		t.Error("homed right after a print started")
	}
	if err := srv.startPrintFile("b.gcode"); err == nil || !strings.Contains(err.Error(), "already active") {
		t.Errorf("second print accepted: %v", err)
	}
	if s := eng.sent(); s != "" {
		t.Errorf("reached the engine: %s", s)
	}
}

// Reported from the printer: every speed button ended in "CLOSE_STEALTHCHOP: missing STEPPER"
// after the speed had already changed, and the screens went on showing Standard.
func TestSpeedButtonsWorkAndShowTheRealSpeed(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	for mode, want := range speedModes {
		if code, out := post(t, ts.URL+"/opens1/speed", `{"mode":"`+mode+`"}`); code != 200 {
			t.Fatalf("%s: %v", mode, out)
		}
		if j := srv.jobStatus(); j.SpeedMode != mode || j.Speed != want {
			t.Fatalf("asked for %s, shown %s %d%%", mode, j.SpeedMode, j.Speed)
		}
	}
	// Changed from somewhere else, for example the console or OrcaSlicer.
	if err := srv.klipper.RunGcode("M220 S130"); err != nil {
		t.Fatal(err)
	}
	srv.klipper.pollOnce()
	if j := srv.jobStatus(); j.SpeedMode != "custom" || j.Speed != 130 {
		t.Fatalf("shown %s %d%%", j.SpeedMode, j.Speed)
	}
	// The next print must not inherit it.
	writeGcode(t, eng, "a.gcode", "G9111 bedTemp=60 extruderTemp=210\nT0\nG1 X10 Y10 E1\n")
	if err := srv.startPrintFile("a.gcode"); err != nil {
		t.Fatal(err)
	}
	sent := eng.sent()
	if reset, start := strings.LastIndex(sent, "M220 S100"), strings.Index(sent, "SDCARD_PRINT_FILE"); reset < 0 || reset > start || strings.LastIndex(sent, "M220 S130") > reset {
		t.Fatalf("the speed was not reset before the print:\n%s", sent)
	}
}
