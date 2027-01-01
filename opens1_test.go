package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type mockGklib struct {
	ln       net.Listener
	mu       sync.Mutex
	commands []string
	polls    int
	died     bool
}

func startMockGklib(t *testing.T) *mockGklib {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m := &mockGklib{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go m.handleConn(c)
		}
	}()
	return m
}

func (m *mockGklib) handleConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadBytes(klipperETX)
		if err != nil {
			return
		}
		line = bytes.TrimSuffix(line, []byte{klipperETX})
		var req KlipperRequest
		if json.Unmarshal(line, &req) != nil {
			continue
		}
		var result any = map[string]any{}
		switch req.Method {
		case "info":
			result = map[string]any{
				"state":            "ready",
				"state_message":    "Printer is ready",
				"software_version": "gklib-mock",
			}
		case "objects/list":
			result = map[string]any{
				"objects": []string{"webhooks", "extruder", "heater_bed", "toolhead", "print_stats", "virtual_sdcard", "bed_mesh", "filament_tracker"},
			}
		case "objects/query":
			// Anycubic's engine lists the tracker and dies when asked for it, seen on the printer.
			objs, _ := req.Params["objects"].(map[string]any)
			_, tracker := objs["filament_tracker"]
			m.mu.Lock()
			m.polls++
			m.died = m.died || tracker
			died := m.died
			m.mu.Unlock()
			if died {
				return
			}
			result = map[string]any{
				"eventtime": 123.4,
				"status": map[string]any{
					"extruder":       map[string]any{"temperature": 210.2, "target": 210.0},
					"heater_bed":     map[string]any{"temperature": 60.1, "target": 60.0},
					"toolhead":       map[string]any{"homed_axes": "xyz", "position": []float64{125, 125, 10, 0}},
					"print_stats":    map[string]any{"state": "standby", "filename": "", "print_duration": 0},
					"virtual_sdcard": map[string]any{"progress": 0.0},
					"bed_mesh": map[string]any{
						"probed_matrix": [][]float64{{0.01, -0.02}, {0.03, 0.00}},
					},
				},
			}
		case "gcode/script":
			script, _ := req.Params["script"].(string)
			m.mu.Lock()
			m.commands = append(m.commands, script)
			m.mu.Unlock()
			result = map[string]any{}
		case "emergency_stop":
			m.mu.Lock()
			m.commands = append(m.commands, "EMERGENCY_STOP")
			m.mu.Unlock()
			result = map[string]any{}
		}
		resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		resp = append(resp, klipperETX)
		_, _ = c.Write(resp)
	}
}

func (m *mockGklib) lastCmd() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.commands) == 0 {
		return ""
	}
	return m.commands[len(m.commands)-1]
}

func TestThePollDoesNotKillAnycubicsEngine(t *testing.T) {
	mock := startMockGklib(t)
	defer mock.ln.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kc := NewKlipperClient("tcp://" + mock.ln.Addr().String())
	kc.Start(ctx)
	for end := time.Now().Add(8 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		mock.mu.Lock()
		polls, died := mock.polls, mock.died
		mock.mu.Unlock()
		if died {
			t.Fatal("the engine was asked for its filament tracker")
		}
		ps, _ := kc.GetStatusSnapshot()["print_stats"].(map[string]any)
		if polls >= 3 && ps["state"] == "standby" {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("no state after %d polls", polls)
		}
	}
}

