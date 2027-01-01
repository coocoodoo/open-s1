package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"
	"time"
)

// The loop that runs the touchscreen: one finger event or one tick at a time, each followed by a
// new picture. It is the same on the printer and in tests; fbui_linux.go only hands it the display.
//
// Everything a button does runs inside this loop, so one step that waits for something makes the
// whole screen stand still: taps do nothing, and before 1.1.12 only switching the printer off
// helped. The loop therefore says what it is doing, and watch looks at it from outside.

// screenOut is where the pictures go.
type screenOut interface {
	Show(c *Canvas, y0, y1 int)
}

const (
	fullEvery    = 10 * time.Second       // the whole picture goes out again, over anything else that drew on the display
	slowFrame    = 250 * time.Millisecond // longer than this is felt
	stallAfter   = 5 * time.Second        // a step that takes this long is stuck
	restartAfter = 20 * time.Second       // and after this long Open S1 starts anew, if nothing else is going on
	freezeFile   = "faults.log"           // stuck screens and faults in jobs; /opens1/logs?name=faults shows its end
	freezeMax    = 400 << 10
)

// uiHealth is what the loop tells about itself.
type uiHealth struct {
	mu        sync.Mutex
	busy      time.Time // start of the step that is running; zero between steps
	what      string
	reported  bool
	frames    int64
	last      time.Duration
	avg       time.Duration
	worst     time.Duration
	slow      int64
	stalls    int64
	stallAt   time.Time
	stallWhat string
}

func (h *uiHealth) begin(what string) {
	h.mu.Lock()
	h.busy, h.what, h.reported = time.Now(), what, false
	h.mu.Unlock()
}

// end closes a step. frame says that it was a picture, which is what the times are about.
func (h *uiHealth) end(frame bool) {
	h.mu.Lock()
	took := time.Since(h.busy)
	h.busy = time.Time{}
	if frame {
		h.frames++
		h.last = took
		if h.avg == 0 {
			h.avg = took
		}
		h.avg += (took - h.avg) / 8
		h.worst = max(h.worst, took)
		if took > slowFrame {
			h.slow++
		}
	}
	h.mu.Unlock()
}

// ScreenHealth is the answer of /opens1/screen.
type ScreenHealth struct {
	Frames    int64   `json:"frames"`
	LastMs    float64 `json:"last_ms"`
	AverageMs float64 `json:"average_ms"`
	WorstMs   float64 `json:"worst_ms"`
	Slow      int64   `json:"slow_frames"`
	Stalls    int64   `json:"stalls"`
	StallAt   int64   `json:"stall_at,omitempty"`
	StallWhat string  `json:"stall_what,omitempty"`
	BusyMs    float64 `json:"busy_ms"` // how long the step that is running now has taken
	Doing     string  `json:"doing,omitempty"`
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func (h *uiHealth) snapshot() ScreenHealth {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := ScreenHealth{Frames: h.frames, LastMs: ms(h.last), AverageMs: ms(h.avg), WorstMs: ms(h.worst), Slow: h.slow, Stalls: h.stalls, StallWhat: h.stallWhat}
	if !h.stallAt.IsZero() {
		out.StallAt = h.stallAt.Unix()
	}
	if !h.busy.IsZero() {
		out.BusyMs, out.Doing = ms(time.Since(h.busy)), h.what
	}
	return out
}

func (a *TouchApp) pageKey() string {
	if a.sub != "" {
		return a.tab + "/" + a.sub
	}
	return a.tab
}

// changedRows compares the picture with the one that went to the display last, and returns the
// band of rows that differ: y0 == y1 when nothing changed. Most pictures differ from the one
// before in a few digits, and sending all of it took a third of the time for one picture.
func (a *TouchApp) changedRows(now time.Time) (y0, y1 int) {
	pix, stride, h := a.canvas.Img.Pix, a.canvas.Img.Stride, a.canvas.H
	if len(a.shown) != len(pix) || now.Sub(a.shownAt) >= fullEvery {
		a.shown = append(a.shown[:0], pix...)
		a.shownAt = now
		return 0, h
	}
	row := func(y int) bool { return bytes.Equal(pix[y*stride:(y+1)*stride], a.shown[y*stride:(y+1)*stride]) }
	for y0 = 0; y0 < h && row(y0); y0++ {
	}
	if y0 == h {
		return 0, 0
	}
	for y1 = h; y1 > y0+1 && row(y1-1); y1-- {
	}
	copy(a.shown[y0*stride:y1*stride], pix[y0*stride:y1*stride])
	return y0, y1
}

func (a *TouchApp) flush(out screenOut) {
	if a.rest.resting && a.rest.level == 0 && !a.rest.soft {
		a.stale = true // the lamp is off: nobody sees a picture, and the print can use the time
		return
	}
	a.stale = false
	a.health.begin("drawing " + a.pageKey())
	a.render()
	if y0, y1 := a.changedRows(time.Now()); y1 > y0 {
		out.Show(a.canvas, y0, y1)
	}
	a.health.end(true)
}

func (a *TouchApp) touch(ev TouchEvent) (acted bool) {
	a.srv.updates.used()
	a.health.begin(fmt.Sprintf("a touch at %d,%d on %s", ev.X, ev.Y, a.pageKey()))
	now := time.Now()
	a.srv.extras.touched(now)
	if a.restTouch(ev, now) {
		a.pressedID = ""
		acted = true
	} else {
		acted = a.handleTouch(ev)
	}
	a.health.end(false)
	return acted
}

func (a *TouchApp) loop(ctx context.Context, out screenOut, touches <-chan TouchEvent, tick <-chan time.Time) {
	a.flush(out)
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-touches:
			// Taps that piled up while the screen was busy were all carried out at once, against
			// the buttons of the old picture: five times "home", or a second "yes" to a question
			// that was gone. After a button has done its work the rest is dropped.
			acted := a.touch(ev)
			for more := true; more; {
				select {
				case ev := <-touches:
					if !acted {
						acted = a.touch(ev)
					}
				default:
					more = false
				}
			}
			a.flush(out)
		case ev := <-a.taps:
			a.touch(ev)
			a.flush(out)
		case reply := <-a.snaps:
			if a.stale {
				a.render()
			}
			reply <- append([]byte(nil), a.canvas.Img.Pix...)
		case <-a.redraw:
			a.flush(out)
		case <-tick:
			a.checkRest(time.Now())
			a.flush(out)
		}
	}
}

