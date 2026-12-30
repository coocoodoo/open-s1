package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func getJSON(t *testing.T, url string) map[string]any {
	t.Helper()
	r, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(r.Body).Decode(&out)
	return out
}

func fakeDisk(t *testing.T, free uint64) {
	old := diskUsage
	diskUsage = func(string) (uint64, uint64, bool) { return 8 << 30, free, true }
	t.Cleanup(func() { diskUsage = old })
}

func TestOnlyNewestAndOpenedFilesGetPreviews(t *testing.T) {
	oldAhead, oldOpened := previewAhead, previewOpened
	previewAhead, previewOpened = 3, 2
	defer func() { previewAhead, previewOpened = oldAhead, oldOpened }()
	srv, eng, url := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	for i := 0; i < 9; i++ {
		full := writeGcode(t, eng, fmt.Sprintf("f%d.gcode", i), boxGcode(3))
		at := time.Now().Add(-time.Duration(i) * time.Hour)
		_ = os.Chtimes(full, at, at)
	}
	var order []string
	srv.preview.bake = func(_ context.Context, gcode, out string) error {
		order = append(order, filepath.Base(gcode))
		return BakePreview(gcode, out)
	}
	bake := func() {
		for srv.preview.bakeNext(context.Background()) {
		}
	}
	bake()
	if got := strings.Join(order, " "); got != "f0.gcode f1.gcode f2.gcode" {
		t.Fatalf("prepared %s", got)
	}
	// An opened file goes first, and only the last few opened ones stay.
	for _, name := range []string{"f8.gcode", "f7.gcode", "f6.gcode"} {
		order = nil
		getJSON(t, url+"/opens1/preview?filename="+name)
		bake()
		if len(order) != 1 || order[0] != name {
			t.Fatalf("opened %s, prepared %v", name, order)
		}
	}
	if srv.preview.Ready(srv.preview.KeyFor("f8.gcode")) || !srv.preview.Ready(srv.preview.KeyFor("f6.gcode")) || !srv.preview.Ready(srv.preview.KeyFor("f0.gcode")) {
		t.Fatal("wrong previews kept")
	}
	if n, _ := filepath.Glob(filepath.Join(srv.preview.dir, "*.json")); len(n) != 5 {
		t.Fatalf("%d previews on disk", len(n))
	}
	// Nothing is prepared when the storage is nearly full, and clearing removes everything.
	fakeDisk(t, 50*mb)
	post(t, url+"/opens1/storage/clear-previews", "{}")
	bake()
	if left, _ := os.ReadDir(srv.preview.dir); len(left) != 0 || srv.preview.Ready(srv.preview.KeyFor("f0.gcode")) {
		t.Fatalf("%d files left", len(left))
	}
}

// A browser that stops reading, for example on a sleeping laptop, must not hold up the printer.
func TestSleepingBrowserDoesNotStallUpdates(t *testing.T) {
	srv, _, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	addr := strings.TrimPrefix(ts.URL, "http://")
	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.(*net.TCPConn).SetReadBuffer(1024)
		fmt.Fprintf(c, "GET /websocket HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n", addr)
	}
	waitFor(t, "websocket clients", func() bool { return srv.ws.count() == 3 })
	big := map[string]any{"text": strings.Repeat("x", 200000)}
	begin := time.Now()
	for i := 0; i < 200; i++ {
		srv.ws.BroadcastStatus(big)
	}
	if d := time.Since(begin); d > 2*time.Second {
		t.Fatalf("200 updates took %s", d)
	}
	waitFor(t, "dead clients to be dropped", func() bool { return srv.ws.count() == 0 })
}

