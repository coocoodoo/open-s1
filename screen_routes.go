package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"hash/crc64"
	"image"
	"image/png"
	"net/http"
	"sync"
	"time"
)

// The touchscreen from elsewhere: how fast it is, what it shows, and a tap on it. The web page
// uses this to show the printer's screen; it is also how a stuck screen can be told from outside.

func (s *OpenS1Server) registerScreenRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/screen", func(w http.ResponseWriter, r *http.Request) {
		a := s.touch.Load()
		if a == nil {
			s.writeJSON(w, http.StatusOK, map[string]any{"present": false})
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"present": true, "width": a.canvas.W, "height": a.canvas.H, "health": a.health.snapshot()})
	})

	mux.HandleFunc("/opens1/screen.png", func(w http.ResponseWriter, r *http.Request) {
		a := s.touch.Load()
		if a == nil {
			s.writeError(w, http.StatusNotFound, "This printer runs without its screen.")
			return
		}
		enc := png.Encoder{CompressionLevel: png.BestSpeed}
		if r.URL.Query().Get("real") != "" { // read back from the display itself, for a check
			var img *image.RGBA
			if readDisplay != nil {
				img = readDisplay()
			}
			if img == nil {
				s.writeError(w, http.StatusNotFound, "The display cannot be read back.")
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Cache-Control", "no-store")
			_ = enc.Encode(w, img)
			return
		}
		pix, ok := a.picture(2 * time.Second)
		if !ok {
			s.writeError(w, http.StatusServiceUnavailable, "The screen does not answer.")
			return
		}
		// The web page asks every two seconds while its System tab is open, and packing a
		// picture is real work for the one processor. A screen that did not change is not packed
		// again, and a page that already has the picture is told so.
		sum := crc64.Checksum(pix, screenSums)
		tag := fmt.Sprintf(`"%016x"`, sum)
		s.shot.mu.Lock()
		if s.shot.png == nil || s.shot.sum != sum {
			var buf bytes.Buffer
			if err := enc.Encode(&buf, &image.RGBA{Pix: pix, Stride: a.canvas.W * 4, Rect: image.Rect(0, 0, a.canvas.W, a.canvas.H)}); err != nil {
				s.shot.mu.Unlock()
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.shot.sum, s.shot.png = sum, buf.Bytes()
			s.shot.packed++
		}
		out := s.shot.png
		s.shot.mu.Unlock()
		w.Header().Set("ETag", tag)
		w.Header().Set("Cache-Control", "no-cache")
		if r.Header.Get("If-None-Match") == tag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(out)
	})

	mux.HandleFunc("/opens1/screen/tap", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST only")
			return
		}
		a := s.touch.Load()
		if a == nil {
			s.writeError(w, http.StatusNotFound, "This printer runs without its screen.")
			return
		}
		var body struct {
			X, Y int
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.X < 0 || body.Y < 0 || body.X >= a.canvas.W || body.Y >= a.canvas.H {
			s.writeError(w, http.StatusBadRequest, "x and y must be on the screen")
			return
		}
		if !a.tap(body.X, body.Y, time.Second) {
			s.writeError(w, http.StatusServiceUnavailable, "The screen does not answer.")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
}

var screenSums = crc64.MakeTable(crc64.ECMA)

// screenShot is the last picture of the screen that went out, packed.
type screenShot struct {
	mu     sync.Mutex
	sum    uint64
	png    []byte
	packed int // how often a picture was packed
}

// readDisplay reads back what the display itself holds. It is set where there is a display.
var readDisplay func() *image.RGBA

// picture asks the loop for a copy of what is on the display. Only the loop may read the canvas.
func (a *TouchApp) picture(wait time.Duration) ([]byte, bool) {
	reply := make(chan []byte, 1)
	give := time.NewTimer(wait)
	defer give.Stop()
	select {
	case a.snaps <- reply:
	case <-give.C:
		return nil, false
	}
	return <-reply, true
}

// tap is a finger that goes down and up at one point.
func (a *TouchApp) tap(x, y int, wait time.Duration) bool {
	give := time.NewTimer(wait)
	defer give.Stop()
	for _, down := range []bool{true, false} {
		select {
		case a.taps <- TouchEvent{X: x, Y: y, Down: down}:
		case <-give.C:
			return false
		}
		if down {
			time.Sleep(80 * time.Millisecond) // long enough to see the button go down
		}
	}
	return true
}
