package main

import (
	"bytes"
	"context"
	"image"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type fakeScreen struct {
	shown chan struct{}
	broke bool
}

func (f *fakeScreen) Show(c *Canvas, y0, y1 int) {
	if f.broke {
		panic("broken display")
	}
	select {
	case f.shown <- struct{}{}:
	default:
	}
}

func TestSplashFollowsTheStartAndAlwaysEnds(t *testing.T) {
	run := func(readyAfter time.Duration) (end time.Duration, before float64) {
		var k splashClock
		last := 0.0
		for i := 0; i < 1000; i++ {
			ready := k.elapsed >= readyAfter
			if !ready {
				before = k.drawn
			}
			if k.step(splashFrame, 0.6, ready) {
				return k.elapsed, before
			}
			if k.drawn < last {
				t.Fatal("the logo went backwards")
			}
			last = k.drawn
		}
		t.Fatal("never ended")
		return
	}
	if end, _ := run(0); end > 2*time.Second {
		t.Errorf("a quick restart shows the logo for %s", end)
	}
	if end, before := run(8 * time.Second); end > 9200*time.Millisecond || before > 0.6 || before < 0.5 {
		t.Errorf("ended after %s, %.2f drawn while waiting", end, before)
	}
	if end, _ := run(time.Hour); end > splashLimit+splashFrame {
		t.Errorf("gave up only after %s", end)
	}
}

func TestSplashDrawsTheWholeLogoAlongItsLine(t *testing.T) {
	a := newSplashArt(800, 480)
	if a.mark == nil {
		t.Fatal("no logo")
	}
	w := a.mark.Rect.Dx()
	// The middle of the line must lie on the drawing, or the two have drifted apart. At both ends
	// only the outer filament is there.
	for i := 3; i <= 97; i++ {
		p := a.point(float64(i) / 100)
		if a.mark.Pix[(int(p.Y)*w+int(p.X))*4+3] < 200 {
			t.Fatalf("at %d%% the line is off the logo", i)
		}
	}
	count := func(at float64) (n int) {
		a.frame(at)
		for y := a.y; y < a.y+a.mark.Rect.Dy(); y++ {
			for x := a.x; x < a.x+w; x++ {
				if c := a.c.Img.RGBAAt(x, y); c.R > 180 && c.B < 120 {
					n++
				}
			}
		}
		return n
	}
	none, half, all := count(0), count(0.5), count(1)
	if none > all/20 || half < all*35/100 || half > all*60/100 {
		t.Fatalf("drawn pixels at 0, 50 and 100%%: %d %d %d", none, half, all)
	}
	want := image.NewRGBA(a.mark.Rect)
	draw.Draw(want, want.Rect, image.NewUniform(splashBg.RGBA()), image.Point{}, draw.Src)
	draw.Draw(want, want.Rect, a.mark, image.Point{}, draw.Over)
	for y := 0; y < a.mark.Rect.Dy(); y++ {
		for x := 0; x < w; x++ {
			g, c := a.c.Img.RGBAAt(a.x+x, a.y+y), want.RGBAAt(x, y)
			if d := int(g.R) - int(c.R); d > 2 || d < -2 {
				t.Fatalf("the finished logo differs at %d,%d", x, y)
			}
		}
	}
}

func TestSplashHandsOver(t *testing.T) {
	ended := func(s *BootSplash, within time.Duration) bool {
		select {
		case <-s.done:
			return true
		case <-time.After(within):
			return false
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scr := &fakeScreen{shown: make(chan struct{}, 1)}

	s := startSplash(ctx, 800, 480, scr)
	if ended(s, 400*time.Millisecond) {
		t.Fatal("ended before the printer was ready")
	}
	<-scr.shown
	s.Skip() // a tap
	s.Skip()
	if !ended(s, time.Second) {
		t.Fatal("a tap must skip it")
	}

	srv, eng, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	s = startSplash(ctx, 800, 480, scr)
	s.srv.Store(srv)
	if !ended(s, 4*time.Second) {
		t.Fatal("the printer is ready, but the logo stays")
	}

	setPrintState(srv, eng, map[string]any{"state": "printing", "filename": "a.gcode"}, nil)
	s = startSplash(ctx, 800, 480, scr)
	s.srv.Store(srv)
	if !ended(s, 700*time.Millisecond) {
		t.Fatal("during a print the stop button must be there at once")
	}

	if !ended(startSplash(ctx, 800, 480, &fakeScreen{broke: true}), 2*time.Second) {
		t.Fatal("a broken display keeps the interface from starting")
	}
}

// The finger that skipped the logo is lifted when the interface is already there, maybe over the
// stop button.
func TestLiftingTheFingerAfterTheLogoDoesNothing(t *testing.T) {
	a, eng := touchFixture(t)
	setPrintState(a.srv, eng, map[string]any{"state": "standby"}, nil)
	a.show("home")
	before := eng.sent()
	for _, b := range a.buttons {
		a.handleTouch(TouchEvent{X: b.Rect.X + b.Rect.W/2, Y: b.Rect.Y + b.Rect.H/2})
	}
	for _, b := range a.buttons { // the same after touching an empty spot and sliding onto a button
		a.handleTouch(TouchEvent{X: 799, Y: 479, Down: true})
		a.handleTouch(TouchEvent{X: b.Rect.X + b.Rect.W/2, Y: b.Rect.Y + b.Rect.H/2})
	}
	if a.tab != "home" || a.sub != "" || a.modal != nil || eng.sent() != before || eng.called("emergency_stop") {
		t.Fatalf("something was pressed: %s/%s", a.tab, a.sub)
	}
}

func TestPartialUpdatesLandOnTheRightRows(t *testing.T) {
	a := newSplashArt(800, 480)
	a.frame(0.4)
	for _, px := range []int{2, 4} {
		stride := 800*px + 32*(4-px) // one display with padding, one without
		full, parts := make([]byte, stride*480), make([]byte, stride*480)
		a.c.RenderRotated180(full, stride, px)
		for _, r := range [][2]int{{0, 100}, {100, 101}, {101, 480}} {
			a.c.rows(r[0], r[1]).RenderRotated180(parts[(480-r[1])*stride:(480-r[0])*stride], stride, px)
		}
		if !bytes.Equal(full, parts) {
			t.Fatalf("%d bytes per pixel: the parts differ from the whole", px)
		}
	}
}

func TestSplashPictures(t *testing.T) {
	dir := os.Getenv("OPENS1_SHOTS")
	if dir == "" {
		t.Skip("set OPENS1_SHOTS to write pictures")
	}
	a := newSplashArt(800, 480)
	out := image.NewRGBA(image.Rect(0, 0, 1616, 976))
	for i, f := range []struct {
		at   float64
		text string
	}{{0.12, "Starting"}, {0.46, "Starting the motion system"}, {0.8, "Checking the printer"}, {1, "Ready"}} {
		a.say(f.text)
		a.frame(f.at)
		draw.Draw(out, image.Rect(i%2*816, i/2*496, i%2*816+800, i/2*496+480), a.c.Img, image.Point{}, draw.Src)
	}
	w, _ := os.Create(filepath.Join(dir, "splash.png"))
	_ = png.Encode(w, out)
	w.Close()
}
