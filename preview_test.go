package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// boxGcode prints a 40 x 20 mm box with a purge line that must not appear in the model.
func boxGcode(layers int) string {
	var b strings.Builder
	b.WriteString("G9111 bedTemp=60 extruderTemp=210\nM83\nT0\n;TYPE:Custom\nG1 X10 Y255 F3000\nG1 X200 Y255 E5\n")
	for l := 1; l <= layers; l++ {
		z := 0.2 * float64(l)
		fmt.Fprintf(&b, ";LAYER_CHANGE\n;Z:%.1f\n;HEIGHT:0.2\nG1 Z%.1f F600\nG1 X100 Y100 F9000\n;TYPE:Outer wall\n;WIDTH:0.6\n", z, z)
		b.WriteString("G1 X120 Y100 E1\nG1 X140 Y100 E1\nG1 X140 Y120 E1\nG1 X100 Y120 E1\nG1 X100 Y100 E1\n")
		b.WriteString(";TYPE:Sparse infill\nG1 X102 Y102 F9000\nG1 X138 Y118 E1\n")
	}
	b.WriteString("; filament_colour = #26A69A\n; filament_type = PLA\n")
	return b.String()
}

func TestPreviewModelHoldsOnlyThePart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "box.gcode")
	_ = os.WriteFile(path, []byte(boxGcode(5)), 0644)
	m, err := ParsePreview(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Layers) != 5 || len(m.Runs) != 10 {
		t.Fatalf("layers %d runs %d", len(m.Layers), len(m.Runs))
	}
	if m.Min != [3]float64{100, 100, 0} || m.Max != [3]float64{140, 120, 1} {
		t.Fatalf("size %v %v: the purge line or a travel move got in", m.Min, m.Max)
	}
	// The straight wall made of two moves is stored as one: 5 corners per wall, 2 per infill line.
	if m.points() != 5*(5+2) {
		t.Fatalf("points %d", m.points())
	}
	if m.Runs[0].Type != ptOuterWall || m.Runs[0].Width != 60 || m.Runs[1].Type != ptSparseInfill {
		t.Fatalf("runs %+v", m.Runs[:2])
	}
	if len(m.Colors) != 1 || m.Colors[0] != [3]int{0x26, 0xA6, 0x9A} {
		t.Fatalf("colors %v", m.Colors)
	}
	raw, _ := os.ReadFile(path)
	if at := string(raw[m.Layers[2].Offset:]); !strings.Contains(at[:80], "E1") {
		t.Fatalf("layer offset points at %q", at[:40])
	}
}

func TestPreviewReadsOtherDialects(t *testing.T) {
	parse := func(src string) *PreviewModel {
		t.Helper()
		path := filepath.Join(t.TempDir(), "x.gcode")
		_ = os.WriteFile(path, []byte(src), 0644)
		m, err := ParsePreview(path)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	// Absolute extrusion, no comments at all: layers come from the height.
	m := parse("M82\nG92 E0\nG1 Z0.3\nG1 X10 Y10\nG1 X20 Y10 E1\nG1 X20 Y20 E2\nG1 X30 Y30 E1.5\nG1 Z0.6\nG1 X20 Y10 E3\n")
	if len(m.Layers) != 2 || m.Max[0] != 30 {
		t.Fatalf("absolute: layers %d max %v", len(m.Layers), m.Max)
	}
	if m.Runs[0].Type != ptOuterWall || m.runEnd(0)-m.Runs[0].Start != 3 {
		t.Fatalf("a retraction must end the path: %+v", m.Runs)
	}
	// A half circle of radius 10 around (10, 0) reaches y = -10 or 10 depending on direction.
	m = parse("M83\n;LAYER_CHANGE\n;TYPE:Outer wall\nG1 Z0.2\nG1 X0 Y0\nG2 X20 Y0 I10 J0 E1\n")
	if m.Max[1] < 9.9 || m.Min[1] < -0.1 {
		t.Fatalf("clockwise arc: %v %v", m.Min, m.Max)
	}
	// Relative moves.
	m = parse("M83\n;LAYER_CHANGE\n;TYPE:Outer wall\nG1 X50 Y50 Z0.2\nG91\nG1 X10 E1\nG1 Y5 E1\nG90\n")
	if m.Max[0] != 60 || m.Max[1] != 55 {
		t.Fatalf("relative: %v", m.Max)
	}
	path := filepath.Join(t.TempDir(), "none.gcode")
	_ = os.WriteFile(path, []byte("G28\nM104 S0\n"), 0644)
	if _, err := ParsePreview(path); err == nil {
		t.Fatal("a file without paths must be refused")
	}
}

func TestPreviewFormatMatchesTheBrowserReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "box.gcode")
	_ = os.WriteFile(path, []byte(boxGcode(3)), 0644)
	m, err := ParsePreview(path)
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if _, err := m.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	raw := b.Bytes()
	n := int(binary.LittleEndian.Uint32(raw[8:]))
	if string(raw[:4]) != "OS1M" || n%4 != 0 {
		t.Fatalf("header %q length %d", raw[:4], n)
	}
	var hdr struct{ Layers, Runs, Points int }
	if err := json.Unmarshal(raw[12:12+n], &hdr); err != nil {
		t.Fatal(err)
	}
	if want := 12 + n + hdr.Layers*16 + hdr.Runs*12 + hdr.Points*4; want != len(raw) || hdr.Layers != 3 {
		t.Fatalf("size %d, header describes %d (%+v)", len(raw), want, hdr)
	}
}

