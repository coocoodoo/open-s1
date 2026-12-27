package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Touchscreen interface, 800 x 480: a column of five icons on the left (home, controls, filament,
// settings, health) and one page to the right of it. Everything here is plain drawing into a
// Canvas, so any page can be rendered to a picture in a test. fbui_linux.go puts it on the LCD.

const (
	sideW    = 80
	pageX    = sideW + 16
	pageW    = 800 - pageX - 16
	pageR    = pageX + pageW
	filesPer = 8
)

// TouchEvent is a finger going down or up, in screen coordinates.
type TouchEvent struct {
	X, Y int
	Down bool
}

type touchModal struct {
	Title   string
	Message string
	Detail  string
	Confirm string
	Danger  bool
	OnYes   func()
}

type TouchApp struct {
	srv       *OpenS1Server
	canvas    *Canvas
	tab       string // home, control, filament, settings, health
	sub       string // page inside a tab, "" for its main page
	buttons   []UIButton
	pressedID string
	modal     *touchModal

	jogStep    float64
	pushLen    int    // mm of filament per push
	fileSource string // "internal" or "usb"
	filePage   int
	objPage    int
	selected   *GcodeFileInfo
	slot       int
	dryHours   int
	dismissed  string // finished job the user has put away

	cacheMu      sync.RWMutex // guards everything below; goroutines write to it
	toastMsg     string
	toastUntil   time.Time
	cachedIP     string
	cachedLED    bool
	cachedFiles  []GcodeFileInfo
	filesLoading bool
	slicerThumbs map[string]*image.NRGBA // nil value: looked up, none found

	sprites  map[string]*image.NRGBA
	modelKey string
	model    *image.NRGBA

	redraw chan struct{}
}

func NewTouchApp(s *OpenS1Server, w, h int) *TouchApp {
	return &TouchApp{
		srv: s, canvas: NewCanvas(w, h), tab: "home", jogStep: 10, pushLen: 25, fileSource: "internal", dryHours: 4,
		cachedIP: getLocalIP(), cachedLED: GetChamberLED(),
		slicerThumbs: map[string]*image.NRGBA{}, sprites: map[string]*image.NRGBA{}, redraw: make(chan struct{}, 1),
	}
}

func (a *TouchApp) requestRedraw() {
	select {
	case a.redraw <- struct{}{}:
	default:
	}
}

func (a *TouchApp) refreshHost() {
	ip, led := getLocalIP(), GetChamberLED()
	a.cacheMu.Lock()
	a.cachedIP, a.cachedLED = ip, led
	a.cacheMu.Unlock()
}

func (a *TouchApp) ip() string {
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	return a.cachedIP
}

func (a *TouchApp) led() bool {
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	return a.cachedLED
}

func (a *TouchApp) toast(msg string) {
	a.cacheMu.Lock()
	a.toastMsg, a.toastUntil = msg, time.Now().Add(3*time.Second)
	a.cacheMu.Unlock()
	a.requestRedraw()
}

// run does slow work in the background and reports a failure.
func (a *TouchApp) run(label string, work func() error) {
	if label != "" {
		a.toast(label)
	}
	go func() {
		if err := work(); err != nil {
			a.toast(truncateText(err.Error(), 90))
		}
		a.requestRedraw()
	}()
}

func (a *TouchApp) gcode(script, label string) {
	a.run(label, func() error { return a.srv.RunUserGcode(script) })
}

func (a *TouchApp) open(tab, sub string) {
	a.tab, a.sub = tab, sub
	if sub == "files" {
		a.refreshFiles()
	}
}

func (a *TouchApp) refreshFiles() {
	src := a.fileSource
	a.cacheMu.Lock()
	if a.filesLoading {
		a.cacheMu.Unlock()
		return
	}
	a.filesLoading = true
	a.cacheMu.Unlock()
	go func() {
		var list []GcodeFileInfo
		if src == "usb" {
			list = listUSBFiles()
		} else {
			list = a.srv.listGcodeFiles()
		}
		a.cacheMu.Lock()
		a.cachedFiles, a.filesLoading = list, false
		a.cacheMu.Unlock()
		a.requestRedraw()
	}()
}

func (a *TouchApp) files() ([]GcodeFileInfo, bool) {
	a.cacheMu.RLock()
	defer a.cacheMu.RUnlock()
	return a.cachedFiles, a.filesLoading
}

const usbRoot = "/mnt/udisk"

func listUSBFiles() []GcodeFileInfo {
	var files []GcodeFileInfo
	_ = filepath.WalkDir(usbRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		switch strings.ToLower(filepath.Ext(d.Name())) {
		case ".gcode", ".gco", ".g":
		default:
			return nil
		}
		rel, err := filepath.Rel(usbRoot, path)
		info, ierr := d.Info()
		if err != nil || ierr != nil {
			return nil
		}
		files = append(files, GcodeFileInfo{Path: filepath.ToSlash(rel), Size: info.Size(), Modified: float64(info.ModTime().Unix())})
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].Modified > files[j].Modified })
	return files
}