func TestPrintsAreNotKilledByAccident(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "a.gcode"}, nil)
	for _, p := range []string{"/machine/reboot", "/machine/shutdown", "/printer/restart", "/printer/firmware_restart", "/opens1/ota/binary", "/opens1/ota/bundle", "/opens1/ota/rollback", "/opens1/restore-stock"} {
		if code, out := post(t, ts.URL+p, "{}"); code != http.StatusConflict || out["print_active"] != true {
			t.Errorf("%s: %d %v", p, code, out)
		}
	}
	if _, out := post(t, ts.URL+"/opens1/hms/fix", `{"action":"firmware_restart"}`); out["print_active"] != true {
		t.Errorf("health page: %v", out)
	}
	if eng.called("gcode/firmware_restart") {
		t.Fatal("the engine was restarted")
	}
	if code, _ := post(t, ts.URL+"/printer/firmware_restart?force=1", "{}"); code != 200 || !eng.called("gcode/firmware_restart") {
		t.Fatal("the user must be able to insist")
	}
}

func TestResumeAfterPowerCut(t *testing.T) {
	srv, eng, url := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "part.gcode", boxGcode(4))
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	ask := func() any {
		srv.resume.asked = time.Time{}
		srv.tickResume()
		return getJSON(t, url+"/opens1/state")["resume"]
	}
	if got := ask(); got != nil {
		t.Fatalf("offered %v without a record", got)
	}
	record := func(path string) {
		eng.mu.Lock()
		eng.record = map[string]any{"hasResume": 1, "gcodePath": path, "progress": 0.51, "printTime": 5400.0, "total_layer": 160, "current_layer": 82}
		eng.mu.Unlock()
	}
	record("/gone/deleted.gcode")
	if got := ask(); got != nil {
		t.Fatalf("offered a file that is gone: %v", got)
	}
	record(filepath.ToSlash(filepath.Join(eng.gcodeDir, "part.gcode")))
	got, _ := ask().(map[string]any)
	if got["file"] != "part.gcode" || got["layer"] != 82.0 || got["progress"] != 0.51 {
		t.Fatalf("offer %v", got)
	}
	if code, out := post(t, url+"/opens1/resume", "{}"); code != 400 {
		t.Fatalf("an unclear answer was taken: %v", out)
	}
	if code, out := post(t, url+"/opens1/resume", `{"resume":true}`); code != 200 {
		t.Fatalf("%v", out)
	}
	if !strings.Contains(eng.sent(), "SDCARD_RESUME_PRINT enable=1") || ask() != nil {
		t.Fatalf("sent %s", eng.sent())
	}

	// After any print since the start, a leftover record is not a power cut.
	srv.resume = resumeOffer{}
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "part.gcode"}, nil)
	srv.tickResume()
	record("part.gcode")
	setPrintState(srv, eng, map[string]any{"state": "cancelled", "filename": "part.gcode"}, nil)
	if got := ask(); got != nil {
		t.Fatalf("offered after a cancelled print: %v", got)
	}
	if code, _ := post(t, url+"/opens1/resume", `{"resume":true}`); code != http.StatusConflict {
		t.Fatal("resumed without an offer")
	}
}

func TestTheLoopLooksForInterruptedPrintsAndKeepsTheHistory(t *testing.T) {
	srv, eng, _ := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	srv.history = NewHistoryService(srv, t.TempDir())
	writeGcode(t, eng, "part.gcode", boxGcode(4))
	for srv.preview.bakeNext(context.Background()) {
	}
	eng.mu.Lock()
	eng.record = map[string]any{"hasResume": 1, "gcodePath": "part.gcode", "progress": 0.5}
	eng.mu.Unlock()
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	done := make(chan struct{})
	srv.startJobTicker(done)
	waitFor(t, "the offer", func() bool { return srv.resumeInfo() != nil })
	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "part.gcode"}, nil)
	waitFor(t, "the history entry with its picture", func() bool { l := srv.history.list(); return len(l) == 1 && l[0].Picture })
	close(done)
}

