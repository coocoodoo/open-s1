package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The touchscreen rests when nobody uses it: it gets dark or goes off, and the first touch only wakes
// it. With a PIN it is locked as well. The emergency stop works on a locked screen too.

const (
	screenDim    = "dim"
	screenOff    = "off"
	screenLeast  = 20 // percent, the darkest that can be chosen for daily use
	screenDimmed = 10 // percent, while it rests
	pinRounds    = 3000
	pinTries     = 5
	pinPause     = time.Minute
	unlockFile   = "open-s1-unlock.txt" // on a USB drive: takes a forgotten PIN away
)

var screenRestSteps = []int{0, 1, 5, 10, 30, 60} // minutes, as the touchscreen offers them; 0 = never

// =============================================================================
// The lamp behind the display
// =============================================================================

var backlightDir = "/sys/class/backlight" // replaced in tests

// setBacklight says how bright the lamp shines. Without one that can be set, it returns false, and
// the picture is made darker instead.
func setBacklight(percent int) bool {
	entries, _ := os.ReadDir(backlightDir)
	done := false
	for _, e := range entries {
		dir := filepath.Join(backlightDir, e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "max_brightness"))
		if err != nil {
			continue
		}
		most, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || most <= 0 {
			continue
		}
		v := most * min(max(percent, 0), 100) / 100
		if percent > 0 {
			v = max(v, 1)
		}
		if err := os.WriteFile(filepath.Join(dir, "brightness"), []byte(strconv.Itoa(v)), 0644); err != nil {
			log.Printf("[screen] brightness: %v", err)
			continue
		}
		done = true
	}
	return done
}

// restState is what the loop of the touchscreen keeps about it. Only that loop uses it.
type restState struct {
	used    time.Time // the last touch, or something to look at
	resting bool
	swallow bool // the finger that woke the screen is still down
	level   int  // percent that was set last; 0 before the first time
	soft    bool // there is no lamp that can be set: the picture is darkened
	locked  bool
	pin     string // as far as it is typed
	pinErr  string
	seen    string // what was there to look at, the last time
}

// wake brings the screen back.
func (a *TouchApp) wake(now time.Time) {
	a.rest.used, a.rest.resting = now, false
	a.setLevel(a.srv.settings.Get().ScreenBright)
}

func (a *TouchApp) setLevel(percent int) {
	r := &a.rest
	if r.level == percent {
		return
	}
	r.level = percent
	r.soft = !setBacklight(percent)
	a.shownAt = time.Time{} // the whole picture goes out again
}

// lockScreen also drops a question that is open: its button would work on the locked screen.
func (a *TouchApp) lockScreen() {
	a.rest.locked, a.rest.pin, a.rest.pinErr = true, "", ""
	a.modal, a.pressedID = nil, ""
}

// checkRest is asked at every tick.
func (a *TouchApp) checkRest(now time.Time) {
	r, cfg := &a.rest, a.srv.settings.Get()
	if r.used.IsZero() {
		r.used = now
		if a.srv.lock.on() { // or switching the printer off and on would open it
			a.lockScreen()
		}
	}
	if !a.srv.lock.on() {
		r.locked, r.pin, r.pinErr = false, "", ""
	}
	// Something new that somebody should see: a message, a print that stopped or has ended.
	news := a.srv.activePrintState()
	if n := a.noticeNow(); n != nil {
		news += fmt.Sprint(n.ID)
	}
	if news != r.seen {
		r.seen = news
		a.wake(now)
	}
	if a.srv.lock.takeAsk() {
		a.lockScreen()
	}
	limit := time.Duration(cfg.ScreenMinutes) * time.Minute
	if limit <= 0 || now.Sub(r.used) < limit {
		if !r.resting {
			a.setLevel(cfg.ScreenBright)
		} else {
			a.wake(now)
		}
		return
	}
	if !r.resting {
		r.resting = true
		if a.srv.lock.on() {
			a.lockScreen()
		}
	}
	if cfg.ScreenRest == screenOff {
		a.setLevel(0)
	} else {
		a.setLevel(min(screenDimmed, cfg.ScreenBright))
	}
}

// restTouch says that a touch only woke the screen.
func (a *TouchApp) restTouch(ev TouchEvent, now time.Time) bool {
	r := &a.rest
	if r.swallow {
		if !ev.Down {
			r.swallow = false
		}
		return true
	}
	if r.resting {
		a.wake(now)
		r.swallow = ev.Down
		return true
	}
	r.used = now
	return false
}

// darken stands in for a lamp that cannot be set.
func (a *TouchApp) darken() {
	r := &a.rest
	if !r.soft || r.level >= 100 {
		return
	}
	a.canvas.FillRectAlpha(0, 0, a.canvas.W, a.canvas.H, Color{0, 0, 0}, byte(255-r.level*255/100))
}

// =============================================================================
// The PIN
// =============================================================================

type screenLock struct {
	mu   sync.Mutex
	path string
	data struct {
		Salt string `json:"salt,omitempty"`
		Hash string `json:"hash,omitempty"`
	}
	fails int
	until time.Time
	ask   bool // the web page or a button wants it locked now
}

func newScreenLock(dir string) *screenLock {
	l := &screenLock{path: filepath.Join(dir, "lock.json")}
	loadSaved(l.path, &l.data)
	return l
}

func (l *screenLock) on() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.data.Hash != ""
}

func (l *screenLock) takeAsk() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	was := l.ask && l.data.Hash != ""
	l.ask = false
	return was
}

func (l *screenLock) lockNow() {
	l.mu.Lock()
	l.ask = true
	l.mu.Unlock()
}