func TestLargeModelsLoseHiddenInfillFirst(t *testing.T) {
	m := &PreviewModel{}
	add := func(typ byte, points int) {
		m.Runs = append(m.Runs, previewRun{Start: uint32(m.points()), Type: typ, Width: 60})
		m.Pts = append(m.Pts, make([]int16, points*2)...)
	}
	m.Layers = []previewLayer{{Z: 0.2, Height: 0.2}}
	add(ptOuterWall, 400_000)
	add(ptSparseInfill, 500_000)
	add(ptOuterWall, 10)
	m.reduce()
	if m.points() != 400_010 || len(m.Runs) != 2 || !m.Simplified || m.Runs[1].Start != 400_000 {
		t.Fatalf("points %d runs %+v", m.points(), m.Runs)
	}
}

func TestRenderedImageKnowsItsLayers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "box.gcode")
	_ = os.WriteFile(path, []byte(boxGcode(60)), 0644)
	m, err := ParsePreview(path)
	if err != nil {
		t.Fatal(err)
	}
	img, err := decodePreviewImage(RenderPreview(m).encode())
	if err != nil {
		t.Fatal(err)
	}
	top, bottom, covered := img.H, 0, 0
	for i, a := range img.Alpha {
		if a > 0 {
			covered++
			top, bottom = min(top, i/img.W), max(bottom, i/img.W)
		}
	}
	if covered < img.W*img.H/8 {
		t.Fatalf("only %d pixels drawn", covered)
	}
	rowLayer := func(y int) (hi uint16) {
		for x := 0; x < img.W; x++ {
			hi = max(hi, img.Layer[y*img.W+x])
		}
		return hi
	}
	if rowLayer(bottom-1) > 5 || rowLayer(top+2) != 60 {
		t.Fatalf("bottom layer %d, top layer %d", rowLayer(bottom-1), rowLayer(top+2))
	}
	done, half := img.Paint([][3]int{{0, 200, 0}}, -1), img.Paint([][3]int{{0, 200, 0}}, 30)
	green := func(pix []byte) (n int) {
		for i := 0; i < len(pix); i += 4 {
			if pix[i+3] > 0 && pix[i+1] > pix[i]+30 {
				n++
			}
		}
		return n
	}
	if g, h := green(done.Pix), green(half.Pix); h == 0 || h >= g {
		t.Fatalf("finished %d green pixels, half printed %d", g, h)
	}
}

func newPreviewServer(t *testing.T, status map[string]any) (*OpenS1Server, *fakeEngine, string) {
	srv, eng, ts := newTestServer(t, status)
	srv.preview = NewPreviewService(srv, filepath.Join(filepath.Dir(eng.gcodeDir), "opens1_preview"))
	srv.preview.bake = func(_ context.Context, gcode, out string) error { return BakePreview(gcode, out) }
	if err := os.MkdirAll(srv.preview.dir, 0755); err != nil {
		t.Fatal(err)
	}
	return srv, eng, ts.URL
}

func setPrintState(srv *OpenS1Server, eng *fakeEngine, ps, sd map[string]any) {
	eng.mu.Lock()
	next := map[string]any{}
	for k, v := range eng.status {
		next[k] = v
	}
	next["print_stats"], next["virtual_sdcard"] = ps, sd
	eng.status = next
	eng.mu.Unlock()
	srv.klipper.pollOnce()
}

func TestPreviewIsCachedServedAndCleanedUp(t *testing.T) {
	srv, eng, url := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "box.gcode", boxGcode(4))
	ctx := context.Background()
	for srv.preview.bakeNext(ctx) {
	}
	key := srv.preview.KeyFor("box.gcode")
	if !srv.preview.Ready(key) || srv.preview.Image(key) == nil {
		t.Fatal("no preview")
	}
	if files := srv.listGcodeFiles(); len(files) != 1 || files[0].Preview != key {
		t.Fatalf("file list %+v", files)
	}

	req, _ := http.NewRequest("GET", url+"/opens1/preview/file/"+key+".osm", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Encoding") != "gzip" || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	gz, err := gzip.NewReader(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(gz); string(b[:4]) != "OS1M" {
		t.Fatalf("body %q", b[:4])
	}
	for _, bad := range []string{"../settings.json", "..%2Fsettings.json", key + ".cfg", "x.json"} {
		if r, err := http.Get(url + "/opens1/preview/file/" + bad); err == nil {
			if r.Body.Close(); r.StatusCode == 200 {
				t.Fatalf("%s was served", bad)
			}
		}
	}

	pic := func(q string) []byte {
		r, err := http.Get(url + "/opens1/preview/file/" + key + ".png" + q)
		if err != nil || r.StatusCode != 200 {
			t.Fatal(err, r)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return b
	}
	plain := pic("")
	if bytes.Equal(plain, pic("?colors=00bb31")) || !bytes.Equal(plain, pic("?colors=nonsense")) {
		t.Fatal("the picture must follow the spool colour, and ignore a bad one")
	}

	_ = os.Remove(filepath.Join(eng.gcodeDir, "box.gcode"))
	srv.preview.bakeNext(ctx)
	if left, _ := os.ReadDir(srv.preview.dir); len(left) != 0 {
		t.Fatalf("%d cached files left after deleting the G-code", len(left))
	}
}

