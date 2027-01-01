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
	"sync/atomic"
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
	skipCal    bool   // leave out calibration for calFile
	calFile    string
	calPage    int
	testPick   int
	flowPick   int     // chosen filament on the flow calibration page; -1: not chosen yet
	flowKind   int     // material on the external spool
	flowTemp   float64 // 0: the usual one
	fineTest   bool
	wizard     wifiWizard
	keyLine    touchText // the password of the web page while it is typed
	keyErr     string
	extSpool   bool      // the page for the amount is about the spool on the holder
	edit       *slotEdit // what is being chosen for a slot; nil outside that page
	pauseLayer int       // the layer chosen on the page for pauses
	box        int       // the ACE that is shown, by its number
	queuePage  int
	later      laterPick
	newPIN     string
	unclogKind int
	phoneOut   bool
	qr         *qrCode
	qrText     string
	newsPage   int // of the list of changes
	newsKey    string
	newsLines  []string

	cacheMu      sync.RWMutex // guards everything below; goroutines write to it
	toastMsg     string
	toastUntil   time.Time
	goHome       bool // a task has started
	cachedIP     string
	cachedLED    bool
	cachedFiles  []GcodeFileInfo
	filesLoading bool
	filesWanted  string                  // the source the list is asked for; the one being read may be an older wish
	filesReading map[string]bool         // the sources that are being read now
	filesAgain   map[string]bool         // asked for once more while it was being read
	slicerThumbs map[string]*image.NRGBA // nil value: looked up, none found

	sprites map[string]*image.NRGBA
	// Pictures of files are read next to the screen. Reading one took a few hundredths of a
	// second, and a page of files stood still for all of them together.
	spriteAt   map[string]uint64 // the picture of the screen in which a sprite was last used
	spriteBusy map[string]bool   // being read
	spriteDone chan spriteJob
	spriteLoad sync.Mutex  // one at a time: the printer has one processor
	partsBusy  atomic.Bool // the parts of the print are being read
	frames     uint64
	modelKey   string
	model      *image.NRGBA
	modelFor   string        // the file and size that model shows
	modelBusy  bool          // a new picture is being painted
	modelAt    time.Time     // when the last one was started
	modelDone  chan modelJob // the painter hands it over here

	redraw chan struct{}

	health  uiHealth
	rest    restState
	stale   bool   // the canvas is older than what it should show, because the display is off
	shown   []byte // the picture that is on the display
	shownAt time.Time
	snaps   chan chan []byte // somebody wants a copy of the picture
	taps    chan TouchEvent  // touches that come from the web page
}