// restartSelf ends the program; the watchdog script starts it again within three seconds. Replaced
// in tests.
var restartSelf = func() {
	flushSaves(time.Second)
	os.Exit(3)
}

// watch looks at the loop from outside.
func (a *TouchApp) watch(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.checkStall(time.Now())
		}
	}
}

func (a *TouchApp) checkStall(now time.Time) {
	h := &a.health
	h.mu.Lock()
	busy, what, first := h.busy, h.what, !h.reported
	stuck := !busy.IsZero() && now.Sub(busy) >= stallAfter
	if stuck && first {
		h.reported = true
		h.stalls++
		h.stallAt, h.stallWhat = now, what
	}
	h.mu.Unlock()
	if !stuck {
		return
	}
	if first {
		log.Printf("[fbui] the screen is stuck in %s for %.0f s", what, now.Sub(busy).Seconds())
		a.srv.saveFreezeReport(what, now.Sub(busy))
	}
	if now.Sub(busy) >= restartAfter && a.srv.idleForSure() {
		log.Printf("[fbui] Open S1 starts anew, because the screen is stuck in %s", what)
		a.srv.noteScreenRestart(what)
		restartSelf()
	}
}

// idleForSure says that nothing is printing or being prepared, and that no file is on its way in:
// an upload, a copy from the stick or an update. Those are the moments when the flash is busiest
// and a save takes longest. A program that is stuck may not be able to tell; then the answer is no.
func (s *OpenS1Server) idleForSure() bool {
	done := make(chan bool, 1)
	go func() {
		done <- s.prep.snapshot()["active"] != true && s.activePrintState() == "" && !s.resuming() && s.ioBusy.Load() == 0
	}()
	select {
	case idle := <-done:
		return idle
	case <-time.After(2 * time.Second):
		return false
	}
}

// saveFreezeReport writes down what every part of the program was doing, where it survives a
// restart. /tmp does not.
func (s *OpenS1Server) saveFreezeReport(what string, since time.Duration) {
	if s.dataDir == "" {
		return
	}
	buf := make([]byte, 256<<10)
	buf = buf[:runtime.Stack(buf, true)]
	s.appendReport(fmt.Sprintf("the screen was stuck in %s for %.0f s", what, since.Seconds()), buf)
}

// appendReport adds an entry to the file of faults.
func (s *OpenS1Server) appendReport(title string, body []byte) {
	if s.dataDir == "" {
		return
	}
	path := filepath.Join(s.dataDir, freezeFile)
	flag := os.O_CREATE | os.O_WRONLY | os.O_APPEND
	if st, err := os.Stat(path); err == nil && st.Size() > freezeMax {
		flag = os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	}
	f, err := os.OpenFile(path, flag, 0644)
	if err != nil {
		log.Printf("[fbui] the report could not be saved: %v", err)
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "\n===== %s  Open S1 %s  %s =====\n", time.Now().Format("2006-01-02 15:04:05"), OpenS1Version, title)
	_, _ = f.Write(body)
}

// panicked is what a job does when it runs into a fault of the program. Without it the fault
// ended Open S1 on the spot, or left the printer "busy" until it was switched off, in both cases
// with the heaters as they were.
func (s *OpenS1Server) panicked(what string, fault any) error {
	log.Printf("[fault] %s: %v\n%s", what, fault, debug.Stack())
	s.appendReport(fmt.Sprintf("a fault in %s: %v", what, fault), debug.Stack())
	err := fmt.Errorf("Open S1 ran into a fault (%v)", fault)
	s.prep.finish(err)
	go func() {
		if herr := s.klipper.RunGcode("M104 S0\nM140 S0"); herr != nil {
			log.Printf("[fault] could not switch the heaters off: %v", herr)
		}
	}()
	s.notices.add(Notice{Title: what + " did not work", Text: "Open S1 ran into a fault and stopped. The heaters are switched off. A report is saved for the next update."})
	return err
}

const screenRestartFile = ".screen_restart"

// noteScreenRestart leaves a line for the program that starts next, which tells the user.
func (s *OpenS1Server) noteScreenRestart(what string) {
	if s.dataDir != "" {
		_ = os.WriteFile(filepath.Join(s.dataDir, screenRestartFile), []byte(what), 0644)
	}
}

// tellScreenRestart runs at the start.
func (s *OpenS1Server) tellScreenRestart() {
	if s.dataDir == "" {
		return
	}
	path := filepath.Join(s.dataDir, screenRestartFile)
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	_ = os.Remove(path)
	s.notices.add(Notice{Title: "The screen was stuck", Text: fmt.Sprintf("Open S1 started anew by itself, because the screen did not answer any more (%s). A report is saved for the next update.", string(b))})
}