func TestPreviewSurvivesPrintPreparation(t *testing.T) {
	srv, eng, _ := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	src := strings.Replace(boxGcode(4), "G9111 bedTemp=60 extruderTemp=210\nM83\nT0\n", "PRINT_START EXTRUDER=210 BED=60\nM83\n", 1)
	writeGcode(t, eng, "box.gcode", src)
	for srv.preview.bakeNext(context.Background()) {
	}
	before := srv.preview.KeyFor("box.gcode")
	if err := srv.startPrintFile("box.gcode"); err != nil {
		t.Fatal(err)
	}
	after := srv.preview.KeyFor("box.gcode")
	if before == after {
		t.Fatal("this file was expected to need preparation")
	}
	if !srv.preview.Ready(after) || srv.preview.Ready(before) {
		t.Fatal("the preview was lost when the file was prepared")
	}
}

func TestPreviewNeverCompetesWithAPrint(t *testing.T) {
	srv, eng, _ := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "box.gcode", boxGcode(4))
	setPrintState(srv, eng, map[string]any{"state": "printing", "filament_used": 12.0}, nil)
	bakes := 0
	srv.preview.bake = func(ctx context.Context, _, _ string) error {
		bakes++
		// The print starts while the bake is running.
		setPrintState(srv, eng, map[string]any{"state": "printing", "filament_used": 1.0}, nil)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			return nil
		}
	}
	if srv.preview.bakeNext(context.Background()) || bakes != 0 {
		t.Fatal("a bake started during a print")
	}
	setPrintState(srv, eng, map[string]any{"state": "standby", "filament_used": 0.0}, nil)
	begin := time.Now()
	if srv.preview.bakeNext(context.Background()) || bakes != 1 || time.Since(begin) > 3*time.Second {
		t.Fatalf("the bake was not stopped by the print (bakes %d, %v)", bakes, time.Since(begin))
	}
	if len(srv.preview.retries) != 0 {
		t.Fatal("yielding to a print must not count as a failure")
	}
}

func TestUnreadableFilesAreTriedOnce(t *testing.T) {
	srv, eng, _ := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "macro.gcode", "G28\nM104 S0\n")
	n := 0
	for srv.preview.bakeNext(context.Background()) {
		if n++; n > 3 {
			t.Fatal("endless retries")
		}
	}
	key := srv.preview.KeyFor("macro.gcode")
	if in, ok := srv.preview.Info(key); !ok || in.Error == "" || srv.preview.Ready(key) {
		t.Fatalf("info %+v %v", in, ok)
	}
}

func TestSavedFirstLayerHeightIsAppliedOncePerPrint(t *testing.T) {
	srv, eng, url := newPreviewServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	count := func() int { return strings.Count(eng.sent(), "Z_ADJUST=-0.050") }
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	srv.tickZTrim()
	step := func(state string, layer int, used float64) {
		setPrintState(srv, eng, map[string]any{"state": state, "filament_used": used, "filename": "a.gcode"}, map[string]any{"current_layer": layer})
		srv.tickZTrim()
	}

	// Correct twice while printing, then save.
	step("printing", 1, 5)
	for i := 0; i < 2; i++ {
		if code, out := post(t, url+"/opens1/zoffset", `{"adjust":-0.025}`); code != 200 {
			t.Fatal(out)
		}
	}
	if _, out := post(t, url+"/opens1/zoffset", `{"save":true}`); out["saved"] != -0.05 || out["unsaved"] != 0.0 {
		t.Fatalf("%v", out)
	}
	if step("printing", 1, 9); count() != 0 {
		t.Fatal("saving must not move the nozzle again in the same print")
	}

	// The engine may still report the old layer number while the next print starts.
	step("complete", 160, 900)
	step("heating", 160, 0)
	if step("printing", 1, 0); count() != 0 {
		t.Fatal("applied before the start sequence finished")
	}
	step("printing", 1, 3)
	step("printing", 1, 4)
	step("printing", 2, 40)
	if count() != 1 {
		t.Fatalf("applied %d times", count())
	}

	// A daemon that restarts in the middle of a print must leave the height alone.
	srv.trim = zTrim{}
	if step("printing", 1, 50); count() != 1 {
		t.Fatal("applied again after a restart")
	}
	if code, _ := post(t, url+"/opens1/zoffset", `{"adjust":-2}`); code == 200 {
		t.Fatal("a 2 mm step into the bed was accepted")
	}
}