func NewTouchApp(s *OpenS1Server, w, h int) *TouchApp {
	return &TouchApp{
		srv: s, canvas: NewCanvas(w, h), tab: "home", jogStep: 10, pushLen: 25, fileSource: "internal", dryHours: 4, flowPick: -1,
		cachedIP: getLocalIP(), cachedLED: GetChamberLED(),
		slicerThumbs: map[string]*image.NRGBA{}, sprites: map[string]*image.NRGBA{}, spriteAt: map[string]uint64{}, spriteBusy: map[string]bool{}, spriteDone: make(chan spriteJob, 8), redraw: make(chan struct{}, 1), snaps: make(chan chan []byte), taps: make(chan TouchEvent), modelDone: make(chan modelJob, 1),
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

// startTask begins something that takes a while and shows it on the home page. A message tells when
// it is done.
func (a *TouchApp) startTask(start func() error) {
	a.run("", func() error {
		err := start()
		if err == nil {
			a.cacheMu.Lock()
			a.goHome = true
			a.cacheMu.Unlock()
		}
		return err
	})
}

func (a *TouchApp) open(tab, sub string) {
	a.tab, a.sub = tab, sub
	if sub == "flowcal" {
		a.flowPick = -1
	}
	switch {
	case sub == "files":
		a.refreshFiles()
	case tab == "settings" && sub == "wifi":
		a.srv.refreshWifi(a.requestRedraw)
	case tab == "settings" && sub == "network":
		a.srv.refreshWifiName(a.requestRedraw)
	}
}

// listFilesOf reads the files of a source. Replaced in tests.
var listFilesOf = func(a *TouchApp, src string) []GcodeFileInfo {
	if src == "usb" {
		return listUSBFiles()
	}
	return a.srv.listGcodeFiles()
}

// refreshFiles reads the list of the source that is shown, off the screen's own thread.
//
// Each source has its own reader. With one for both, a slow or stuck USB drive held up the
// printer's own list: "Printer" showed "Looking for files" until the drive was done.
func (a *TouchApp) refreshFiles() {
	src := a.fileSource
	a.cacheMu.Lock()
	if a.filesWanted != src {
		a.cachedFiles = nil // what is there belongs to the source that was left
	}
	a.filesWanted, a.filesLoading = src, true
	if a.filesReading[src] {
		// Asked for again while it is read, after a file was deleted for example: what is on its
		// way may be older than the wish, so it is read once more.
		a.filesAgain[src] = true
		a.cacheMu.Unlock()
		return
	}
	if a.filesReading == nil {
		a.filesReading, a.filesAgain = map[string]bool{}, map[string]bool{}
	}
	a.filesReading[src] = true
	a.cacheMu.Unlock()
	go func() {
		for {
			list := listFilesOf(a, src)
			a.cacheMu.Lock()
			if a.filesAgain[src] {
				a.filesAgain[src] = false
				a.cacheMu.Unlock()
				continue
			}
			delete(a.filesReading, src)
			// Printer and USB tapped one after the other: a list that was on its way belongs to
			// the source that was left, and used to be shown under the other one.
			if a.filesWanted == src {
				a.cachedFiles, a.filesLoading = list, false
			}
			a.cacheMu.Unlock()
			break
		}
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

// handleTouch says whether a button did its work.
func (a *TouchApp) handleTouch(ev TouchEvent) (acted bool) {
	if ev.Down {
		a.pressedID = ""
		for i := len(a.buttons) - 1; i >= 0; i-- {
			if a.buttons[i].Rect.Contains(ev.X, ev.Y) {
				a.pressedID = a.buttons[i].ID
				return false
			}
		}
		return false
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
				// The taps after a key are the next letters. They are not dropped (see loop).
				return !isKey(b.ID)
			}
			return false
		}
	}
	return false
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
	key, shows := fmt.Sprintf("%s|%d|%d|%v", j.Preview, size, layer, j.Colors), fmt.Sprintf("%s|%d", j.Preview, size)
	// Painting the part up to a layer took a few tenths of a second on the printer, at every
	// layer, and the screen answered nothing meanwhile. It is done next to the screen now; the
	// picture of the layer before stays until the new one is there.
	take := func() {
		select {
		case d := <-a.modelDone:
			a.modelBusy, a.modelKey, a.model, a.modelFor = false, d.key, d.img, d.shows
		default:
		}
	}
	take()
	fresh := a.modelFor != shows // another file: there is nothing to keep showing
	if a.modelKey != key && !a.modelBusy && (fresh || time.Since(a.modelAt) >= modelEvery) {
		a.modelBusy, a.modelAt = true, time.Now()
		preview, colors := j.Preview, append([][3]int(nil), j.Colors...)
		inBackground(func() {
			var out *image.NRGBA
			if img := a.srv.preview.Image(preview); img != nil {
				out = scaleImage(img.Paint(colors, layer), size, size)
			}
			a.modelDone <- modelJob{key, shows, out} // room for one, and one painter at a time
			a.requestRedraw()
		})
		take() // tests paint at once
	}
	if a.model == nil || a.modelFor != shows {
		a.drawFilePicture(x, y, size, j.File, "")
		return
	}
	a.canvas.DrawImage(x, y, a.model)
}

// modelEvery is the shortest time between two pictures of a part that grows: thin layers follow
// each other within seconds, and painting takes the processor that the print needs as well.
var modelEvery = 3 * time.Second

type modelJob struct {
	key, shows string
	img        *image.NRGBA
}

// drawFilePicture shows the rendered part, else the slicer's own thumbnail, else an icon.
func (a *TouchApp) drawFilePicture(x, y, size int, file, key string) {
	c, th := a.canvas, CurrentTheme()
	if key != "" {
		id := fmt.Sprintf("%s@%d", key, size)
		a.takeSprites()
		img, ok := a.sprites[id]
		if !ok && !a.spriteBusy[id] {
			a.trimSprites()
			a.spriteBusy[id] = true
			path := a.srv.preview.base(key) + ".png"
			inBackground(func() {
				a.spriteLoad.Lock()
				img := loadPNG(path, size)
				a.spriteLoad.Unlock()
				a.spriteDone <- spriteJob{id, img}
				a.requestRedraw()
			})
			a.takeSprites() // tests read at once
			img, ok = a.sprites[id]
		}
		if ok {
			// Also when there is no such picture: that is known now, and would be asked again
			// after every tidying up.
			a.spriteAt[id] = a.frames
		}
		if img != nil {
			c.DrawImage(x, y, img)
			return
		}
	}
	if img := a.slicerThumb(file); img != nil {
		id := fmt.Sprintf("t|%s@%d", file, size)
		if a.sprites[id] == nil {
			a.trimSprites()
			a.sprites[id] = scaleImage(img, size, size)
		}
		a.spriteAt[id] = a.frames
		c.DrawImage(x, y, a.sprites[id])
		return
	}
	s := maxInt(24, size*2/5)
	c.DrawSVG(x+(size-s)/2, y+(size-s)/2, s, "cube", th.SurfaceHover)
}

type spriteJob struct {
	id  string
	img *image.NRGBA // nil: there is no such picture
}

// takeSprites puts the pictures that have been read where the screen finds them.
func (a *TouchApp) takeSprites() {
	for {
		select {
		case d := <-a.spriteDone:
			delete(a.spriteBusy, d.id)
			a.sprites[d.id] = d.img
		default:
			return
		}
	}
}

const spriteKeep = 24

// trimSprites makes room for another picture. Before 1.1.12 all of them were thrown away at
// once, the drawing of the printer included, which then had to be made again.
func (a *TouchApp) trimSprites() {
	if len(a.sprites) < spriteKeep {
		return
	}
	for id := range a.sprites {
		if !strings.HasPrefix(id, "art|") && a.spriteAt[id]+1 < a.frames {
			delete(a.sprites, id)
			delete(a.spriteAt, id)
		}
	}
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
	a.frames++
	a.takeSprites()
	a.buttons = a.buttons[:0]
	c.Clear(th.Bg)

	f := &touchFrame{th: th, st: a.srv.klipper.GetStatusSnapshot(), job: a.srv.jobStatus(), prep: a.srv.prep.snapshot()}
	f.ext, _ = f.st["extruder"].(map[string]any)
	f.bed, _ = f.st["heater_bed"].(map[string]any)
	a.cacheMu.Lock()
	if a.goHome {
		a.goHome = false
		a.tab, a.sub = "home", ""
	}
	a.cacheMu.Unlock()
	if a.srv.hms != nil {
		f.alerts, _ = a.srv.hms.Evaluate()["alerts"].([]HMSAlert)
	}

	if !a.inWifiWizard() { // a password that was typed is not kept
		a.wizard = wifiWizard{}
	}
	if a.tab != "settings" || a.sub != "webkey" {
		a.keyLine, a.keyErr = touchText{}, ""
	}
	if a.tab != "settings" || a.sub != "pin" {
		a.newPIN = ""
	}
	if a.tab != "filament" || a.sub != "spool" {
		a.extSpool = false
	}
	if a.tab != "filament" || a.sub != "slot" && a.sub != "spool" {
		a.edit = nil
	}

	defer a.darken()
	if a.rest.locked {
		a.pageLocked(f)
		if a.modal != nil { // only the emergency stop can ask something here
			a.renderModal(th)
		}
		return
	}
	a.renderSidebar(f)
	pages := map[string]func(*touchFrame){
		"home": a.pageHome, "home/files": a.pageFiles, "home/file": a.pageFile, "home/parts": a.pageParts, "home/pauses": a.pagePauses, "home/queue": a.pageQueue, "home/later": a.pageLater,
		"control": a.pageControl, "control/fans": a.pageFans, "control/speed": a.pageSpeed, "control/motion": a.pageMotion,
		"control/nozzle": a.pageNozzle, "control/bed": a.pageBed, "control/preheat": a.pagePreheat, "control/height": a.pageHeight,
		"filament": a.pageFilament, "filament/dryer": a.pageDryer, "filament/options": a.pageFilamentOptions, "filament/slot": a.pageSlot, "filament/spool": a.pageSpool,
		"settings": a.pageSettings, "settings/calibration": a.pageCalibration, "settings/flowcal": a.pageFlowCal, "settings/flowtest": a.pageFlowTest, "settings/layertest": a.pageLayerTest, "settings/ghosttest": a.pageGhostTest, "settings/filaments": a.pageFilaments, "settings/level": a.pageLevel,
		"settings/print": a.pagePrintOptions, "settings/camera": a.pageCamera, "settings/engine": a.pageEngine, "settings/network": a.pageNetwork, "settings/wifi": a.pageWifi, "settings/wifikey": a.pageWifiKey, "settings/wifigo": a.pageWifiGo, "settings/webkey": a.pageWebKey, "settings/extras": a.pageExtras, "settings/screen": a.pageScreen, "settings/pin": a.pagePIN, "settings/unclog": a.pageUnclog, "settings/phone": a.pagePhone, "settings/device": a.pageDevice, "settings/update": a.pageUpdate,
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
	} else if n := a.noticeNow(); n != nil {
		a.renderNotice(th, *n)
	}
}

// noticeNow is the message that is shown. What went well waits while a print is prepared or runs:
// it would lie over Pause and Stop. The browser shows it all the same.
func (a *TouchApp) noticeNow() *Notice {
	ps, _ := a.srv.klipper.GetStatusSnapshot()["print_stats"].(map[string]any)
	busy := a.srv.activePrintState() != "" || a.srv.printEnding(strings.ToLower(toString(ps["state"]))) != "" || a.srv.prep.snapshot()["active"] == true
	return a.srv.notices.nextOf(func(n Notice) bool { return !n.Print && !(busy && n.OK) })
}

// renderNotice shows how something ended. It stays until it is confirmed.
func (a *TouchApp) renderNotice(th Theme, n Notice) {
	c := a.canvas
	a.buttons = a.buttons[:0]
	c.FillRectAlpha(0, 0, c.W, c.H, Color{0, 0, 0}, 170)
	const mw = 560
	lines := c.Wrap(FontMD, n.Text, mw-56, 6)
	mh := 164 + len(lines)*24
	mx, my := (c.W-mw)/2, (c.H-mh)/2
	c.FillRoundRect(mx, my, mw, mh, 14, th.Surface)
	a.emergencyButton(th)
	icon, col := "check", th.Ok
	if !n.OK {
		icon, col = "alert", th.Amber
	}
	c.DrawSVG(mx+26, my+22, 34, icon, col)
	c.DrawTTF(mx+74, my+27, FontLG, c.Fit(FontLG, n.Title, mw-100), th.Text)
	for i, l := range lines {
		c.DrawTTF(mx+28, my+74+i*24, FontMD, l, th.Text)
	}
	ok := Rect{mx + 28, my + mh - 74, mw - 56, 52}
	if n.Page != "" {
		half := (mw - 56 - 12) / 2
		a.btn(Rect{ok.X, ok.Y, half, ok.H}, "n_ok", "", "Later", btnPlain, func() { a.srv.notices.confirm(n.ID) })
		label := "Choose now"
		if n.Page == "update" || n.Page == "queue" {
			label = "Show it"
		}
		a.btn(Rect{ok.X + half + 12, ok.Y, half, ok.H}, "n_go", "", label, btnPrimary, func() {
			a.srv.notices.confirm(n.ID)
			if n.Page == "queue" {
				a.open("home", "queue")
				return
			}
			a.open("settings", n.Page)
		})
		return
	}
	a.btn(ok, "n_ok", "", "OK", btnPrimary, func() { a.srv.notices.confirm(n.ID) })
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
	a.emergencyButton(th)
}

// emergencyButton stays reachable from every page, also under a message.
func (a *TouchApp) emergencyButton(th Theme) {
	c := a.canvas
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