// Seen on the printer on 2026-12-28: the flow test was in the history with "6 of 0 layers". The
// engine had counted the layers as they came, but not how many the file has.
func TestTheHistoryKnowsTheLayersOfAFileTheEngineDidNotCount(t *testing.T) {
	srv, eng, _ := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	srv.history = NewHistoryService(srv, t.TempDir())
	writeGcode(t, eng, "pads.gcode", boxGcode(4))
	for srv.preview.bakeNext(context.Background()) {
	}
	state := func(st, file string, layer float64) {
		setPrintState(srv, eng, map[string]any{"state": st, "filename": file, "print_duration": 60.0, "total_duration": 90.0, "filament_used": 100.0}, map[string]any{"current_layer": layer, "total_layer": 0.0})
		srv.history.tick()
	}
	state("printing", "pads.gcode", 1)
	state("printing", "pads.gcode", 3)
	if l := srv.history.list(); len(l) != 1 || l[0].Layer != 3 || l[0].Layers != 4 {
		t.Fatalf("while it prints: %+v", l)
	}
	state("complete", "pads.gcode", 0)
	srv.history.pictures.Wait()
	if l := srv.history.list(); l[0].Status != "completed" || l[0].Layer != 4 || l[0].Layers != 4 {
		t.Errorf("when it is done: %+v", l[0])
	}
}

func TestHistoryRecordsHowPrintsEnd(t *testing.T) {
	srv, eng, url := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	dir := t.TempDir()
	srv.history = NewHistoryService(srv, dir)
	writeGcode(t, eng, "part.gcode", boxGcode(4))
	for srv.preview.bakeNext(context.Background()) {
	}
	state := func(st, file string, secs float64) {
		setPrintState(srv, eng, map[string]any{"state": st, "filename": file, "print_duration": secs, "total_duration": secs + 300, "filament_used": secs * 5}, map[string]any{"current_layer": 2.0, "total_layer": 4.0})
		srv.history.tick()
	}
	state("printing", "part.gcode", 10)
	waitFor(t, "picture", func() bool { return srv.history.list()[0].Picture })
	state("printing", "part.gcode", 900)
	state("standby", "", 0) // for a moment, before it says how it ended
	state("standby", "", 0)
	if l := srv.history.list(); l[0].Status != jobRunning {
		t.Fatalf("decided too early: %+v", l[0])
	}
	state("complete", "part.gcode", 0) // the engine has cleared its counters
	state("printing", "gone.gcode", 50)
	state("cancelled", "", 0)
	state("printing", "part.gcode", 70)

	jobs := srv.history.list()
	if len(jobs) != 3 || jobs[2].Status != "completed" || jobs[2].Printed != 900 || jobs[2].Layer != 4 || !jobs[2].Exists || jobs[1].Status != "cancelled" || jobs[1].Exists || jobs[0].Status != jobRunning {
		t.Fatalf("%+v", jobs)
	}
	// The daemon restarts during a print: the same entry goes on. After a power cut it does not.
	// The pictures of the history that ends here are done first: on the printer the program that
	// made them is gone by then. Here one of them saved the file in the moment the next history
	// read it, which Windows answers with "access denied", and that history started empty: one
	// run in forty failed.
	srv.history.pictures.Wait()
	srv.history = NewHistoryService(srv, dir)
	state("printing", "part.gcode", 80)
	if jobs = srv.history.list(); len(jobs) != 3 || jobs[0].Status != jobRunning || jobs[0].Printed != 80 {
		t.Fatalf("%+v", jobs)
	}
	srv.history = NewHistoryService(srv, dir)
	state("standby", "", 0)
	if jobs = srv.history.list(); jobs[0].Status != "interrupted" {
		t.Fatalf("%+v", jobs[0])
	}

	r, err := http.Get(url + "/opens1/history/picture/" + jobs[2].ID + ".png")
	if err != nil || r.StatusCode != 200 {
		t.Fatal(err, r.StatusCode)
	}
	img, _, err := image.Decode(r.Body)
	r.Body.Close()
	if err != nil || img.Bounds().Dx() != 128 {
		t.Fatal(err)
	}
	mk := getJSON(t, url+"/server/history/list")["result"].(map[string]any)
	if mk["count"] != 3.0 || mk["jobs"].([]any)[0].(map[string]any)["status"] != "klippy_shutdown" {
		t.Fatalf("%v", mk)
	}
	req, _ := http.NewRequest("DELETE", url+"/opens1/history?id=all", nil)
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != 200 || len(srv.history.list()) != 0 {
		t.Fatal("history not cleared")
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "history")); len(left) != 0 {
		t.Fatalf("%d pictures left", len(left))
	}
}

