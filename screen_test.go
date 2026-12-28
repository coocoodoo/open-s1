package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

type bandScreen struct {
	mu    sync.Mutex
	bands [][2]int
}

func (f *bandScreen) Show(_ *Canvas, y0, y1 int) {
	f.mu.Lock()
	f.bands = append(f.bands, [2]int{y0, y1})
	f.mu.Unlock()
}

func (f *bandScreen) take() [][2]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.bands
	f.bands = nil
	return out
}

func buttonAt(t *testing.T, a *TouchApp, id string) Rect {
	t.Helper()
	for _, b := range a.buttons {
		if b.ID == id {
			return b.Rect
		}
	}
	t.Fatalf("no button %q on %s", id, a.pageKey())
	return Rect{}
}

// A picture differs from the one before in a few rows, and only those go to the display.
func TestOnlyChangedRowsGoToTheDisplay(t *testing.T) {
	a, _ := touchFixture(t)
	out := &bandScreen{}
	a.tab, a.sub = "settings", "level"
	a.flush(out)
	if b := out.take(); len(b) != 1 || b[0] != [2]int{0, 480} {
		t.Fatalf("the first picture: %v", b)
	}
	a.flush(out)
	if b := out.take(); len(b) != 0 {
		t.Fatalf("nothing changed, but %v went out", b)
	}

	r := buttonAt(t, a, "l_go")
	a.handleTouch(TouchEvent{X: r.X + r.W/2, Y: r.Y + r.H/2, Down: true})
	a.flush(out)
	b := out.take()
	if len(b) != 1 || b[0][0] < r.Y || b[0][1] > r.Y+r.H || b[0][1]-b[0][0] < r.H/2 {
		t.Fatalf("a pressed button at rows %d to %d changed %v", r.Y, r.Y+r.H, b)
	}
	// The copy that is kept must be what was sent, or the next change is missed.
	if !bytes.Equal(a.shown, a.canvas.Img.Pix) {
		t.Error("the kept picture is not the one on the display")
	}

	// Now and then everything goes out, over whatever else drew on the display.
	a.shownAt = time.Now().Add(-fullEvery - time.Second)
	a.flush(out)
	if b := out.take(); len(b) != 1 || b[0] != [2]int{0, 480} {
		t.Errorf("after %s: %v", fullEvery, b)
	}

	// A change in the first and in the last row.
	a.flush(out)
	out.take()
	a.shown[0] ^= 0xff
	a.shown[len(a.shown)-1] ^= 0xff
	a.flush(out)
	if b := out.take(); len(b) != 1 || b[0] != [2]int{0, 480} {
		t.Errorf("first and last row changed: %v", b)
	}
	a.shown[len(a.shown)-1] ^= 0xff
	a.flush(out)
	if b := out.take(); len(b) != 1 || b[0] != [2]int{479, 480} {
		t.Errorf("last row changed: %v", b)
	}

	h := a.health.snapshot()
	if h.Frames != 7 || h.LastMs <= 0 || h.AverageMs <= 0 || h.WorstMs < h.LastMs || h.BusyMs != 0 || h.Doing != "" {
		t.Errorf("health: %+v", h)
	}
}