func TestOpenS1MoonrakerAndOrcaSlicerFlow(t *testing.T) {
	mock := startMockGklib(t)
	defer mock.ln.Close()

	tmpDir := t.TempDir()
	gcodeDir := filepath.Join(tmpDir, "gcodes")
	cfgPath := filepath.Join(tmpDir, "printer.cfg")
	_ = os.MkdirAll(gcodeDir, 0755)
	_ = os.WriteFile(cfgPath, []byte("[printer]\nkinematics: corexy\n"), 0644)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	kc := NewKlipperClient("tcp://" + mock.ln.Addr().String())
	srv := &OpenS1Server{
		klipper:    kc,
		camera:     NewCameraService(),
		gcodeDir:   gcodeDir,
		printerCfg: cfgPath,
		startedAt:  time.Now(),
	}
	srv.ws = NewWSHub(srv)
	kc.Start(ctx)

	// Wait until mock gklib connects & polls
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if kc.IsConnected() && len(kc.GetStatusSnapshot()) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !kc.IsConnected() {
		t.Fatal("KlipperClient failed to connect to mock gklib")
	}

	srv.settings = NewSettingsStore(t.TempDir())
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoCalibrate = false }) // the print starts at once
	mux := http.NewServeMux()
	srv.registerMoonrakerRoutes(mux)
	srv.registerOpenS1Routes(mux)
	ts := httptest.NewServer(corsMiddleware(mux))
	defer ts.Close()

	// 1. Test Moonraker /server/info
	resp, err := http.Get(ts.URL + "/server/info")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("/server/info failed: %v %v", err, resp)
	}
	var si map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&si)
	resp.Body.Close()
	resMap := si["result"].(map[string]any)
	if resMap["klippy_state"] != "ready" {
		t.Fatalf("expected klippy_state ready, got %v", resMap["klippy_state"])
	}

	// 2. Test OctoPrint /api/version (OrcaSlicer "Test" button — requires text starting with "OctoPrint")
	resp, err = http.Get(ts.URL + "/api/version")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("/api/version failed: %v", err)
	}
	var ver map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&ver)
	resp.Body.Close()
	if !strings.HasPrefix(toString(ver["text"]), "OctoPrint") {
		t.Fatalf("OrcaSlicer requires /api/version text to start with 'OctoPrint', got %q", toString(ver["text"]))
	}

	// 3. Test OrcaSlicer multipart G-code upload + immediate print
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "benchy_orca.gcode")
	_, _ = io.WriteString(fw, "; generated by OrcaSlicer 2.3.0\n; estimated printing time (normal mode) = 42m 15s\n; layer_height = 0.2\n; filament used [mm] = 3850.5\nG28\nG1 X10 Y10\n")
	_ = mw.WriteField("print", "true")
	mw.Close()

	resp, err = http.Post(ts.URL+"/server/files/upload", mw.FormDataContentType(), &body)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload failed: %v status=%v", err, resp)
	}
	var upResp map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&upResp)
	resp.Body.Close()
	if upResp["print_started"] != true {
		t.Fatalf("expected print_started=true, got %v", upResp)
	}
	if !strings.Contains(mock.lastCmd(), `SDCARD_PRINT_FILE FILENAME="benchy_orca.gcode"`) {
		t.Fatalf("unexpected start print gcode: %q", mock.lastCmd())
	}

	// 4. Test metadata extraction
	resp, err = http.Get(ts.URL + "/server/files/metadata?filename=benchy_orca.gcode")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("metadata failed: %v", err)
	}
	var metaResp struct {
		Result GcodeFileInfo `json:"result"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&metaResp)
	resp.Body.Close()
	if metaResp.Result.EstimatedTime != 42*60+15 || metaResp.Result.LayerHeight != 0.2 {
		t.Fatalf("metadata mismatch: %+v", metaResp.Result)
	}

	// 5. Test Emergency Stop
	resp, err = http.Post(ts.URL+"/printer/emergency_stop", "application/json", nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("emergency_stop failed: %v", err)
	}
	resp.Body.Close()
	if mock.lastCmd() != "EMERGENCY_STOP" {
		t.Fatalf("expected EMERGENCY_STOP, got %q", mock.lastCmd())
	}

	// 6. Test Privacy Audit endpoint
	resp, err = http.Get(ts.URL + "/opens1/privacy")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("privacy audit failed: %v", err)
	}
	var priv map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&priv)
	resp.Body.Close()
	if priv["zero_cloud_verified"] != true {
		t.Fatalf("expected zero_cloud_verified=true, got %v", priv)
	}
}

func TestOpenS1WiFiOTAAndRollback(t *testing.T) {
	otaDir := t.TempDir()
	ota := NewOTAManager(otaDir)
	restarted := false
	ota.restartFunc = func() { restarted = true; ota.end() } // here nothing restarts

	srv := &OpenS1Server{
		klipper:   NewKlipperClient("tcp://127.0.0.1:1"),
		camera:    NewCameraService(),
		ota:       ota,
		gcodeDir:  t.TempDir(),
		startedAt: time.Now(),
	}
	srv.ws = NewWSHub(srv)

	mux := http.NewServeMux()
	srv.registerOTARoutes(mux)
	ts := httptest.NewServer(corsMiddleware(mux))
	defer ts.Close()

	// Seed an initial valid ARMv7 ELF header binary
	makeFakeARMELF := func(tag byte) []byte {
		b := make([]byte, 128)
		copy(b[0:4], []byte{0x7f, 'E', 'L', 'F'})
		b[4] = 1   // ELF32
		b[5] = 1   // Little-endian
		b[18] = 40 // EM_ARM
		b[64] = tag
		return b
	}
	origBin := makeFakeARMELF(0xAA)
	_ = os.WriteFile(filepath.Join(otaDir, "opens1-daemon"), origBin, 0755)

	// 1. Reject non-ELF garbage payload
	resp, err := http.Post(ts.URL+"/opens1/ota/binary", "application/octet-stream", bytes.NewReader([]byte("not an elf")))
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-ELF, got err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	// 2. Reject SHA-256 mismatch
	newBin := makeFakeARMELF(0xBB)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/opens1/ota/binary", bytes.NewReader(newBin))
	req.Header.Set("X-OpenS1-SHA256", "0000000000000000000000000000000000000000000000000000000000000000")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for SHA mismatch, got err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	// 3. Apply valid ARMv7 ELF binary over Wi-Fi OTA
	resp, err = http.Post(ts.URL+"/opens1/ota/binary", "application/octet-stream", bytes.NewReader(newBin))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for valid OTA binary, got err=%v status=%v", err, resp)
	}
	resp.Body.Close()
	if !restarted {
		t.Fatal("expected OTA restart hook to trigger")
	}
	got, _ := os.ReadFile(filepath.Join(otaDir, "opens1-daemon"))
	if !bytes.Equal(got, newBin) {
		t.Fatal("updated binary content mismatch")
	}
	if _, err := os.Stat(filepath.Join(otaDir, ".ota_pending")); err != nil {
		t.Fatal("expected .ota_pending flag to be created for watchdog auto-rollback")
	}

	// 4. Verify rollback restores original binary cleanly
	resp, err = http.Post(ts.URL+"/opens1/ota/rollback", "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("rollback failed: %v status=%v", err, resp)
	}
	resp.Body.Close()
	restored, _ := os.ReadFile(filepath.Join(otaDir, "opens1-daemon"))
	if !bytes.Equal(restored, origBin) {
		t.Fatal("rollback did not restore original binary")
	}
}

func TestTouchCanvasRendering(t *testing.T) {
	c := NewCanvas(800, 480)
	for _, th := range []Theme{ThemeDark, ThemeLight} {
		c.Clear(th.Bg)
		c.FillRoundRect(20, 20, 220, 120, 8, th.Surface)
		c.StrokeRoundRect(20, 20, 220, 120, 8, th.Border)
		c.DrawTTF(34, 34, FontLG, "Kobra S1 · OpenS1", th.Text)
		c.DrawBtnIcon(Rect{30, 70, 150, 38}, "save", "Save Config", th.PrimaryBg, th.PrimaryBg, th.PrimaryText, FontSMBold, false)
	}
	for _, icon := range []string{"logo", "home", "folder", "move", "spool", "flame", "sliders", "sun", "moon", "bulb", "shield", "check", "play", "pause", "stop", "wifi", "usb", "refresh", "trash", "close", "save", "fan", "chevron_right", "arrow_left", "layers", "power"} {
		mask := c.assets.getSVGMask(icon, 20)
		if mask == nil {
			t.Fatalf("SVG icon %q failed to parse/rasterize", icon)
		}
		c.DrawSVG(50, 50, 20, icon, ThemeDark.Text)
	}
	rot := make([]byte, 800*480*4)
	c.RenderRotated180(rot, 800*4, 4)
	off := (479*800 + 799) * 4
	// BGRA rotated check against ThemeLight.Bg
	if rot[off+0] != ThemeLight.Bg.B || rot[off+1] != ThemeLight.Bg.G || rot[off+2] != ThemeLight.Bg.R {
		t.Fatalf("rotation/BGRA check failed: got BGR=(%d,%d,%d)", rot[off], rot[off+1], rot[off+2])
	}
}

func TestMDNSBonjourResponsePacket(t *testing.T) {
	svcs := getMDNSServices()
	pkt := buildServiceResponse(0, svcs[0], [4]byte{192, 168, 254, 132}, false)
	if len(pkt) < 60 {
		t.Fatalf("mDNS response too short: %d", len(pkt))
	}
	if !bytes.Contains(pkt, []byte("version=1.9.0")) || !bytes.Contains(pkt, []byte("opens1")) {
		t.Fatalf("mDNS packet missing expected OrcaSlicer TXT/host records")
	}
	name, _, ok := decodeDNSName(pkt, 12)
	if !ok || name != "_octoprint._tcp.local." {
		t.Fatalf("unexpected answer name: ok=%v name=%q", ok, name)
	}
}

func TestExcludeObjectAndAdaptiveMesh(t *testing.T) {
	dir := t.TempDir()
	gcPath := filepath.Join(dir, "multi_plate.gcode")
	gc := `; generated by OrcaSlicer 2.3.0
EXCLUDE_OBJECT_DEFINE NAME=Bracket_A CENTER=75.0,80.0 POLYGON=[[60.0,65.0],[90.0,65.0],[90.0,95.0],[60.0,95.0]]
EXCLUDE_OBJECT_DEFINE NAME=Bracket_B CENTER=140.0,120.0 POLYGON=[[125.0,105.0],[155.0,105.0],[155.0,135.0],[125.0,135.0]]
G28
G1 X60 Y65 E1.0
`
	if err := os.WriteFile(gcPath, []byte(gc), 0644); err != nil {
		t.Fatal(err)
	}
	fp := ParseGcodeFootprint(gcPath, "multi_plate.gcode")
	if !fp.HasBounds || len(fp.Objects) != 2 {
		t.Fatalf("expected 2 objects with bounds, got %+v", fp)
	}
	if fp.MinX != 60 || fp.MaxX != 155 || fp.MinY != 65 || fp.MaxY != 135 {
		t.Fatalf("unexpected bounds: %+v", fp)
	}
	cmd, plan := BuildAdaptiveMeshPlan(fp, 9)
	if !strings.Contains(cmd, "MESH_MIN=52.0,57.0") || !strings.Contains(cmd, "MESH_MAX=167.0,240.0") || !strings.Contains(cmd, "PROBE_COUNT=5,8") {
		t.Fatalf("the part and the purge line behind it must be measured: %q plan=%+v", cmd, plan)
	}

	// Settings store round-trip
	st := NewSettingsStore(dir)
	st.Update(func(s *OpenS1Settings) {
		s.AdaptiveMeshEnabled = true
		s.AceFlushMultiplier = 0.75
	})
	st2 := NewSettingsStore(dir)
	got := st2.Get()
	if !got.AdaptiveMeshEnabled || got.AceFlushMultiplier != 0.75 {
		t.Fatalf("settings did not persist: %+v", got)
	}
}

func TestCalibrationAndSpeedModes(t *testing.T) {
	gc, pct, norm := BuildSpeedModeGcode("silent")
	if pct != 50 || norm != "silent" || gc != "M220 S50" {
		t.Fatalf("silent mode mismatch: gc=%q pct=%d norm=%q", gc, pct, norm)
	}
	gc2, pct2, norm2 := BuildSpeedModeGcode("ludicrous")
	if pct2 != 150 || norm2 != "ludicrous" || gc2 != "M220 S150" {
		t.Fatalf("ludicrous mode mismatch: gc=%q pct=%d norm=%q", gc2, pct2, norm2)
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "printer.cfg")
	sampleCfg := "[flow_calibration]\npa_min: 0.015\npa_min_nozzled_comp: 0.01 #0.6mm=0.005\n[input_shaper]\nshaper_freq_x: 60.0\n"
	_ = os.WriteFile(cfgPath, []byte(sampleCfg), 0644)
	changed, err := Apply06mmNozzlePAFix(cfgPath)
	if err != nil || !changed {
		t.Fatalf("0.6mm PA fix failed: changed=%v err=%v", changed, err)
	}
	after, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(after), "pa_min_nozzled_comp: 0.005") {
		t.Fatalf("expected 0.005 in patched config, got: %s", string(after))
	}
}

func TestFullMuxRegistrationNoRouteConflicts(t *testing.T) {
	dir := t.TempDir()
	srv := &OpenS1Server{
		klipper:    NewKlipperClient("tcp://127.0.0.1:1"),
		camera:     NewCameraService(),
		ota:        NewOTAManager(dir),
		settings:   NewSettingsStore(dir),
		gcodeDir:   dir,
		printerCfg: filepath.Join(dir, "printer.cfg"),
		startedAt:  time.Now(),
	}
	srv.ws = NewWSHub(srv)
	srv.vision = NewVisionService(srv, dir)
	srv.hms = NewHMSService(srv, dir)

	mux := http.NewServeMux()
	// Must NEVER panic with duplicate route pattern registration!
	srv.registerAllRoutes(mux)
}

func TestMJPEGAVIAndLocalCVDetector(t *testing.T) {
	makeJPEG := func(noisy bool) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 320, 180))
		for y := 0; y < 180; y++ {
			for x := 0; x < 320; x++ {
				v := uint8(120)
				if noisy && ((x*7+y*13)%3 == 0) {
					v = 250
				} else if noisy {
					v = 15
				}
				img.SetRGBA(x, y, color.RGBA{v, v, v, 255})
			}
		}
		var b bytes.Buffer
		_ = jpeg.Encode(&b, img, &jpeg.Options{Quality: 80})
		return b.Bytes()
	}
	smoothJPG := makeJPEG(false)
	spaghettiJPG := makeJPEG(true)

	// 1. Test RIFF MJPEG AVI muxer
	aviPath := filepath.Join(t.TempDir(), "test.avi")
	w, err := newMJPEGAVIWriter(aviPath, 320, 180, 24)
	if err != nil {
		t.Fatal(err)
	}
	_ = w.WriteFrame(smoothJPG)
	_ = w.WriteFrame(spaghettiJPG)
	n, err := w.Close()
	if err != nil || n != 2 {
		t.Fatalf("AVI write failed: n=%d err=%v", n, err)
	}
	aviBytes, _ := os.ReadFile(aviPath)
	if !bytes.HasPrefix(aviBytes, []byte("RIFF")) || !bytes.Contains(aviBytes, []byte("MJPG")) || !bytes.Contains(aviBytes, []byte("idx1")) {
		t.Fatalf("AVI header/index malformed (len=%d)", len(aviBytes))
	}

	// 2. Test local CV edge density & frame delta
	m1, g1, err := AnalyzeFrameCV(smoothJPG, nil)
	if err != nil {
		t.Fatal(err)
	}
	m2, _, err := AnalyzeFrameCV(spaghettiJPG, g1)
	if err != nil {
		t.Fatal(err)
	}
	if m2.EdgeDensity <= m1.EdgeDensity+20 || m2.FrameDelta <= 10 {
		t.Fatalf("CV failed to distinguish spaghetti from smooth frame: smooth=%+v spaghetti=%+v", m1, m2)
	}
}

func TestHMSMaintenanceAndAlerts(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "printer.cfg")
	_ = os.WriteFile(cfgPath, []byte("[extruder]\nnozzle_diameter: 0.6\n[flow_calibration]\npa_min_nozzled_comp: 0.01\n[input_shaper]\nshaper_freq_x: 60.0\nshaper_freq_y: 60.0\n"), 0644)

	srv := &OpenS1Server{
		klipper:    NewKlipperClient("tcp://127.0.0.1:1"),
		camera:     NewCameraService(),
		settings:   NewSettingsStore(dir),
		printerCfg: cfgPath,
	}
	hms := NewHMSService(srv, dir)
	srv.hms = hms

	res := hms.Evaluate()
	alerts, _ := res["alerts"].([]HMSAlert)
	has06 := false
	for _, a := range alerts {
		if a.Code == "HMS-0501" {
			has06 = true
		}
	}
	if !has06 {
		t.Fatalf("expected HMS-0501 advisory for 0.6mm nozzle, got %+v", alerts)
	}

	hms.mu.Lock()
	hms.stats.TotalPrintHours = 120
	hms.mu.Unlock()
	hms.MarkServiced("xy_rods_clean")
	hms2 := NewHMSService(srv, dir)
	if hms2.stats.LastServiceHours["xy_rods_clean"] != 120 {
		t.Fatalf("maintenance service mark did not persist: %+v", hms2.stats)
	}
}

func TestBedMeshGridSizes5to9(t *testing.T) {
	for _, sz := range []int{5, 6, 7, 8, 9} {
		cmd, alg, norm := BuildGridMeshGcode(sz)
		if norm != sz {
			t.Fatalf("expected %d, got %d", sz, norm)
		}
		if sz >= 6 && alg != "bicubic" {
			t.Fatalf("expected bicubic for %dx%d, got %s", sz, sz, alg)
		}
		if !strings.Contains(cmd, "ROUND_PROBE_COUNT=") || !strings.Contains(cmd, "PROBE_COUNT=") {
			t.Fatalf("unexpected mesh cmd: %s", cmd)
		}
	}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "printer.cfg")
	_ = os.WriteFile(cfgPath, []byte("[bed_mesh]\nprobe_count:5,5\nalgorithm:lagrange\n"), 0644)
	if err := ApplyMeshGridToConfig(cfgPath, 9); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(got), "probe_count: 9,9") || !strings.Contains(string(got), "algorithm: bicubic") {
		t.Fatalf("expected 9,9 bicubic in printer.cfg, got:\n%s", string(got))
	}
}