func goodPIN(pin string) bool {
	return len(pin) >= 4 && len(pin) <= 8 && strings.Trim(pin, "0123456789") == ""
}

// set changes the PIN; an empty one takes it away.
func (l *screenLock) set(pin string) error {
	next := struct {
		Salt string `json:"salt,omitempty"`
		Hash string `json:"hash,omitempty"`
	}{}
	if pin != "" {
		if !goodPIN(pin) {
			return errors.New("a PIN has 4 to 8 digits")
		}
		next.Salt = hex.EncodeToString(randomBytes(16))
		hash, err := passwordHash(pin, next.Salt, pinRounds)
		if err != nil {
			return err
		}
		next.Hash = hash
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	raw, err := json.Marshal(next)
	if err == nil {
		err = writeFileAtomic(l.path, raw)
	}
	if err != nil {
		log.Printf("[screen] PIN not saved: %v", err)
		return errors.New("the PIN could not be saved")
	}
	l.data, l.fails, l.until = next, 0, time.Time{}
	return nil
}

func (l *screenLock) check(pin string, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Before(l.until) {
		return fmt.Errorf("too many tries. Wait %.0f seconds", l.until.Sub(now).Seconds()+0.5)
	}
	hash, err := passwordHash(pin, l.data.Salt, pinRounds)
	if err == nil && sameText(hash, l.data.Hash) {
		l.fails = 0
		return nil
	}
	if l.fails++; l.fails >= pinTries {
		l.fails, l.until = 0, now.Add(pinPause)
	}
	return errors.New("that is not the PIN")
}

// usbUnlocks looks for the file that takes a forgotten PIN away.
var usbUnlocks = func() bool { return fileExists(filepath.Join(usbRoot, unlockFile)) }

// pageLocked is all there is on a locked screen: how the print is doing, the keys and the emergency stop.
func (a *TouchApp) pageLocked(f *touchFrame) {
	c, th, j := a.canvas, f.th, f.job
	c.FillRect(0, 0, sideW, c.H, th.Topbar)
	a.emergencyButton(th)

	const left = 330
	c.DrawTTF(pageX, 30, FontXL, "Locked", th.Text)
	y := 84
	if j.Active || j.State == "complete" {
		a.drawJobModel(pageX+30, 78, 210, j)
		c.DrawTTF(pageX, 300, FontMDBold, c.Fit(FontMDBold, plainName(j.File), left), th.Text)
		c.DrawTTF(pageX, 326, FontMD, c.Fit(FontMD, j.Stage, left), th.Muted)
		c.DrawProgressBar(pageX, 356, left-20, 8, j.Progress, th.SurfaceAlt, th.Accent)
		text := fmt.Sprintf("%.0f%%", j.Progress*100)
		if j.Remaining > 0 {
			text += ", " + durText(j.Remaining) + " left"
		}
		c.DrawTTF(pageX, 376, FontMD, text, th.Text)
		y = 410
	} else {
		a.drawPrinter(pageX+30, 90, 230)
		y = 344
	}
	c.DrawTTF(pageX, y+20, FontSM, fmt.Sprintf("Nozzle %s   Bed %s", tempText(f.ext), tempText(f.bed)), th.Muted)

	r := &a.rest
	x0, w := pageX+left+24, pageR-(pageX+left+24)
	dots := strings.Repeat("•  ", len(r.pin))
	head := "Enter the PIN"
	col := th.Muted
	if r.pinErr != "" {
		head, col = r.pinErr, th.Danger
	}
	c.DrawTTFCentered(Rect{x0, 18, w, 24}, FontMD, c.Fit(FontMD, head, w), col)
	c.DrawTTFCentered(Rect{x0, 44, w, 36}, FontXL, strings.TrimSpace(dots), th.Text)
	const gap = 10
	bw, bh := (w-2*gap)/3, 82
	keys := []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "Clear", "0", "OK"}
	for i, k := range keys {
		kind := btnPlain
		if k == "OK" && len(r.pin) >= 4 {
			kind = btnPrimary
		}
		a.btn(Rect{x0 + i%3*(bw+gap), 92 + i/3*(bh+gap), bw, bh}, "kb_pin"+k, "", k, kind, func() { a.pinKey(k, time.Now()) })
	}
}

func (a *TouchApp) pinKey(k string, now time.Time) {
	r := &a.rest
	switch k {
	case "Clear":
		r.pin, r.pinErr = "", ""
	case "OK":
		err := a.srv.lock.check(r.pin, now)
		r.pin = ""
		if err != nil && usbUnlocks() && a.srv.lock.set("") == nil {
			err = nil
			a.toast("The PIN is gone")
		}
		if err != nil {
			r.pinErr = capital(err.Error())
			return
		}
		r.locked, r.pinErr = false, ""
	default:
		if len(r.pin) < 8 {
			r.pin, r.pinErr = r.pin+k, ""
		}
	}
}

func (s *OpenS1Server) registerLockRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/screen/lock", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				PIN  *string `json:"pin"` // empty: none any more
				Lock bool    `json:"lock"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				s.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			if body.PIN != nil {
				if err := s.lock.set(strings.TrimSpace(*body.PIN)); err != nil {
					s.writeError(w, http.StatusBadRequest, sentence(err.Error()))
					return
				}
			}
			if body.Lock {
				if !s.lock.on() {
					s.writeError(w, http.StatusConflict, "Choose a PIN first.")
					return
				}
				s.lock.lockNow()
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"pin": s.lock.on()})
	})
}