// A step that does not come back makes the screen stand still. It is written down, and when
// nothing else is going on Open S1 starts anew instead of waiting to be switched off.
func TestAStuckScreenIsReportedAndStartedAnew(t *testing.T) {
	a, eng := touchFixture(t)
	a.srv.dataDir = t.TempDir()
	restarts := 0
	old := restartSelf
	restartSelf = func() { restarts++ }
	defer func() { restartSelf = old }()
	report := filepath.Join(a.srv.dataDir, freezeFile)
	size := func() int64 {
		st, err := os.Stat(report)
		if err != nil {
			return 0
		}
		return st.Size()
	}

	now := time.Now()
	a.checkStall(now.Add(time.Hour)) // between two steps nothing is stuck
	if size() != 0 || restarts != 0 {
		t.Fatal("idle counts as stuck")
	}

	a.health.begin("a touch at 300,200 on settings/level")
	a.checkStall(now.Add(stallAfter - time.Second))
	if size() != 0 {
		t.Fatal("reported too early")
	}
	a.checkStall(now.Add(stallAfter + time.Second))
	b, _ := os.ReadFile(report)
	if !strings.Contains(string(b), "a touch at 300,200 on settings/level") || !strings.Contains(string(b), "goroutine ") || !strings.Contains(string(b), OpenS1Version) {
		t.Fatalf("the report:\n%.300s", b)
	}
	first := size()
	a.checkStall(now.Add(stallAfter + 3*time.Second))
	if size() != first || restarts != 0 {
		t.Errorf("reported twice (%d, then %d bytes) or started anew after %s", first, size(), stallAfter)
	}
	if h := a.health.snapshot(); h.Stalls != 1 || h.StallWhat != "a touch at 300,200 on settings/level" || h.Doing == "" || h.BusyMs <= 0 {
		t.Errorf("health: %+v", h)
	}

	// Never while a print runs: it goes on without the screen, and the web page still works.
	printing(a, eng)
	a.checkStall(now.Add(restartAfter + time.Second))
	if restarts != 0 {
		t.Fatal("started anew during a print")
	}
	setPrintState(a.srv, eng, map[string]any{"state": "complete"}, nil)
	a.srv.prep.begin("Leveling the bed")
	a.checkStall(now.Add(restartAfter + time.Second))
	if restarts != 0 {
		t.Fatal("started anew during a job")
	}
	a.srv.prep.finish(nil)
	// Nor while a file is coming in: that would cut the upload off.
	a.srv.ioBusy.Add(1)
	a.checkStall(now.Add(restartAfter + time.Second))
	if restarts != 0 {
		t.Fatal("started anew during an upload")
	}
	a.srv.ioBusy.Add(-1)
	a.checkStall(now.Add(restartAfter + time.Second))
	if restarts != 1 {
		t.Fatalf("started anew %d times", restarts)
	}

	// The program that starts next says what happened.
	a.srv.notices.remove(func(Notice) bool { return true })
	a.srv.tellScreenRestart()
	n := a.srv.notices.next(false)
	if n == nil || !strings.Contains(n.Text, "settings/level") || n.OK {
		t.Fatalf("the message: %+v", n)
	}
	a.srv.notices.confirm(n.ID)
	a.srv.tellScreenRestart()
	if a.srv.notices.next(false) != nil {
		t.Error("told twice")
	}

	// The next step is a new one.
	a.health.end(false)
	a.checkStall(now.Add(time.Hour))
	if size() != first || restarts != 1 {
		t.Error("a step that ended counts as stuck")
	}
	a.health.begin("drawing home")
	a.checkStall(time.Now().Add(stallAfter + time.Second))
	if size() <= first {
		t.Error("the second stuck step is not reported")
	}

	// The report does not grow for ever.
	if err := os.WriteFile(report, make([]byte, freezeMax+1), 0644); err != nil {
		t.Fatal(err)
	}
	a.srv.saveFreezeReport("x", time.Second)
	if size() > freezeMax {
		t.Errorf("the report has %d bytes", size())
	}
}