func TestInterruptedTimelapseIsRepaired(t *testing.T) {
	srv, _, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	var pic bytes.Buffer
	_ = jpeg.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 64, 48)), nil)
	cut := filepath.Join(srv.vision.dir, "tl_cut.avi")
	w, err := newMJPEGAVIWriter(cut, 1280, 720, 24)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		_ = w.WriteFrame(pic.Bytes())
	}
	_, _ = w.f.Write([]byte("00dc\xff\xff\x00\x00" + strings.Repeat("half a frame", 40))) // the power went off here
	w.f.Close()
	empty := filepath.Join(srv.vision.dir, "tl_empty.avi")
	_ = os.WriteFile(empty, make([]byte, 224), 0644)

	srv.vision.repairInterrupted()
	b, _ := os.ReadFile(cut)
	if string(b[:4]) != "RIFF" || int(binary.LittleEndian.Uint32(b[4:]))+8 != len(b) || !bytes.Contains(b, []byte("idx1")) || bytes.Contains(b, []byte("half a frame")) {
		t.Fatal("not a complete file")
	}
	if n, wd := binary.LittleEndian.Uint32(b[48:]), binary.LittleEndian.Uint32(b[64:]); n != 5 || wd != 64 {
		t.Fatalf("%d frames, %d wide", n, wd)
	}
	if fileExists(empty) {
		t.Fatal("the empty recording should be gone")
	}
	srv.vision.repairInterrupted() // a complete file is left alone
	if again, _ := os.ReadFile(cut); !bytes.Equal(b, again) {
		t.Fatal("changed a complete file")
	}
}

func TestTimelapseTakesOnePicturePerLayer(t *testing.T) {
	step := func(used, layer, layers, pos, size float64) int {
		return timelapseStep(map[string]any{"filament_used": used}, map[string]any{"current_layer": layer, "total_layer": layers, "file_position": pos, "file_size": size})
	}
	if step(0, 0, 160, 10, 1000) != 0 {
		t.Fatal("no pictures while heating")
	}
	count := func(layers int) int {
		seen := map[int]bool{}
		for l := 1; l <= layers; l++ {
			seen[step(5, float64(l), float64(layers), 0, 0)] = true
		}
		return len(seen)
	}
	if count(160) != 160 || count(299) != 299 || count(900) > timelapseFrames || count(900) < 200 {
		t.Fatal(count(160), count(299), count(900))
	}
	if step(5, 0, 0, 500, 1000) != 76 {
		t.Fatal("a file without layer marks follows the progress")
	}
}

