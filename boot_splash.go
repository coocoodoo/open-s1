package main

import (
	"context"
	"image"
	"log"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Boot splash. The logo is an S made of three lines of filament, so it is printed while the
// printer starts: the drawn part follows what is really ready. The picture before this one
// comes from the printer's boot partition, which OpenS1 never touches.

const (
	logoRadius  = 0.41872 // size of the S relative to its picture, from tools/draw_logo.py
	logoCorner  = 0.20    // radius of its corners relative to that
	splashMark  = 208     // height on the screen
	splashFrame = 80 * time.Millisecond
	splashLimit = 25 * time.Second // then the normal page explains what is missing
	splashHold  = 600 * time.Millisecond
)

var splashBg, splashText, splashMuted = Color{16, 16, 17}, Color{243, 243, 242}, Color{140, 140, 144}

// splashScreen is the display; the framebuffer in fbui_linux.go, a picture in tests.
type splashScreen interface {
	Show(c *Canvas, y0, y1 int) // rows y0 up to y1
}

// splashClock turns the start-up stages into how much of the logo is drawn.
type splashClock struct {
	drawn   float64
	elapsed time.Duration
	full    time.Duration // when the logo was complete
}

func (k *splashClock) step(dt time.Duration, reach float64, ready bool) (finished bool) {
	k.elapsed += dt
	if ready {
		k.drawn += dt.Seconds() / 0.9
	} else if d := reach - k.drawn; d > 0 {
		k.drawn += d * (1 - math.Exp(-dt.Seconds()/1.8)) // slower and slower, but never standing still
	}
	if k.drawn >= 1 {
		k.drawn = 1
		if k.full == 0 {
			k.full = k.elapsed
		}
		return k.elapsed-k.full >= splashHold
	}
	return k.elapsed >= splashLimit
}

// splashArt draws the frames. Only the rows that change are sent to the display.
type splashArt struct {
	c      *Canvas
	mark   *image.NRGBA
	nozzle *image.NRGBA
	at     []float32 // for each pixel of the mark: where along the line it is laid down, 0..1
	x, y   int
	path   []Pt
	steps  []float64 // length of each piece of the path
	length float64
	status string
}

func newSplashArt(w, h int) *splashArt {
	a := &splashArt{c: NewCanvas(w, h), mark: drawSVGArt("logo_mark", splashMark), nozzle: drawSVGArt("logo_nozzle", splashNozzle), status: "-"}
	a.c.Clear(splashBg)
	if a.mark == nil {
		return a
	}
	mw, mh := a.mark.Rect.Dx(), a.mark.Rect.Dy()
	a.x, a.y = (w-mw)/2, h/2-mh+26
	cx, cy, r, k := float64(mw)/2, float64(mh)/2, logoRadius*float64(mh), math.Cos(math.Pi/6)
	for _, p := range []Pt{{k, -.5}, {0, -1}, {-k, -.5}, {k, .5}, {0, 1}, {-k, .5}} {
		a.path = append(a.path, Pt{cx + p.X*r, cy + p.Y*r})
	}
	a.path = roundCorners(a.path, logoCorner*r)
	for i := 1; i < len(a.path); i++ {
		l := math.Hypot(a.path[i].X-a.path[i-1].X, a.path[i].Y-a.path[i-1].Y)
		a.steps, a.length = append(a.steps, l), a.length+l
	}
	a.at = make([]float32, mw*mh)
	for i := range a.at {
		if a.mark.Pix[i*4+3] != 0 {
			a.at[i] = float32(a.along(float64(i%mw)+.5, float64(i/mw)+.5))
		}
	}
	if word := drawSVGArt("logo_word_dark", 66); word != nil {
		a.c.DrawImage((w-word.Rect.Dx())/2, a.y+mh+26, word)
	}
	a.c.DrawTTFCentered(Rect{0, h - 38, w, 22}, FontSM, OpenS1Version, Color{84, 84, 88})
	return a
}

// roundCorners replaces each inner corner by an arc, like the drawing does.
func roundCorners(p []Pt, r float64) []Pt {
	out := []Pt{p[0]}
	toward := func(a, b Pt) Pt { l := math.Hypot(b.X-a.X, b.Y-a.Y); return Pt{(b.X - a.X) / l, (b.Y - a.Y) / l} }
	for i := 1; i < len(p)-1; i++ {
		u, v := toward(p[i], p[i-1]), toward(p[i], p[i+1])
		half := math.Acos(u.X*v.X+u.Y*v.Y) / 2
		m := toward(Pt{}, Pt{u.X + v.X, u.Y + v.Y})
		o := Pt{p[i].X + m.X*r/math.Sin(half), p[i].Y + m.Y*r/math.Sin(half)}
		cut := r / math.Tan(half)
		from := math.Atan2(p[i].Y+u.Y*cut-o.Y, p[i].X+u.X*cut-o.X)
		turn := math.Remainder(math.Atan2(p[i].Y+v.Y*cut-o.Y, p[i].X+v.X*cut-o.X)-from, 2*math.Pi)
		for k := 0.0; k <= 8; k++ {
			sin, cos := math.Sincos(from + turn*k/8)
			out = append(out, Pt{o.X + r*cos, o.Y + r*sin})
		}
	}
	return append(out, p[len(p)-1])
}

// along finds the nearest point of the line and how far from its start that is.
func (a *splashArt) along(x, y float64) float64 {
	best, pos, before := math.Inf(1), 0.0, 0.0
	for i, l := range a.steps {
		p, q := a.path[i], a.path[i+1]
		dx, dy := q.X-p.X, q.Y-p.Y
		t := min(max(((x-p.X)*dx+(y-p.Y)*dy)/(l*l), 0), 1)
		ex, ey := x-p.X-t*dx, y-p.Y-t*dy
		if d := ex*ex + ey*ey; d < best {
			best, pos = d, before+t*l
		}
		before += l
	}
	return pos / a.length
}

func (a *splashArt) point(t float64) Pt {
	left := t * a.length
	for i, l := range a.steps {
		if left <= l || i == len(a.steps)-1 {
			p, q := a.path[i], a.path[i+1]
			return Pt{p.X + (q.X-p.X)*left/l, p.Y + (q.Y-p.Y)*left/l}
		}
		left -= l
	}
	return Pt{}
}

const splashNozzle = 56 // height of the nozzle that prints the logo

// frame draws the logo up to t and returns the rows that changed.
func (a *splashArt) frame(t float64) (y0, y1 int) {
	if a.mark == nil {
		return 0, 0
	}
	mw, mh := a.mark.Rect.Dx(), a.mark.Rect.Dy()
	a.c.FillRect(a.x-24, a.y-splashNozzle, mw+48, mh+splashNozzle+8, splashBg)
	img := a.c.Img
	for i, pos := range a.at {
		alpha := int(a.mark.Pix[i*4+3])
		if alpha == 0 {
			continue
		}
		p := a.mark.Pix[i*4 : i*4+3]
		col := [3]int{int(p[0]), int(p[1]), int(p[2])}
		if behind := t - float64(pos); behind < 0 {
			alpha = alpha * 9 / 100 // still to be printed
		} else if heat := 1 - behind/0.10; heat > 0 && t < 1 { // fresh plastic glows
			for k, hot := range [3]int{255, 238, 190} {
				col[k] += int(float64(hot-col[k]) * heat * 0.8)
			}
		}
		d := img.Pix[(a.y+i/mw)*img.Stride+(a.x+i%mw)*4:]
		for k := range col {
			d[k] = byte((col[k]*alpha + int(d[k])*(255-alpha)) / 255)
		}
	}
	if t < 1 && a.nozzle != nil {
		p := a.point(t)
		a.c.DrawImage(a.x+int(p.X)-a.nozzle.Rect.Dx()/2, a.y+int(p.Y)-a.nozzle.Rect.Dy()-2, a.nozzle)
	}
	return max(0, a.y-splashNozzle), min(a.c.H, a.y+mh+8)
}

// say changes the line of text at the bottom and returns its rows.
func (a *splashArt) say(text string) (y0, y1 int) {
	if text == a.status {
		return 0, 0
	}
	a.status = text
	r := Rect{0, a.c.H - 78, a.c.W, 26}
	a.c.FillRect(r.X, r.Y, r.W, r.H, splashBg)
	a.c.DrawTTFCentered(r, FontMD, text, splashMuted)
	return r.Y, r.Y + r.H
}

// BootSplash runs from the first moment of the program until the interface takes over.
type BootSplash struct {
	srv  atomic.Pointer[OpenS1Server]
	once sync.Once
	stop chan struct{}
	done chan struct{} // closed when the splash has drawn its last frame
}

func startSplash(ctx context.Context, w, h int, screen splashScreen) *BootSplash {
	s := &BootSplash{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		defer func() {
			if r := recover(); r != nil { // a picture must never keep the printer from starting
				log.Printf("[splash] %v", r)
			}
		}()
		art := newSplashArt(w, h)
		art.say("Starting")
		art.frame(0)
		screen.Show(art.c, 0, h)
		var clock splashClock
		tick := time.NewTicker(splashFrame)
		defer tick.Stop()
		last := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.stop:
				return
			case now := <-tick.C:
				reach, text, ready := s.stage()
				finished := clock.step(now.Sub(last), reach, ready)
				last = now
				if y0, y1 := art.say(text); y1 > y0 {
					screen.Show(art.c, y0, y1)
				}
				if y0, y1 := art.frame(clock.drawn); y1 > y0 && clock.full == 0 || clock.full == clock.elapsed {
					screen.Show(art.c, y0, y1)
				}
				if finished {
					return
				}
			}
		}
	}()
	return s
}

// Skip ends the splash at once.
func (s *BootSplash) Skip() { s.once.Do(func() { close(s.stop) }) }

// stage says how far the start-up is. After a restart in the middle of a print there is no
// splash at all: the user may need the stop button.
func (s *BootSplash) stage() (reach float64, text string, ready bool) {
	srv := s.srv.Load()
	switch {
	case srv == nil:
		return 0.2, "Starting", false
	case !srv.klipper.IsConnected():
		return 0.6, "Starting the motion system", false
	case len(srv.klipper.GetStatusSnapshot()) == 0:
		return 0.85, "Checking the printer", false
	}
	if srv.activePrintState() != "" {
		s.Skip()
	}
	return 1, "Ready", true
}