// The web page shows the printer's screen and passes clicks on.
func TestTheScreenCanBeSeenAndTappedFromOutside(t *testing.T) {
	a, _ := touchFixture(t)
	a.srv.touch.Store(a)
	mux := http.NewServeMux()
	a.srv.registerScreenRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	// No loop yet: the answer is "does not answer", not a wait for ever.
	if _, ok := a.picture(30 * time.Millisecond); ok {
		t.Fatal("a picture without a loop")
	}
	if a.tap(40, 280, 30*time.Millisecond) {
		t.Fatal("a tap without a loop")
	}

	ctx, cancel := context.WithCancel(context.Background())
	out := &bandScreen{}
	touches, tick, done := make(chan TouchEvent, 8), make(chan time.Time), make(chan struct{})
	go func() { a.loop(ctx, out, touches, tick); close(done) }()

	res, err := http.Get(ts.URL + "/opens1/screen.png")
	if err != nil || res.StatusCode != 200 {
		t.Fatal(res, err)
	}
	img, err := png.Decode(res.Body)
	res.Body.Close()
	if err != nil || img.Bounds().Dx() != 800 || img.Bounds().Dy() != 480 {
		t.Fatalf("picture: %v %v", img, err)
	}
	before, _ := a.picture(time.Second)

	for body, want := range map[string]int{`{"x":40,"y":280}`: 200, `{"x":800,"y":10}`: 400, `{"x":-1,"y":10}`: 400, `nonsense`: 400} {
		res, err := http.Post(ts.URL+"/opens1/screen/tap", "application/json", strings.NewReader(body))
		if err != nil || res.StatusCode != want {
			t.Errorf("tap %s: %v %v", body, res, err)
		}
		res.Body.Close()
	}
	if res, _ := http.Get(ts.URL + "/opens1/screen/tap"); res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET tap: %d", res.StatusCode)
	}
	after, _ := a.picture(time.Second)
	if bytes.Equal(before, after) {
		t.Error("the tap changed nothing on the screen")
	}

	// A finger on the panel still works next to it.
	touches <- TouchEvent{X: 40, Y: 40, Down: true}
	touches <- TouchEvent{X: 40, Y: 40, Down: false}
	tick <- time.Now()
	h := getJSON(t, ts.URL+"/opens1/screen")
	if hh, _ := h["health"].(map[string]any); h["present"] != true || toFloat(hh["frames"]) < 3 || toFloat(h["width"]) != 800 {
		t.Errorf("health: %+v", h)
	}
	cancel()
	<-done
	if a.tab != "home" {
		t.Errorf("after settings from the web page and home from the panel: %s", a.tab)
	}

	a.srv.touch.Store(nil)
	if res, _ := http.Get(ts.URL + "/opens1/screen.png"); res.StatusCode != http.StatusNotFound {
		t.Errorf("without a screen: %d", res.StatusCode)
	}
}

type panelEvent struct {
	typ, code uint16
	value     int32
}

// What the panel reports, as seen with two fingers on a panel of the kind the printer has.
func TestTouchPanelEvents(t *testing.T) {
	feed := func(d *touchDecoder, evs ...panelEvent) (out []TouchEvent) {
		for _, e := range evs {
			if ev, ok := d.feed(e.typ, e.code, e.value); ok {
				out = append(out, ev)
			}
		}
		return out
	}
	syn := panelEvent{evSyn, 0, 0}
	same := func(a, b []TouchEvent) bool {
		if len(a) != len(b) {
			return false
		}
		for i := range a {
			if a[i] != b[i] {
				return false
			}
		}
		return true
	}

	d := &touchDecoder{w: 800, h: 480, maxX: 799, maxY: 479, rotate180: true}
	got := feed(d,
		panelEvent{evAbs, absMtTrackID, 3}, panelEvent{evAbs, absMtPosX, 100}, panelEvent{evAbs, absMtPosY, 50}, panelEvent{evKey, btnTouch, 1}, syn,
		panelEvent{evAbs, absMtPosX, 101}, syn, // moving is no new touch
		panelEvent{evAbs, absMtTrackID, -1}, panelEvent{evKey, btnTouch, 0}, syn)
	if want := []TouchEvent{{699, 429, true}, {698, 429, false}}; !same(got, want) {
		t.Errorf("one finger: %v", got)
	}

	// A second finger comes and goes while the first stays: one touch, at the first finger.
	got = feed(d,
		panelEvent{evAbs, absMtSlot, 0}, panelEvent{evAbs, absMtTrackID, 4}, panelEvent{evAbs, absMtPosX, 100}, panelEvent{evAbs, absMtPosY, 50}, panelEvent{evKey, btnTouch, 1}, syn,
		panelEvent{evAbs, absMtSlot, 1}, panelEvent{evAbs, absMtTrackID, 5}, panelEvent{evAbs, absMtPosX, 700}, panelEvent{evAbs, absMtPosY, 400}, syn,
		panelEvent{evAbs, absMtSlot, 1}, panelEvent{evAbs, absMtTrackID, -1}, syn,
		panelEvent{evAbs, absMtSlot, 0}, panelEvent{evAbs, absMtTrackID, -1}, panelEvent{evKey, btnTouch, 0}, syn)
	if want := []TouchEvent{{699, 429, true}, {699, 429, false}}; !same(got, want) {
		t.Errorf("two fingers: %v", got)
	}

	// A panel with one finger only and its own range, not turned.
	d = &touchDecoder{w: 800, h: 480, maxX: 4095, maxY: 4095}
	got = feed(d, panelEvent{evAbs, absX, 4095}, panelEvent{evAbs, absY, 0}, panelEvent{evKey, btnTouch, 1}, syn, panelEvent{evAbs, absX, 99999}, panelEvent{evKey, btnTouch, 0}, syn)
	if want := []TouchEvent{{799, 0, true}, {799, 0, false}}; !same(got, want) {
		t.Errorf("single touch: %v", got)
	}
}