func (a *TouchApp) handleTouch(ev TouchEvent) {
	if ev.Down {
		a.pressedID = ""
		for i := len(a.buttons) - 1; i >= 0; i-- {
			if a.buttons[i].Rect.Contains(ev.X, ev.Y) {
				a.pressedID = a.buttons[i].ID
				return
			}
		}
		return
	}
	pid := a.pressedID
	a.pressedID = ""
	for i := len(a.buttons) - 1; i >= 0; i-- {
		b := a.buttons[i]
		if b.Rect.Contains(ev.X, ev.Y) {
			// Press and release must be on the same button. A finger that slides in from elsewhere,
			// or that skipped the boot logo, must not set anything off.
			if b.Action != nil && pid == b.ID {
				b.Action()
			}
			return
		}
	}
}

// =============================================================================
// Building blocks
// =============================================================================

func (a *TouchApp) hit(r Rect, id string, action func()) {
	a.buttons = append(a.buttons, UIButton{Rect: r, ID: id, Action: action})
}

func (a *TouchApp) card(r Rect, id string) {
	bg := CurrentTheme().Surface
	if id != "" && a.pressedID == id {
		bg = CurrentTheme().SurfaceAlt
	}
	a.canvas.FillRoundRect(r.X, r.Y, r.W, r.H, 10, bg)
}

type btnKind int

const (
	btnPlain btnKind = iota
	btnPrimary
	btnDanger
	btnOn // selected option
)

func (k btnKind) colors(th Theme) (bg, fg Color) {
	switch k {
	case btnPrimary, btnOn:
		return th.PrimaryBg, th.PrimaryText
	case btnDanger:
		return th.DangerBg, th.Danger
	}
	return th.SurfaceAlt, th.Text
}

func (a *TouchApp) btn(r Rect, id, icon, label string, kind btnKind, action func()) {
	bg, fg := kind.colors(CurrentTheme())
	a.canvas.DrawBtnIcon(r, icon, label, bg, bg, fg, FontMDBold, a.pressedID == id)
	a.hit(r, id, action)
}

// tallBtn has the icon above the label.
func (a *TouchApp) tallBtn(r Rect, id, icon, label string, kind btnKind, action func()) {
	c := a.canvas
	bg, fg := kind.colors(CurrentTheme())
	if a.pressedID == id {
		bg = mix(bg, CurrentTheme().Text, 0.15)
	}
	c.FillRoundRect(r.X, r.Y, r.W, r.H, 10, bg)
	c.DrawSVG(r.X+(r.W-26)/2, r.Y+r.H/2-25, 26, icon, fg)
	c.DrawTTFCentered(Rect{r.X, r.Y + r.H/2 + 4, r.W, 22}, FontSMBold, label, fg)
	a.hit(r, id, action)
}

func (a *TouchApp) toggle(x, y int, id string, on bool, action func()) {
	c, th := a.canvas, CurrentTheme()
	track, knob, kx := th.SurfaceHover, th.White, x+16
	if on {
		track, kx = th.PrimaryBg, x+40
	}
	c.FillRoundRect(x, y, 56, 32, 16, track)
	c.FillCircle(kx, y+16, 12, knob)
	a.hit(Rect{x - 14, y - 10, 84, 52}, id, action)
}

// stepper draws "-  value  +".
func (a *TouchApp) stepper(x, y, w int, id, value string, down, up func()) {
	c, th := a.canvas, CurrentTheme()
	a.btn(Rect{x, y, 52, 44}, id+"-", "minus", "", btnPlain, down)
	c.DrawTTFCentered(Rect{x + 52, y, w - 104, 44}, FontTitle, value, th.Text)
	a.btn(Rect{x + w - 52, y, 52, 44}, id+"+", "plus", "", btnPlain, up)
}