func TestStorageIsGuarded(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	fakeDisk(t, 30*mb)
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	f, _ := m.CreateFormFile("file", "big.gcode")
	_, _ = f.Write([]byte(strings.Repeat("G1 X1\n", 1000)))
	m.Close()
	r, err := http.Post(ts.URL+"/server/files/upload", m.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if r.StatusCode != http.StatusInsufficientStorage || !strings.Contains(string(msg), "30 MB are free") {
		t.Fatalf("%d %s", r.StatusCode, msg)
	}
	srv.vision.ensureRecording("a.gcode", 24)
	if srv.vision.writer != nil {
		t.Fatal("recording with a full disk")
	}
	if h := getJSON(t, ts.URL+"/opens1/hms"); !strings.Contains(fmt.Sprint(h["alerts"]), "Only 30 MB left") {
		t.Fatalf("no warning: %v", h["alerts"])
	}
	left := filepath.Join(eng.gcodeDir, ".upload_123.tmp")
	_ = os.WriteFile(left, []byte("x"), 0644)
	removeStaleUploads(eng.gcodeDir)
	if fileExists(left) {
		t.Fatal("the broken upload is still there")
	}
}

func TestWifiGoesBackWhenItCannotConnect(t *testing.T) {
	if cfg, err := buildWPAConfig(`Caf\u00e9 "5G"`, `p"ss\word1`, false); err != nil || !strings.Contains(cfg, `psk="p"ss\word1"`) || strings.Contains(cfg, "5G") {
		t.Fatalf("%v\n%s", err, cfg)
	}
	for _, bad := range [][2]string{{"", "12345678"}, {"net", "short"}, {"net", "line\nbreak1"}, {strings.Repeat("x", 33), "12345678"}} {
		if _, err := buildWPAConfig(bad[0], bad[1], false); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	path := filepath.Join(t.TempDir(), "wpa.conf")
	_ = os.WriteFile(path, []byte("old"), 0600)
	tries := 0
	if err := switchWifi(path, "new", func() { tries++ }, func() (bool, error) { return false, nil }, 60*time.Millisecond); err == nil || tries != 2 {
		t.Fatal(err, tries)
	}
	if b, _ := os.ReadFile(path); string(b) != "old" {
		t.Fatalf("left with %q", b)
	}
	if err := switchWifi(path, "new", func() {}, func() (bool, error) { return true, nil }, time.Second); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "new" {
		t.Fatalf("left with %q", b)
	}
}

func TestClockAndConfigChecks(t *testing.T) {
	srv, _, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	if _, ok := srv.localNow(); ok {
		t.Fatal("the time zone cannot be known yet")
	}
	post(t, ts.URL+"/opens1/time", fmt.Sprintf(`{"unix":%d,"offset":-300}`, time.Now().Unix()))
	now, ok := srv.localNow()
	if want := time.Now().UTC().Add(-5 * time.Hour).Format("15:04"); !ok || now.Format("15:04") != want {
		t.Fatal(now, want)
	}
	post(t, ts.URL+"/opens1/time", `{"unix":1,"offset":99999}`)
	if srv.settings.Get().UTCOffsetMin != -300 {
		t.Fatal("took a nonsense offset")
	}

	full := "[printer]\n[mcu]\n[extruder]\n[virtual_sdcard]\n"
	_ = os.WriteFile(srv.printerCfg, []byte(full), 0644)
	for _, body := range []string{"", "Loading", "[printer]\n[mcu]\n"} {
		b, _ := json.Marshal(map[string]string{"content": body})
		if code, _ := post(t, ts.URL+"/opens1/config", string(b)); code == 200 {
			t.Errorf("saved %q as printer.cfg", body)
		}
	}
	if b, _ := os.ReadFile(srv.printerCfg); string(b) != full {
		t.Fatal("printer.cfg was damaged")
	}
	b, _ := json.Marshal(map[string]string{"content": full + "[fan]\n"})
	if code, out := post(t, ts.URL+"/opens1/config", string(b)); code != 200 {
		t.Fatal(out)
	}
}

func TestMetadataIsStillRead(t *testing.T) {
	var info GcodeFileInfo
	p := filepath.Join(t.TempDir(), "a.gcode")
	_ = os.WriteFile(p, []byte("; generated by OrcaSlicer 2.3\n; thumbnail begin 32x32 8\n; QUJD\n; REVG\n; thumbnail end\n; total layer number: 160\nG1 X1\n; filament used [mm] = 5012.40\n; estimated printing time (normal mode) = 3h 16m 5s\n; first_layer_height = 0.3\n; layer_height = 0.2\n"), 0644)
	enrichGcodeMetadata(p, &info, true)
	if info.EstimatedTime != 11765 || info.FilamentTotal != 5012.4 || info.LayerHeight != 0.2 || info.FirstLayerH != 0.3 || info.LayerCount != 160 || info.ThumbnailB64 != "QUJDREVG" || !strings.HasPrefix(info.Slicer, "OrcaSlicer") {
		t.Fatalf("%+v", info)
	}
}