// The configuration is asked for with every picture. It is read when it has changed.
func TestSmallFilesAreReadWhenTheyChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "printer.cfg")
	write := func(text string, age time.Duration) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	reads := func() int {
		smallFiles.mu.Lock()
		defer smallFiles.mu.Unlock()
		return smallFiles.reads
	}
	if cfgSection(path, "extruder") != nil {
		t.Fatal("a file that is not there")
	}

	write("[extruder]\nnozzle_diameter: 0.4\n[heater_bed]\nmax_temp: 110\n", time.Hour)
	n := reads()
	for i := 0; i < 5; i++ {
		if got := cfgSection(path, "Extruder")["nozzle_diameter"]; got != "0.4" {
			t.Fatalf("nozzle_diameter = %q", got)
		}
		if got := cfgSection(path, "heater_bed")["max_temp"]; got != "110" {
			t.Fatalf("max_temp = %q", got)
		}
	}
	if got := reads() - n; got != 1 {
		t.Errorf("read %d times for ten questions", got)
	}

	// Another time on the file: read again. The same length, as when a digit changes.
	write("[extruder]\nnozzle_diameter: 0.6\n[heater_bed]\nmax_temp: 110\n", 30*time.Minute)
	if got := cfgSection(path, "extruder")["nozzle_diameter"]; got != "0.6" {
		t.Errorf("after a change: %q", got)
	}

	// A file that changed this second can change again without a new time on it.
	write("[extruder]\nnozzle_diameter: 0.8\n", 0)
	if got := cfgSection(path, "extruder")["nozzle_diameter"]; got != "0.8" {
		t.Fatalf("a fresh file: %q", got)
	}
	st, _ := os.Stat(path)
	if err := os.WriteFile(path, []byte("[extruder]\nnozzle_diameter: 0.2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, st.ModTime(), st.ModTime())
	if got := cfgSection(path, "extruder")["nozzle_diameter"]; got != "0.2" {
		t.Errorf("changed twice within a second: %q", got)
	}

	// What Open S1 writes itself is seen at once, whatever the time on the file says.
	write("[extruder]\nnozzle_diameter: 0.4\n", time.Hour)
	cfgSection(path, "extruder")
	if err := writeFileAtomic(path, []byte("[extruder]\nnozzle_diameter: 1.0\n")); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Hour)
	_ = os.Chtimes(path, at, at)
	if got := cfgSection(path, "extruder")["nozzle_diameter"]; got != "1.0" {
		t.Errorf("after writing it: %q", got)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if cfgSection(path, "extruder") != nil {
		t.Error("a file that is gone")
	}
}

// The colours of the running print and the saved vibration values come from files as well.
func TestTheScreenReadsNoFilesForAPictureThatStaysTheSame(t *testing.T) {
	a, eng := touchFixture(t)
	printing(a, eng)
	old := time.Now().Add(-time.Hour)
	full, _, _ := a.srv.safeGcodePath("Twisted-vase_0.2mm_PLA_3h16m.gcode")
	for _, f := range []string{acmPath(full), a.srv.printerCfg, filepath.Join(filepath.Dir(a.srv.printerCfg), "printer_mutable.cfg")} {
		if _, err := os.Stat(f); err == nil {
			_ = os.Chtimes(f, old, old)
		}
	}
	a.show("home")
	j := a.srv.jobStatus()
	if len(j.Colors) != 1 || j.Colors[0] != [3]int{0, 187, 49} {
		t.Fatalf("colours of the print: %v", j.Colors)
	}
	smallFiles.mu.Lock()
	n := smallFiles.reads
	smallFiles.mu.Unlock()
	for i := 0; i < 20; i++ {
		a.show("home")
	}
	smallFiles.mu.Lock()
	got := smallFiles.reads - n
	smallFiles.mu.Unlock()
	if got != 0 {
		t.Errorf("%d files read for 20 pictures of the same page", got)
	}

	// The slot is changed for the next print of the same file: the new colour shows.
	j.Colors[0] = [3]int{1, 2, 3} // what a caller does with its copy is its own business
	if err := os.WriteFile(acmPath(full), []byte(`{"use_ams":true,"ams_box_mapping":[{"paint_index":0,"ams_index":1,"ams_color":[244,0,49]}]}`), 0644); err != nil {
		t.Fatal(err)
	}
	if j := a.srv.jobStatus(); len(j.Colors) != 1 || j.Colors[0] != [3]int{244, 0, 49} {
		t.Errorf("after another slot: %v", j.Colors)
	}
}

// A letter from the cache is the letter the font library draws.
func TestLettersLookTheSameFromTheCache(t *testing.T) {
	texts := []string{"Bed leveling 0.20 mm", "Ägypten — 215 °C, 60 %", "AVATAR Toy fi Tj", "ø 1,234.5 / 5 x 5", ""}
	draw := func(f font.Face, s string) []byte {
		img := image.NewRGBA(image.Rect(0, 0, 900, 90))
		d := &font.Drawer{Dst: img, Src: image.White, Face: f, Dot: fixed.P(7, 60)}
		d.DrawString(s)
		return img.Pix
	}
	for style, f := range GetAssetEngine().faces {
		cf, ok := f.(*cachedFace)
		if !ok {
			t.Fatalf("font %d is not cached", style)
		}
		for _, s := range texts {
			want, wide := draw(cf.Face, s), font.MeasureString(cf.Face, s)
			for pass := 0; pass < 2; pass++ { // the second time everything comes from the cache
				if !bytes.Equal(draw(cf, s), want) {
					t.Errorf("font %d, pass %d: %q looks different", style, pass, s)
				}
				if got := font.MeasureString(cf, s); got != wide {
					t.Errorf("font %d, pass %d: %q is %v wide, not %v", style, pass, s, got, wide)
				}
			}
		}
		if cf.Metrics() != cf.Face.Metrics() {
			t.Errorf("font %d: other metrics", style)
		}
	}
}

// An ellipse from the cache is the ellipse that was worked out for every picture before.
func TestEllipsesLookTheSameFromTheCache(t *testing.T) {
	slow := func(c *Canvas, cx, cy, rx, ry float64, col Color) {
		for y := int(cy - ry - 1); y <= int(cy+ry+1); y++ {
			for x := int(cx - rx - 1); x <= int(cx+rx+1); x++ {
				dx, dy := (float64(x)+0.5-cx)/rx, (float64(y)+0.5-cy)/ry
				d := math.Hypot(dx, dy)
				g := math.Hypot(dx/rx, dy/ry)
				if d < 1e-6 {
					c.BlendPixel(x, y, col, 255)
					continue
				}
				if cov := (1-d)*d/math.Max(g, 1e-9) + 0.5; cov > 0 {
					c.BlendPixel(x, y, col, byte(math.Min(1, cov)*255))
				}
			}
		}
	}
	for _, e := range [][4]float64{{200, 150, 13.57, 59}, {200.5, 150.25, 13.57, 59}, {331.37, 99.9, 4.6, 15.3}, {60, 60, 0.5, 0.5}, {790, 470, 30, 30}, {400.75, 240.5, 120, 3}} {
		a, b := NewCanvas(800, 480), NewCanvas(800, 480)
		for pass := 0; pass < 2; pass++ {
			slow(a, e[0], e[1], e[2], e[3], Color{250, 120, 20})
			b.FillEllipse(e[0], e[1], e[2], e[3], Color{250, 120, 20})
		}
		if !bytes.Equal(a.Img.Pix, b.Img.Pix) {
			t.Errorf("ellipse %v looks different", e)
		}
	}
}

// The picture of the part that is being printed is painted anew as it grows. The screen does not
// wait for the painter.
func TestThePrintPictureIsPaintedNextToTheScreen(t *testing.T) {
	a, eng := touchFixture(t)
	printing(a, eng)
	old := inBackground
	gate := make(chan struct{})
	var painters atomic.Int32
	inBackground = func(fn func()) {
		painters.Add(1)
		go func() { <-gate; fn() }()
	}
	defer func() { inBackground = old }()

	a.show("home") // comes back although the painter has not begun
	if a.model != nil || painters.Load() != 1 {
		t.Fatalf("picture %v, %d painters", a.model != nil, painters.Load())
	}
	a.show("home")
	if painters.Load() != 1 {
		t.Fatalf("a second painter for the same picture: %d", painters.Load())
	}
	close(gate)
	waitFor(t, "the picture", func() bool {
		select {
		case <-a.redraw: // the painter asks for a new picture of the screen
			return true
		default:
			return false
		}
	})
	a.show("home")
	if a.model == nil || painters.Load() != 1 {
		t.Fatalf("picture %v, %d painters", a.model != nil, painters.Load())
	}
	first := a.model

	// The next layer: the picture of the one before stays until the new one is there.
	gate = make(chan struct{})
	st := a.srv.klipper.GetStatusSnapshot()
	sd, _ := st["virtual_sdcard"].(map[string]any)
	setPrintState(a.srv, eng, st["print_stats"].(map[string]any), map[string]any{"current_layer": toFloat(sd["current_layer"]) + 3, "file_position": 50.0, "file_size": 100.0})
	a.show("home")
	if a.model != first || painters.Load() != 2 {
		t.Fatalf("while the next layer is painted: same picture %v, %d painters", a.model == first, painters.Load())
	}
	close(gate)
	waitFor(t, "the next picture", func() bool {
		select {
		case <-a.redraw:
			return true
		default:
			return false
		}
	})
	a.show("home")
	if a.model == first || a.model == nil {
		t.Error("the picture of the next layer never came")
	}
}

// Dimming the screen behind a question gives the same picture as before, only faster.
func TestDimmingLooksTheSame(t *testing.T) {
	for _, alpha := range []byte{0, 1, 96, 140, 254, 255} {
		a, b := NewCanvas(800, 480), NewCanvas(800, 480)
		for i := range a.Img.Pix {
			v := byte((i*7 + i/800) % 256)
			a.Img.Pix[i], b.Img.Pix[i] = v, v
		}
		for py := 3; py < 477; py++ {
			for px := 5; px < 790; px++ {
				a.BlendPixel(px, py, Color{12, 200, 99}, alpha)
			}
		}
		b.FillRectAlpha(5, 3, 785, 474, Color{12, 200, 99}, alpha)
		if !bytes.Equal(a.Img.Pix, b.Img.Pix) {
			t.Errorf("alpha %d looks different", alpha)
		}
	}
	c := NewCanvas(800, 480)
	c.FillRectAlpha(-50, -50, 2000, 2000, Color{1, 2, 3}, 255) // larger than the screen
	if c.Img.Pix[0] != 1 || c.Img.Pix[len(c.Img.Pix)-2] != 3 {
		t.Error("the corners are not covered")
	}
}

// What goes to the display in rows comes back as the picture that was drawn: the rows land where
// they belong, upside down as the display is mounted, in every colour depth the display may have.
func TestTheDisplayHoldsWhatWasDrawn(t *testing.T) {
	a, _ := touchFixture(t)
	a.show("home")
	c := a.canvas
	for _, px := range []int{4, 3, 2} {
		stride := c.W*px + 8 // a display may have rows that are longer than its picture
		if px == 4 {
			stride = c.W * 4
		}
		raw := make([]byte, stride*c.H)
		show := func(y0, y1 int) { // as fbScreen.Show does it
			c.rows(y0, y1).RenderRotated180(raw[(c.H-y1)*stride:(c.H-y0)*stride], stride, px)
		}
		show(0, c.H)
		a.show("control/preheat") // another picture, sent in three bands that do not follow each other
		show(300, 480)
		show(0, 71)
		show(71, 300)
		got := fromDisplay(raw, c.W, c.H, stride, px)
		worst := 0
		for i := range got.Pix {
			if d := int(got.Pix[i]) - int(c.Img.Pix[i]); i%4 != 3 && max(d, -d) > worst {
				worst = max(d, -d)
			}
		}
		if limit := map[int]int{4: 0, 3: 0, 2: 8}[px]; worst > limit {
			t.Errorf("%d bytes for a pixel: a colour is off by %d", px, worst)
		}
		a.show("home")
	}

	// From outside: the route gives it, and says so where there is no display to read.
	a.srv.touch.Store(a)
	mux := http.NewServeMux()
	a.srv.registerScreenRoutes(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()
	if res, err := http.Get(ts.URL + "/opens1/screen.png?real=1"); err != nil || res.StatusCode != 404 {
		t.Fatalf("without a display: %v %v", res, err)
	}
	readDisplay = func() *image.RGBA { return c.Img }
	defer func() { readDisplay = nil }()
	res, err := http.Get(ts.URL + "/opens1/screen.png?real=1")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("%v %v", res, err)
	}
	defer res.Body.Close()
	img, err := png.Decode(res.Body)
	if err != nil || img.Bounds().Dx() != c.W || img.Bounds().Dy() != c.H {
		t.Fatalf("the picture: %v %v", img, err)
	}
}

// The pictures on the page of files are read next to the screen, and making room for a new one
// no longer throws all the others away.
func TestFilePicturesAreReadNextToTheScreen(t *testing.T) {
	a, _ := touchFixture(t)
	picture := func(key string) {
		t.Helper()
		img := image.NewNRGBA(image.Rect(0, 0, 32, 32))
		for i := range img.Pix {
			img.Pix[i] = 200
		}
		path := a.srv.preview.base(key) + ".png"
		_ = os.MkdirAll(filepath.Dir(path), 0755)
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := png.Encode(f, img); err != nil {
			t.Fatal(err)
		}
	}
	picture("one")

	old := inBackground
	gate := make(chan struct{})
	var readers atomic.Int32
	inBackground = func(fn func()) {
		readers.Add(1)
		go func() { <-gate; fn() }()
	}
	a.frames++
	a.drawFilePicture(10, 10, 64, "one.gcode", "one") // comes back although nothing was read
	a.drawFilePicture(10, 10, 64, "one.gcode", "one")
	if readers.Load() != 1 || a.sprites["one@64"] != nil {
		t.Fatalf("%d readers, picture %v", readers.Load(), a.sprites["one@64"] != nil)
	}
	close(gate)
	waitFor(t, "the picture", func() bool {
		select {
		case <-a.redraw:
			return true
		default:
			return false
		}
	})
	a.frames++
	a.drawFilePicture(10, 10, 64, "one.gcode", "one")
	if a.sprites["one@64"] == nil || readers.Load() != 1 {
		t.Fatalf("after reading: picture %v, %d readers", a.sprites["one@64"] != nil, readers.Load())
	}
	inBackground = old

	// A file without a picture is asked for once, not with every picture of the screen.
	readers.Store(0)
	inBackground = func(fn func()) { readers.Add(1); fn() }
	defer func() { inBackground = old }()
	for i := 0; i < 5; i++ {
		a.frames++
		a.drawFilePicture(10, 10, 64, "none.gcode", "none")
	}
	if readers.Load() != 1 {
		t.Errorf("a missing picture was looked for %d times", readers.Load())
	}

	// Forty more files, a page of four at a time: the drawing of the printer and the pictures of
	// the page that is open stay, the rest goes.
	a.show("home") // draws the printer
	art := 0
	for id := range a.sprites {
		if strings.HasPrefix(id, "art|") {
			art++
		}
	}
	if art == 0 {
		t.Fatal("the home page has no drawing of the printer")
	}
	// Room is made in the middle of a page: the pictures of that page stay, the old ones go.
	for i := 0; i < 4; i++ {
		picture(fmt.Sprintf("g%d", i))
	}
	for i := 0; len(a.sprites) < spriteKeep-1; i++ {
		a.sprites[fmt.Sprintf("old%d@64", i)] = image.NewNRGBA(image.Rect(0, 0, 1, 1))
	}
	a.frames += 5
	readers.Store(0)
	for round := 0; round < 2; round++ {
		a.frames++
		for i := 0; i < 4; i++ {
			a.drawFilePicture(10, 10, 64, "g.gcode", fmt.Sprintf("g%d", i))
		}
	}
	if readers.Load() != 4 {
		t.Errorf("the four pictures of a page were read %d times", readers.Load())
	}
	for id := range a.sprites {
		if strings.HasPrefix(id, "old") {
			t.Errorf("%s was kept although it was not used for a long time", id)
			break
		}
	}

	for i := 0; i < 40; i++ {
		picture(fmt.Sprintf("f%d", i))
	}
	readers.Store(0)
	for page := 0; page < 10; page++ {
		for round := 0; round < 2; round++ { // every page is drawn twice
			a.frames++
			for i := page * 4; i < page*4+4; i++ {
				a.drawFilePicture(10, 10, 64, "f.gcode", fmt.Sprintf("f%d", i))
			}
		}
	}
	left := 0
	for id := range a.sprites {
		if strings.HasPrefix(id, "art|") {
			art--
		} else {
			left++
		}
	}
	if art != 0 {
		t.Error("the drawing of the printer was thrown away")
	}
	if readers.Load() != 40 {
		t.Errorf("40 pictures were read %d times: making room took away pictures of the page that is open", readers.Load())
	}
	if left > spriteKeep+4 {
		t.Errorf("%d pictures of files are kept", left)
	}
	for i := 36; i < 40; i++ {
		if a.sprites[fmt.Sprintf("f%d@64", i)] == nil {
			t.Errorf("the picture of file %d on the open page is gone", i)
		}
	}
}

// The page for skipping a part does not read the print file itself.
func TestThePartsOfAPrintAreReadNextToTheScreen(t *testing.T) {
	a, eng := touchFixture(t)
	name := "plate.gcode"
	writeGcode(t, eng, name, `EXCLUDE_OBJECT_DEFINE NAME=Bracket_A CENTER=75.0,80.0 POLYGON=[[60.0,65.0],[90.0,65.0],[90.0,95.0],[60.0,95.0]]
EXCLUDE_OBJECT_DEFINE NAME=Bracket_B CENTER=140.0,120.0 POLYGON=[[125.0,105.0],[155.0,105.0],[155.0,135.0],[125.0,135.0]]
G1 X60 Y65 E1
G1 X155 Y135 E1
`)
	setPrintState(a.srv, eng, map[string]any{"state": "printing", "filename": name}, nil)
	parts := func() int {
		n := 0
		for _, b := range a.buttons {
			if strings.HasPrefix(b.ID, "o_m") && b.ID != "o_mesh" {
				n++
			}
		}
		return n
	}

	old := inBackground
	gate := make(chan struct{})
	var readers atomic.Int32
	inBackground = func(fn func()) {
		readers.Add(1)
		go func() { <-gate; fn() }()
	}
	defer func() { inBackground = old }()
	a.show("home/parts") // comes back although the file has not been read
	a.show("home/parts")
	if readers.Load() != 1 || parts() != 0 {
		t.Fatalf("%d readers, %d parts on the page", readers.Load(), parts())
	}
	close(gate)
	waitFor(t, "the parts", func() bool { return !a.partsBusy.Load() })
	a.show("home/parts")
	if parts() != 2 || readers.Load() != 1 {
		t.Fatalf("after reading: %d parts, %d readers", parts(), readers.Load())
	}
	a.show("home/parts")
	if readers.Load() != 1 {
		t.Error("the file was read again")
	}

	// The list that was read stays as it is when somebody marks parts in his copy.
	full, clean, _ := a.srv.safeGcodePath(name)
	eng.mu.Lock()
	eng.setLocked("exclude_object", "excluded_objects", []any{"Bracket_A", "Ghost"})
	eng.mu.Unlock()
	a.srv.klipper.pollOnce()
	objs, _ := a.srv.GetLiveObjectsSnapshot("")["objects"].([]PrintObject)
	if len(objs) != 3 || !objs[0].Excluded {
		t.Fatalf("the parts: %+v", objs)
	}
	if kept := ParseGcodeFootprintCached(full, clean).Objects; len(kept) != 2 || kept[0].Excluded {
		t.Errorf("the list that is kept was changed: %+v", kept)
	}

	// A print whose file is gone has nothing to read, and the page says that there are no parts.
	setPrintState(a.srv, eng, map[string]any{"state": "printing", "filename": "gone.gcode"}, nil)
	a.show("home/parts")
	if readers.Load() != 1 || a.partsBusy.Load() {
		t.Error("a file that is not there was read")
	}
}