func (a *TouchApp) segments(r Rect, id string, labels []string, selected int, pick func(int)) {
	gap := 8
	w := (r.W - gap*(len(labels)-1)) / len(labels)
	for i, l := range labels {
		kind, n := btnPlain, i
		if i == selected {
			kind = btnOn
		}
		a.btn(Rect{r.X + i*(w+gap), r.Y, w, r.H}, fmt.Sprintf("%s%d", id, i), "", l, kind, func() { pick(n) })
	}
}

func (a *TouchApp) header(title string, back func()) {
	c, th := a.canvas, CurrentTheme()
	r := Rect{pageX - 6, 10, 48, 48}
	if a.pressedID == "back" {
		c.FillRoundRect(r.X, r.Y, r.W, r.H, 10, th.SurfaceAlt)
	}
	c.DrawSVG(r.X+11, r.Y+11, 26, "arrow_left", th.Text)
	c.DrawTTF(pageX+50, 23, FontTitle, title, th.Text)
	a.hit(Rect{pageX - 16, 0, 90, 66}, "back", back)
}

func (a *TouchApp) iconDisc(cx, cy, r int, icon string, fg Color) {
	c := a.canvas
	c.FillCircle(cx, cy, r, CurrentTheme().SurfaceAlt)
	sz := r * 6 / 5
	c.DrawSVG(cx-sz/2, cy-sz/2, sz, icon, fg)
}

func (a *TouchApp) infoCard(r Rect, id, icon, label, value string, fg Color, action func()) {
	c, th := a.canvas, CurrentTheme()
	a.card(r, id)
	a.iconDisc(r.X+34, r.Y+r.H/2, 20, icon, fg)
	c.DrawTTF(r.X+66, r.Y+r.H/2-24, FontSM, label, th.Muted)
	c.DrawTTF(r.X+66, r.Y+r.H/2-3, FontTitle, c.Fit(FontTitle, value, r.W-76), th.Text)
	a.hit(r, id, action)
}

// row is one line of a settings list; the control goes to the right of it.
func (a *TouchApp) row(y, h int, title, detail string) {
	c, th := a.canvas, CurrentTheme()
	c.FillRoundRect(pageX, y, pageW, h, 10, th.Surface)
	if detail == "" {
		c.DrawTTF(pageX+18, y+h/2-9, FontMDBold, title, th.Text)
		return
	}
	c.DrawTTF(pageX+18, y+h/2-20, FontMDBold, title, th.Text)
	c.DrawTTF(pageX+18, y+h/2+3, FontSM, c.Fit(FontSM, detail, 470), th.Muted)
}

func (a *TouchApp) ask(title, message, detail, confirm string, danger bool, yes func()) {
	a.modal = &touchModal{Title: title, Message: message, Detail: detail, Confirm: confirm, Danger: danger, OnYes: yes}
}

func durText(sec int) string {
	if sec < 60 {
		return "<1m"
	}
	if h := sec / 3600; h > 0 {
		return fmt.Sprintf("%dh %02dm", h, sec%3600/60)
	}
	return fmt.Sprintf("%dm", sec/60)
}

func tempText(m map[string]any) string {
	now, target := toFloat(m["temperature"]), toFloat(m["target"])
	if target > 0 {
		return fmt.Sprintf("%.0f / %.0f°C", now, target)
	}
	return fmt.Sprintf("%.0f°C", now)
}

func plainName(path string) string {
	n := filepath.Base(filepath.FromSlash(path))
	return strings.TrimSuffix(n, filepath.Ext(n))
}

func rgb(c [3]int) Color { return Color{byte(c[0]), byte(c[1]), byte(c[2])} }

// =============================================================================
// Pictures
// =============================================================================

// drawJobModel shows the running print: finished layers in the spool colour, the rest dimmed.
func (a *TouchApp) drawJobModel(x, y, size int, j JobStatus) {
	if j.Preview == "" {
		a.drawFilePicture(x, y, size, j.File, "")
		return
	}
	layer := j.Layer
	if !j.Active {
		layer = -1
	}
	key := fmt.Sprintf("%s|%d|%d|%v", j.Preview, size, layer, j.Colors)
	if a.modelKey != key {
		img := a.srv.preview.Image(j.Preview)
		if img == nil {
			a.drawFilePicture(x, y, size, j.File, "")
			return
		}
		a.modelKey, a.model = key, scaleImage(img.Paint(j.Colors, layer), size, size)
	}
	a.canvas.DrawImage(x, y, a.model)
}

// drawFilePicture shows the rendered part, else the slicer's own thumbnail, else an icon.
func (a *TouchApp) drawFilePicture(x, y, size int, file, key string) {
	c, th := a.canvas, CurrentTheme()
	if key != "" {
		id := fmt.Sprintf("%s@%d", key, size)
		img, ok := a.sprites[id]
		if !ok {
			if len(a.sprites) > 24 {
				a.sprites = map[string]*image.NRGBA{}
			}
			img = loadPNG(a.srv.preview.base(key)+".png", size)
			a.sprites[id] = img
		}
		if img != nil {
			c.DrawImage(x, y, img)
			return
		}
	}
	if img := a.slicerThumb(file); img != nil {
		id := fmt.Sprintf("t|%s@%d", file, size)
		if a.sprites[id] == nil {
			a.sprites[id] = scaleImage(img, size, size)
		}
		c.DrawImage(x, y, a.sprites[id])
		return
	}
	s := maxInt(24, size*2/5)
	c.DrawSVG(x+(size-s)/2, y+(size-s)/2, s, "cube", th.SurfaceHover)
}

// drawPrinter shows the printer with its real chamber light state.
func (a *TouchApp) drawPrinter(x, y, h int) {
	name := "printer"
	if a.led() {
		name = "printer_lit"
	}
	id := fmt.Sprintf("art|%s@%d", name, h)
	img, ok := a.sprites[id]
	if !ok {
		img = drawSVGArt(name, h)
		a.sprites[id] = img
	}
	if img != nil {
		a.canvas.DrawImage(x, y, img)
	}
}

func toNRGBA(src image.Image) *image.NRGBA {
	if n, ok := src.(*image.NRGBA); ok && n.Rect.Min == (image.Point{}) {
		return n
	}
	out := image.NewNRGBA(image.Rect(0, 0, src.Bounds().Dx(), src.Bounds().Dy()))
	draw.Draw(out, out.Bounds(), src, src.Bounds().Min, draw.Src)
	return out
}

func loadPNG(path string, size int) *image.NRGBA {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return nil
	}
	return scaleImage(toNRGBA(img), size, size)
}

func (a *TouchApp) slicerThumb(file string) *image.NRGBA {
	if file == "" || a.fileSource == "usb" && a.sub == "files" {
		return nil
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if img, seen := a.slicerThumbs[file]; seen {
		return img
	}
	if len(a.slicerThumbs) > 12 {
		a.slicerThumbs = map[string]*image.NRGBA{}
	}
	a.slicerThumbs[file] = nil
	go func() {
		full, _, err := a.srv.safeGcodePath(file)
		if err != nil {
			return
		}
		var info GcodeFileInfo
		enrichGcodeMetadata(full, &info, true)
		raw, err := base64.StdEncoding.DecodeString(info.ThumbnailB64)
		if err != nil || len(raw) == 0 {
			return
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(raw))
		if err != nil || cfg.Width > 1024 || cfg.Height > 1024 {
			return
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			return
		}
		a.cacheMu.Lock()
		a.slicerThumbs[file] = toNRGBA(img)
		a.cacheMu.Unlock()
		a.requestRedraw()
	}()
	return nil
}

// =============================================================================
// Frame
// =============================================================================

// touchFrame is the printer state one drawing pass works with.
type touchFrame struct {
	th     Theme
	st     map[string]any
	ext    map[string]any
	bed    map[string]any
	job    JobStatus
	prep   map[string]any
	alerts []HMSAlert
}

func (f *touchFrame) urgent() (n int) {
	for _, al := range f.alerts {
		if al.Severity != "info" {
			n++
		}
	}
	return n
}

func (a *TouchApp) render() {
	c, th := a.canvas, CurrentTheme()
	a.buttons = a.buttons[:0]
	c.Clear(th.Bg)

	f := &touchFrame{th: th, st: a.srv.klipper.GetStatusSnapshot(), job: a.srv.jobStatus(), prep: a.srv.prep.snapshot()}
	f.ext, _ = f.st["extruder"].(map[string]any)
	f.bed, _ = f.st["heater_bed"].(map[string]any)
	if a.srv.hms != nil {
		f.alerts, _ = a.srv.hms.Evaluate()["alerts"].([]HMSAlert)
	}

	a.renderSidebar(f)
	pages := map[string]func(*touchFrame){
		"home": a.pageHome, "home/files": a.pageFiles, "home/file": a.pageFile, "home/parts": a.pageParts,
		"control": a.pageControl, "control/fans": a.pageFans, "control/speed": a.pageSpeed, "control/motion": a.pageMotion,
		"control/nozzle": a.pageNozzle, "control/bed": a.pageBed, "control/preheat": a.pagePreheat, "control/height": a.pageHeight,
		"filament": a.pageFilament, "filament/dryer": a.pageDryer, "filament/options": a.pageFilamentOptions,
		"settings": a.pageSettings, "settings/calibration": a.pageCalibration, "settings/level": a.pageLevel,
		"settings/print": a.pagePrintOptions, "settings/network": a.pageNetwork, "settings/device": a.pageDevice,
		"health": a.pageHealth,
	}
	key := a.tab
	if a.sub != "" {
		key += "/" + a.sub
	}
	if draw := pages[key]; draw != nil {
		draw(f)
	} else {
		a.tab, a.sub = "home", ""
		a.pageHome(f)
	}

	a.cacheMu.RLock()
	msg, until := a.toastMsg, a.toastUntil
	a.cacheMu.RUnlock()
	if msg != "" && time.Now().Before(until) {
		msg = c.Fit(FontMDBold, msg, 620)
		tw, _ := c.MeasureTTF(FontMDBold, msg)
		r := Rect{pageX + (pageW-tw-48)/2, 424, tw + 48, 42}
		c.FillRoundRect(r.X, r.Y, r.W, r.H, 21, th.Text)
		c.DrawTTFCentered(r, FontMDBold, msg, th.Bg)
	}
	if a.modal != nil {
		a.renderModal(th)
	}
}

func (a *TouchApp) renderSidebar(f *touchFrame) {
	c, th := a.canvas, f.th
	c.FillRect(0, 0, sideW, c.H, th.Topbar)
	for i, t := range [][2]string{{"home", "nav_home"}, {"control", "nav_control"}, {"filament", "nav_filament"}, {"settings", "nav_settings"}, {"health", "nav_health"}} {
		id, y := t[0], i*80
		col := mix(th.Muted, th.Text, 0.2)
		if a.tab == id {
			col = th.Accent
		}
		if a.pressedID == "nav_"+id {
			c.FillRoundRect(10, y+10, 60, 60, 12, th.SurfaceAlt)
		}
		c.DrawSVG(22, y+22, 36, t[1], col)
		if n := f.urgent(); id == "health" && n > 0 {
			c.FillCircle(59, y+22, 10, th.DangerSolid)
			c.DrawTTFCentered(Rect{49, y + 12, 20, 20}, FontXS, fmt.Sprint(minInt(n, 9)), th.White)
		}
		a.hit(Rect{0, y, sideW, 80}, "nav_"+id, func() { a.open(id, "") })
	}
	// Emergency stop stays reachable from every page.
	c.FillRoundRect(14, 412, 52, 52, 26, th.DangerBg)
	c.DrawSVG(28, 426, 24, "power", th.Danger)
	a.hit(Rect{0, 402, sideW, 78}, "estop", func() {
		a.ask("Emergency stop", "Cut all heaters and motors right now?", "The print is lost. Restart the motion system afterwards in Settings.", "Stop now", true, func() {
			a.run("Emergency stop sent", a.srv.klipper.EmergencyStop)
		})
	})
}

func (a *TouchApp) renderModal(th Theme) {
	c, m := a.canvas, a.modal
	a.buttons = a.buttons[:0]
	c.FillRectAlpha(0, 0, c.W, c.H, Color{0, 0, 0}, 170)
	const mw, mh = 520, 244
	mx, my := (c.W-mw)/2, (c.H-mh)/2
	c.FillRoundRect(mx, my, mw, mh, 14, th.Surface)
	c.DrawTTF(mx+28, my+26, FontLG, m.Title, th.Text)
	for i, l := range c.Wrap(FontMD, m.Message, mw-56, 2) {
		c.DrawTTF(mx+28, my+66+i*22, FontMD, l, th.Text)
	}
	for i, l := range c.Wrap(FontSM, m.Detail, mw-56, 2) {
		c.DrawTTF(mx+28, my+116+i*20, FontSM, l, th.Muted)
	}
	a.btn(Rect{mx + 28, my + mh - 70, 224, 48}, "no", "", "Cancel", btnPlain, func() { a.modal = nil })
	bw := Rect{mx + mw - 252, my + mh - 70, 224, 48}
	bg, fg := th.PrimaryBg, th.PrimaryText
	if m.Danger {
		bg, fg = th.DangerSolid, th.White
	}
	c.DrawBtnIcon(bw, "", m.Confirm, bg, bg, fg, FontMDBold, a.pressedID == "yes")
	a.hit(bw, "yes", func() {
		a.modal = nil
		if m.OnYes != nil {
			m.OnYes()
		}
	})
}
