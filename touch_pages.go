package main

import (
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// =============================================================================
// Home
// =============================================================================

func (a *TouchApp) pageHome(f *touchFrame) {
	j := f.job
	jobID := fmt.Sprintf("%s|%d", j.File, j.Run)
	finished := !j.Active && j.File != "" && (j.State == "complete" || j.State == "cancelled" || j.State == "error") && a.dismissed != jobID
	if j.Task && a.srv.guide.on() {
		a.pageUnclog(f)
		return
	}
	if j.Task {
		a.renderTask(f)
		return
	}
	if j.Active || finished {
		a.renderJob(f, jobID)
		return
	}
	c, th := a.canvas, f.th
	hot := toFloat(f.ext["target"]) > 0 || toFloat(f.ext["temperature"]) > 50
	a.drawPrinter(pageX+62, 14, 262)

	tx := pageX + 366
	title, lines, col := "Ready to print", []string{"Send a print from OrcaSlicer to", nonEmpty(a.ip(), "(connecting to Wi-Fi)")}, th.Accent
	if !a.srv.klipper.IsConnected() {
		title, lines, col = "Connecting", []string{"Waiting for the motion system"}, th.Amber
	} else if msg := toString(f.prep["error"]); msg != "" {
		title, lines, col = "Print did not start", c.Wrap(FontMD, msg, 300, 4), th.Danger
	} else if a.srv.resuming() {
		title, lines, col = "Continuing the print", []string{"Heating up, this takes a few minutes"}, th.Amber
	} else if r := a.srv.resumeInfo(); r != nil {
		title, col = "Print was interrupted", th.Amber
		lines = []string{c.Fit(FontMD, plainName(r.File), 310), fmt.Sprintf("Stopped at layer %d of %d, %.0f%% done", r.Layer, r.Layers, r.Progress*100)}
		a.btn(Rect{tx, 206, 150, 56}, "h_resume", "play", "Continue", btnPrimary, func() {
			a.ask("Continue the print", "Is the part still stuck to the plate?", "Clear the plate around it first. The printer heats up and moves right away. Watch the first lines.", "Continue", false, func() {
				a.run("Continuing the print", func() error { return a.srv.answerResume(true) })
			})
		})
		a.btn(Rect{tx + 162, 206, 138, 56}, "h_forget", "", "Discard", btnPlain, func() {
			a.ask("Discard the print", "Forget the saved position?", "The print cannot be continued afterwards.", "Discard", true, func() {
				a.run("Discarded", func() error { return a.srv.answerResume(false) })
			})
		})
	} else if p := a.srv.queue.later(); p != nil {
		title, lines = "Planned print", []string{c.Fit(FontMD, plainName(p.File), 310), a.srv.laterText(p)}
		if p.Drying {
			lines[1] += ", drying"
		}
		a.btn(Rect{tx, 206, 300, 56}, "h_later", "clock", "Show the plan", btnPlain, func() { a.open("home", "queue") })
	} else if n := len(a.srv.queue.items()); n > 0 {
		a.btn(Rect{tx, 206, 300, 56}, "h_queue", "layers", fmt.Sprintf("Waiting list: %d", n), btnPlain, func() { a.open("home", "queue") })
	}
	c.FillRect(tx-16, 96, 3, 30, col)
	c.DrawTTF(tx, 99, FontXL, title, th.Text)
	for i, l := range lines {
		c.DrawTTF(tx, 142+i*22, FontMD, l, th.Muted)
	}

	r := Rect{pageX, 288, 330, 176}
	a.card(r, "h_files")
	files, _ := a.files()
	if len(files) > 0 && a.fileSource == "internal" {
		a.drawFilePicture(r.X+14, r.Y+18, 140, files[0].Path, files[0].Preview)
	} else {
		c.DrawSVG(r.X+54, r.Y+58, 60, "cube", th.SurfaceHover)
	}
	c.DrawTTF(r.X+172, r.Y+66, FontTitle, "Print files", th.Text)
	c.DrawTTF(r.X+172, r.Y+94, FontSM, fmt.Sprintf("%d on the printer", len(files)), th.Muted)
	a.hit(r, "h_files", func() { a.open("home", "files") })

	s := Rect{pageX + 346, 288, pageW - 346, 176}
	a.card(s, "")
	w := s.W / 3
	cell := func(i int, icon, value, label string, fg Color, tab, sub string) {
		x := s.X + i*w
		if i > 0 {
			c.FillRect(x, s.Y+26, 1, s.H-52, th.Divider)
		}
		c.DrawSVG(x+(w-38)/2, s.Y+38, 38, icon, fg)
		c.DrawTTFCentered(Rect{x, s.Y + 90, w, 26}, FontTitle, value, th.Text)
		c.DrawTTFCentered(Rect{x, s.Y + 118, w, 22}, FontSM, label, th.Muted)
		a.hit(Rect{x, s.Y, w, s.H}, "h_c"+icon, func() { a.open(tab, sub) })
	}
	heat := th.Muted
	if hot {
		heat = th.Nozzle
	}
	cell(0, "nozzle", fmt.Sprintf("%.0f°C", toFloat(f.ext["temperature"])), "Nozzle", heat, "control", "nozzle")
	net, netCol := "Online", th.Ok
	if a.ip() == "" {
		net, netCol = "Offline", th.Muted
	}
	cell(1, "wifi", net, "Wi-Fi", netCol, "settings", "network")
	if n := f.urgent(); n > 0 {
		cell(2, "alert", fmt.Sprint(n), "To check", th.Amber, "health", "")
	} else {
		cell(2, "check", "OK", "Health", th.Ok, "health", "")
	}
}

// renderTask shows what the printer is doing when it is not a print.
func (a *TouchApp) renderTask(f *touchFrame) {
	c, th, j := a.canvas, f.th, f.job
	a.card(Rect{pageX, 16, pageW, 352}, "")
	a.drawPrinter(pageX+40, 40, 300)
	x, w := pageX+350, pageR-pageX-350-24
	c.FillCircle(x+6, 71, 5, th.Accent)
	c.DrawTTF(x+18, 61, FontMDBold, "Working", th.Accent)
	c.DrawTTF(x, 92, FontXL, c.Fit(FontXL, j.File, w), th.Text)
	for i, l := range c.Wrap(FontMD, j.Stage, w, 4) {
		c.DrawTTF(x, 136+i*24, FontMD, l, th.Text)
	}
	if j.CanStop {
		a.btn(Rect{x, 284, w, 60}, "j_stop", "stop", "Stop", btnDanger, func() {
			a.ask("Stop", "Stop "+strings.ToLower(j.File[:1])+j.File[1:]+"?", "The step that is running may still finish first.", "Stop", true, func() { a.run("Stopping", a.srv.cancelPrint) })
		})
	} else {
		c.DrawTTF(x, 300, FontSM, "This cannot be stopped halfway.", th.Muted)
		c.DrawTTF(x, 320, FontSM, "A message tells you when it is done.", th.Muted)
	}
	a.statusStrip(f, 384)
}

// renderJob is the page shown while printing and until a finished print is put away.
func (a *TouchApp) renderJob(f *touchFrame, jobID string) {
	c, th, j := a.canvas, f.th, f.job
	left := Rect{pageX, 16, 344, 352}
	a.card(left, "")
	a.drawJobModel(left.X+10, left.Y+14, 324, j)

	x, w := left.X+left.W+22, pageR-(left.X+left.W+22)
	col := th.Accent
	switch {
	case j.Paused:
		col = th.Amber
	case j.State == "error" || j.State == "cancelled":
		col = th.Danger
	}
	c.FillCircle(x+6, 29, 5, col)
	c.DrawTTF(x+18, 19, FontMDBold, c.Fit(FontMDBold, j.Stage, w-18), col)
	for i, l := range c.Wrap(FontTitle, plainName(j.File), w, 2) {
		c.DrawTTF(x, 42+i*24, FontTitle, l, th.Text)
	}

	c.DrawTTF(x-2, 92, FontHuge, fmt.Sprintf("%.0f%%", math.Floor(j.Progress*100)), th.Text)
	big, small := "", ""
	switch {
	case !j.Active:
		big, small = durText(j.Elapsed), "print time"
	case j.State == "preparing":
		small = "starting soon"
	case j.Remaining >= 0:
		big, small = durText(j.Remaining), "left"
		if now, ok := a.srv.localNow(); ok { // the printer does not know the time on its own
			small = "left, ends " + now.Add(time.Duration(j.Remaining)*time.Second).Format("15:04")
		}
	}
	c.DrawTTFRight(pageR, 102, FontXL, big, th.Text)
	c.DrawTTFRight(pageR, 134, FontSM, small, th.Muted)
	c.DrawProgressBar(x, 164, w, 8, j.Progress, th.SurfaceAlt, col)

	if j.Layers > 0 {
		c.DrawSVG(x, 184, 18, "layers", th.Muted)
		text := fmt.Sprintf("Layer %d / %d", j.Layer, j.Layers)
		c.DrawTTF(x+26, 185, FontMD, text, th.Text)
		if j.Active && !j.Task {
			tw, _ := c.MeasureTTF(FontMD, text)
			mark := th.Accent
			if a.pressedID == "j_lay" {
				mark = th.Text
			}
			c.DrawSVG(x+26+tw+10, 183, 20, "pause", mark)
			if len(j.PauseAt) > 0 {
				c.DrawTTF(x+26+tw+34, 185, FontMD, pauseText(j.PauseAt[:1]), th.Accent)
			}
			a.hit(Rect{x, 173, min(tw+100, w-110), 42}, "j_lay", func() { a.pauseLayer = 0; a.open("home", "pauses") })
		}
	}
	if n := minInt(len(j.Colors), 6); n > 0 {
		mw, _ := c.MeasureTTF(FontMD, j.Material)
		c.DrawTTF(pageR-mw, 185, FontMD, j.Material, th.Text)
		for i := 0; i < n; i++ {
			cx := pageR - mw - 16 - (n-1-i)*18
			c.FillCircle(cx, 193, 8, mix(rgb(j.Colors[i]), th.Text, 0.25))
			c.FillCircle(cx, 193, 7, rgb(j.Colors[i]))
		}
	}

	if j.Paused && j.Why != "" {
		r := Rect{x, 216, w, 64}
		a.card(r, "")
		for i, l := range c.Wrap(FontSM, j.Why, w-28, 3) {
			c.DrawTTF(r.X+14, r.Y+5+i*18, FontSM, l, th.Amber)
		}
	} else if j.Active && j.State != "preparing" {
		r := Rect{x, 216, w, 60}
		a.card(r, "")
		unsaved := a.srv.liveTrim()
		c.DrawTTF(r.X+14, r.Y+11, FontSMBold, "Nozzle height", th.Text)
		c.DrawTTF(r.X+14, r.Y+31, FontSM, fmt.Sprintf("%+.2f mm", j.ZOffset), th.Muted)
		if unsaved != 0 {
			a.btn(Rect{r.X + 124, r.Y + 9, 76, 42}, "j_zsave", "", "Keep", btnPrimary, func() {
				a.srv.SaveZTrim()
				a.toast("Saved for all future prints")
			})
		}
		a.hit(Rect{r.X, r.Y, 122, r.H}, "j_z", func() { a.open("control", "height") })
		a.btn(Rect{r.X + r.W - 118, r.Y + 9, 52, 42}, "j_zdn", "down", "", btnPlain, a.nudgeZ(-0.02))
		a.btn(Rect{r.X + r.W - 60, r.Y + 9, 52, 42}, "j_zup", "up", "", btnPlain, a.nudgeZ(0.02))
	} else if notes, _ := f.prep["notes"].([]string); j.State == "preparing" && len(notes) > 0 {
		for i, l := range c.Wrap(FontSM, strings.Join(notes, ". "), w, 3) {
			c.DrawTTF(x, 218+i*19, FontSM, l, th.Muted)
		}
	}

	bw := (w - 20) / 3
	at := func(i int) Rect { return Rect{x + i*(bw+10), 290, bw, 78} }
	stop := func() {
		a.ask("Stop print", "Stop this print and park the toolhead?", "It cannot be continued afterwards.", "Stop print", true, func() {
			a.run("Stopping the print", a.srv.cancelPrint)
		})
	}
	switch {
	case !j.Active:
		half := (w - 10) / 2
		if q := a.srv.nextInList(); q != nil && a.srv.testOf(j.File) == "" {
			a.tallBtn(at(0), "j_again", "refresh", "Again", btnPlain, func() { a.confirmPrint(j.File, "") })
			a.tallBtn(at(1), "j_next", "play", "Next", btnPlain, func() { a.askNext(*q) })
			a.tallBtn(at(2), "j_done", "check", "Done", btnPrimary, func() {
				a.dismissed = jobID
				a.srv.notices.remove(func(n Notice) bool { return n.Print })
			})
			break
		}
		a.tallBtn(Rect{x, 290, half, 78}, "j_again", "refresh", "Print again", btnPlain, func() { a.confirmPrint(j.File, "") })
		if t := a.srv.flowTest(); t != nil && t.File == j.File {
			a.tallBtn(Rect{x + half + 10, 290, half, 78}, "j_done", "check", "Choose the best pad", btnPrimary, func() { a.dismissed = jobID; a.open("settings", "flowtest") })
			break
		}
		if t := a.srv.layerTest(); t != nil && t.File == j.File {
			a.tallBtn(Rect{x + half + 10, 290, half, 78}, "j_done", "check", "Choose the best pad", btnPrimary, func() { a.dismissed = jobID; a.open("settings", "layertest") })
			break
		}
		if t := a.srv.ghostTest(); t != nil && t.File == j.File {
			a.tallBtn(Rect{x + half + 10, 290, half, 78}, "j_done", "check", "Choose the section", btnPrimary, func() { a.dismissed = jobID; a.open("settings", "ghosttest") })
			break
		}
		a.tallBtn(Rect{x + half + 10, 290, half, 78}, "j_done", "check", "Done", btnPrimary, func() {
			a.dismissed = jobID
			a.srv.notices.remove(func(n Notice) bool { return n.Print }) // the browser need not ask again
		})
	case j.State == "preparing":
		if j.CanSkip {
			half := (w - 10) / 2
			a.tallBtn(Rect{x, 290, half, 78}, "j_skip", "play", "Skip calibration", btnPlain, func() {
				if a.srv.prep.requestSkip() {
					a.toast("The print starts after this step")
				}
			})
			a.tallBtn(Rect{x + half + 10, 290, half, 78}, "j_stop", "stop", "Cancel", btnDanger, stop)
			break
		}
		a.tallBtn(Rect{x, 290, w, 78}, "j_stop", "stop", "Cancel", btnDanger, stop)
	default:
		if j.Paused {
			a.tallBtn(at(0), "j_go", "play", "Resume", btnPrimary, func() { a.gcode("RESUME", "Resuming") })
		} else {
			a.tallBtn(at(0), "j_pause", "pause", "Pause", btnPlain, func() { a.gcode("PAUSE", "Pausing") })
		}
		a.tallBtn(at(1), "j_stop", "stop", "Stop", btnDanger, stop)
		a.tallBtn(at(2), "j_parts", "cube", "Skip part", btnPlain, func() { a.objPage = 0; a.open("home", "parts") })
	}
	a.statusStrip(f, 384)
}

func (a *TouchApp) nudgeZ(d float64) func() {
	return func() {
		a.run(fmt.Sprintf("Nozzle %s by %.2f mm", map[bool]string{true: "lower", false: "higher"}[d < 0], math.Abs(d)), func() error { return a.srv.AdjustZ(d) })
	}
}

func (a *TouchApp) statusStrip(f *touchFrame, y int) {
	c, th := a.canvas, f.th
	a.card(Rect{pageX, y, pageW, 80}, "")
	fan, _ := f.st["fan"].(map[string]any)
	light := "Off"
	lightCol := th.Muted
	if a.led() {
		light, lightCol = "On", th.Amber
	}
	cells := []struct {
		icon, value string
		col         Color
		act         func()
	}{
		{"nozzle", tempText(f.ext), th.Nozzle, func() { a.open("control", "nozzle") }},
		{"bed", tempText(f.bed), th.Bed, func() { a.open("control", "bed") }},
		{"gauge", speedName(f.job), th.Text, func() { a.open("control", "speed") }},
		{"fan", fmt.Sprintf("%.0f%%", toFloat(fan["speed"])*100), th.Text, func() { a.open("control", "fans") }},
		{"bulb", light, lightCol, a.toggleLight},
	}
	widths := []int{164, 160, 144, 108, 112}
	x := pageX
	for i, cl := range cells {
		if i > 0 {
			c.FillRect(x, y+22, 1, 36, th.Divider)
		}
		id := "s_" + cl.icon
		if a.pressedID == id {
			c.FillRoundRect(x+4, y+6, widths[i]-8, 68, 8, th.SurfaceAlt)
		}
		tw, _ := c.MeasureTTF(FontMDBold, cl.value)
		sx := x + (widths[i]-26-8-tw)/2
		c.DrawSVG(sx, y+27, 26, cl.icon, cl.col)
		c.DrawTTF(sx+34, y+31, FontMDBold, cl.value, th.Text)
		a.hit(Rect{x, y, widths[i], 80}, id, cl.act)
		x += widths[i]
	}
}

func (a *TouchApp) toggleLight() {
	next := !a.led()
	a.cacheMu.Lock()
	a.cachedLED = next
	a.cacheMu.Unlock()
	a.run("", func() error { return a.srv.SetLight(next) })
}

// =============================================================================
// Files
// =============================================================================

func (a *TouchApp) pageFiles(f *touchFrame) {
	c, th := a.canvas, f.th
	a.header("Print files", func() { a.open("home", "") })
	pick := func(src string) func() {
		return func() {
			a.fileSource, a.filePage = src, 0
			a.refreshFiles() // it also puts the list of the other source away
		}
	}
	kInt, kUSB := btnOn, btnPlain
	if a.fileSource == "usb" {
		kInt, kUSB = btnPlain, btnOn
	}
	a.btn(Rect{pageX + 244, 14, 118, 42}, "f_int", "", "Printer", kInt, pick("internal"))
	a.btn(Rect{pageX + 370, 14, 118, 42}, "f_usb", "usb", "USB", kUSB, pick("usb"))

	a.btn(Rect{pageX + 190, 14, 46, 42}, "f_ref", "refresh", "", btnPlain, a.refreshFiles)

	files, loading := a.files()
	pages := maxInt(1, (len(files)+filesPer-1)/filesPer)
	a.filePage = maxInt(0, minInt(a.filePage, pages-1))
	a.btn(Rect{pageR - 172, 14, 48, 42}, "f_prev", "left", "", btnPlain, func() { a.filePage-- })
	c.DrawTTFCentered(Rect{pageR - 124, 14, 76, 42}, FontMD, fmt.Sprintf("%d / %d", a.filePage+1, pages), th.Muted)
	a.btn(Rect{pageR - 48, 14, 48, 42}, "f_next", "right", "", btnPlain, func() { a.filePage++ })

	if len(files) == 0 {
		msg := "No print files yet"
		if loading {
			msg = "Looking for files"
		}
		c.DrawSVG(pageX+pageW/2-32, 170, 64, "cube", th.SurfaceHover)
		c.DrawTTFCentered(Rect{pageX, 246, pageW, 30}, FontTitle, msg, th.Text)
		if !loading {
			c.DrawTTFCentered(Rect{pageX, 276, pageW, 24}, FontMD, "Send one from OrcaSlicer to "+nonEmpty(a.ip(), "the printer"), th.Muted)
		}
		return
	}
	const gw, gh, gap = 163, 192, 12
	for i := a.filePage * filesPer; i < minInt(len(files), (a.filePage+1)*filesPer); i++ {
		file, n := files[i], i%filesPer
		r := Rect{pageX + n%4*(gw+gap), 72 + n/4*(gh+gap), gw, gh}
		id := fmt.Sprintf("f_%d", n)
		a.card(r, id)
		a.drawFilePicture(r.X+(gw-124)/2, r.Y+6, 124, file.Path, file.Preview)
		c.DrawTTF(r.X+12, r.Y+138, FontSMBold, c.Fit(FontSMBold, plainName(file.Path), gw-24), th.Text)
		meta := fmt.Sprintf("%.1f MB", float64(file.Size)/(1<<20))
		if file.EstimatedTime > 0 {
			meta = durText(int(file.EstimatedTime))
		}
		c.DrawTTF(r.X+12, r.Y+161, FontSM, meta, th.Muted)
		a.hit(r, id, func() { a.selected = &file; a.open("home", "file") })
	}
}

func (a *TouchApp) pageFile(f *touchFrame) {
	c, th := a.canvas, f.th
	if a.selected == nil {
		a.open("home", "files")
		return
	}
	file := *a.selected
	a.header("Print", func() { a.open("home", "files") })
	left := Rect{pageX, 72, 344, 392}
	a.card(left, "")
	key := file.Preview
	if a.fileSource == "internal" && key == "" {
		if k := a.srv.preview.KeyFor(file.Path); a.srv.preview.Ready(k) { // finished since the list was read
			key = k
		}
	}
	a.drawFilePicture(left.X+14, left.Y+32, 316, file.Path, key)

	x, w := left.X+left.W+22, pageR-(left.X+left.W+22)
	for i, l := range c.Wrap(FontTitle, plainName(file.Path), w, 2) {
		c.DrawTTF(x, 76+i*24, FontTitle, l, th.Text)
	}
	var facts []string
	if file.EstimatedTime > 0 {
		facts = append(facts, durText(int(file.EstimatedTime)))
	}
	if in, ok := a.srv.preview.Info(key); ok {
		facts = append(facts, fmt.Sprintf("%d layers", in.Layers))
		if len(in.Materials) > 0 {
			facts = append(facts, in.Materials[0])
		}
	} else {
		facts = append(facts, fmt.Sprintf("%.1f MB", float64(file.Size)/(1<<20)))
	}
	c.DrawTTF(x, 130, FontMD, c.Fit(FontMD, strings.Join(facts, "  ·  "), w), th.Muted)

	st := a.srv.settings.Get()
	if a.calFile != file.Path { // skipping counts for one print only
		a.calFile, a.skipCal = file.Path, false
	}
	mode := 2
	switch {
	case a.skipCal:
		mode = 1
	case st.AutoCalibrate:
		mode = 0
	}
	a.segments(Rect{x, 158, w, 44}, "p_c", []string{"Automatic", "Skip", "My choice"}, mode, func(i int) {
		a.skipCal = i == 1
		if i != 1 {
			a.srv.settings.Update(func(s *OpenS1Settings) { s.AutoCalibrate = i == 0 })
		}
	})
	opt := func(i int, label string, on bool, set func(*OpenS1Settings)) {
		y := 210 + i*47
		c.FillRoundRect(x, y, w, 42, 10, th.Surface)
		c.DrawTTF(x+14, y+12, FontMD, c.Fit(FontMD, label, w-90), th.Text)
		a.toggle(x+w-68, y+5, fmt.Sprintf("p_%d", i), on, func() { a.srv.settings.Update(set) })
	}
	if a.skipCal {
		for i, l := range c.Wrap(FontMD, "This print starts without calibration and uses the last measurements.", w-28, 4) {
			c.DrawTTF(x+14, 224+i*24, FontMD, l, th.Muted)
		}
	} else {
		for i, o := range calSwitches(st) {
			opt(i, o.title, o.on, o.flip)
		}
	}
	opt(3, "Timelapse", st.TimelapseEnabled, func(s *OpenS1Settings) { s.TimelapseEnabled = !s.TimelapseEnabled })

	if a.fileSource == "internal" {
		a.btn(Rect{x, 404, 60, 60}, "p_del", "trash", "", btnDanger, func() {
			a.ask("Delete file", plainName(file.Path), "This removes it from the printer for good.", "Delete", true, func() {
				full, clean, err := a.srv.safeGcodePath(file.Path)
				if why := a.srv.fileInUse(clean); err == nil && why != "" {
					err = fmt.Errorf("Not deleted: %s", why)
				}
				if err == nil {
					err = os.Remove(full)
				}
				if err != nil {
					a.toast(truncateText(err.Error(), 80))
					return
				}
				_ = os.Remove(acmPath(full))
				a.srv.preview.Notify()
				a.selected = nil
				a.open("home", "files")
			})
		})
	}
	usb := ""
	if a.fileSource == "usb" {
		usb = file.Path
	}
	if usb == "" {
		a.srv.spoolWarning(file.Path) // has the file read by the time it is asked for
	}
	if usb == "" {
		a.btn(Rect{x + 72, 404, 106, 60}, "p_later", "clock", "Later", btnPlain, func() { a.open("home", "later") })
		a.btn(Rect{x + 190, 404, w - 190, 60}, "p_go", "play", "Print", btnPrimary, func() { a.confirmPrint(file.Path, usb) })
		return
	}
	a.btn(Rect{x + 72, 404, w - 72, 60}, "p_go", "play", "Print", btnPrimary, func() { a.confirmPrint(file.Path, usb) })
}

// confirmPrint asks about the plate, then starts. usb is the path on the USB drive, if any.
func (a *TouchApp) confirmPrint(path, usb string) {
	var opt PrintOptions
	if a.skipCal && a.calFile == path {
		opt.Calibration = calSkip
	}
	a.calFile = "" // the next print decides anew
	text := "Check that the build plate is empty and seated."
	if usb == "" {
		if short := a.srv.spoolWarning(path); short != "" {
			text = short + " " + text
		}
	}
	a.ask("Start print", plainName(path), text, "Start", false, func() {
		a.dismissed = ""
		a.open("home", "")
		a.run("Preparing the print", func() error {
			if usb != "" {
				clean, err := a.copyFromUSB(usb)
				if err != nil {
					return err
				}
				path = clean
			}
			return a.srv.startPrintFile(path, opt)
		})
	})
}

func (a *TouchApp) copyFromUSB(rel string) (string, error) {
	return a.srv.importFile(filepath.Join(usbRoot, filepath.FromSlash(rel)))
}

// importFile copies a file from the USB drive to the printer's own files, with the care an
// upload gets. While it is copied the home page still says "Ready to print", so the same file
// could be started a second time: the two copies then wrote through one temporary file, and the
// first print began from a file with a hole in it.
func (s *OpenS1Server) importFile(src string) (string, error) {
	if !s.importing.CompareAndSwap(false, true) {
		return "", fmt.Errorf("a file from the USB drive is still being copied. Wait for it")
	}
	defer s.importing.Store(false)
	s.ioBusy.Add(1)
	defer s.ioBusy.Add(-1)
	dst, clean, err := s.safeGcodePath(engineSafeName(filepath.Base(src)))
	if err != nil {
		return "", err
	}
	if why := s.fileInUse(clean); why != "" {
		return "", fmt.Errorf("%s on the printer is not replaced: %s", clean, why)
	}
	in, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("cannot read the USB drive: %w", err)
	}
	defer in.Close()
	// The engine writes its own files here too; a full disk would hurt more than a refused copy.
	room := int64(maxUpload)
	if _, free, ok := diskUsage(s.gcodeDir); ok {
		room = min(room, int64(free)-reserveUpload)
	}
	if st, err := in.Stat(); err == nil && st.Size() > room {
		return "", fmt.Errorf("not enough space on the printer for %s (%s). Delete old files first", clean, sizeText(uint64(st.Size())))
	}
	_ = os.MkdirAll(filepath.Dir(dst), 0755)
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".upload_*.tmp")
	if err != nil {
		return "", fmt.Errorf("copy failed: %w", err)
	}
	n, err := io.Copy(tmp, io.LimitReader(in, max(room, 0)+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > room {
		err = fmt.Errorf("not enough space on the printer. Delete old files first")
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("copy failed: %w", err)
	}
	s.preview.Notify()
	return clean, nil
}

func (a *TouchApp) pageParts(f *touchFrame) {
	c, th := a.canvas, f.th
	a.header("Skip a failed part", func() { a.open("home", "") })
	a.btn(Rect{pageR - 210, 12, 210, 46}, "o_mesh", "grid", "Level under parts", btnPlain, func() {
		a.run("Leveling under the parts", func() error {
			fp := PrintFootprint{}
			if full, clean, err := a.srv.safeGcodePath(f.job.File); f.job.File != "" && err == nil {
				fp = ParseGcodeFootprintCached(full, clean)
			}
			cmd, _ := BuildAdaptiveMeshPlan(fp, a.srv.settings.Get().MeshGridSize)
			return a.srv.RunUserGcode("G28\n" + cmd)
		})
	})
	var objs []PrintObject
	read := a.partsRead(f.job.File)
	if read {
		objs, _ = a.srv.GetLiveObjectsSnapshot("")["objects"].([]PrintObject)
	}
	const px, py, ps = pageX, 72, 392
	a.card(Rect{px, py, ps, ps}, "")
	for g := 1; g < 5; g++ {
		c.FillRect(px+g*ps/5, py+10, 1, ps-20, th.Divider)
		c.FillRect(px+10, py+g*ps/5, ps-20, 1, th.Divider)
	}
	skip := func(o PrintObject) func() {
		return func() {
			if o.Excluded {
				return
			}
			a.ask("Skip this part", o.Name, "The printer leaves it unfinished and completes all the others.", "Skip part", true, func() {
				a.gcode(fmt.Sprintf(`EXCLUDE_OBJECT NAME="%s"`, strings.ReplaceAll(o.Name, `"`, "")), "Skipping the part")
			})
		}
	}
	colors := func(o PrintObject) (Color, Color, string) {
		switch {
		case o.Excluded:
			return th.DangerBg, th.Danger, "Skipped"
		case o.Current:
			return th.AccentBg, th.Accent, "Printing"
		}
		return th.SurfaceAlt, th.Text, ""
	}
	for i, o := range objs {
		x0, x1 := px+int(o.MinX/250*ps), px+int(o.MaxX/250*ps)
		y0, y1 := py+ps-int(o.MaxY/250*ps), py+ps-int(o.MinY/250*ps)
		r := Rect{x0, y0, maxInt(24, x1-x0), maxInt(24, y1-y0)}
		bg, fg, _ := colors(o)
		c.FillRoundRect(r.X, r.Y, r.W, r.H, 6, bg)
		c.StrokeRoundRect(r.X, r.Y, r.W, r.H, 6, fg)
		c.DrawTTFCentered(r, FontMDBold, fmt.Sprint(i+1), fg)
		a.hit(r, fmt.Sprintf("o_m%d", i), skip(o))
	}
	x, w := px+ps+16, pageR-(px+ps+16)
	if !read {
		c.DrawTTF(x, 80, FontMD, "Reading the parts of this print", th.Muted)
		return
	}
	if len(objs) == 0 {
		for i, l := range c.Wrap(FontMD, "This print has no separate parts. Turn on Label objects in OrcaSlicer to be able to skip one.", w, 5) {
			c.DrawTTF(x, 80+i*22, FontMD, l, th.Muted)
		}
		return
	}
	const per = 6
	pages := (len(objs) + per - 1) / per
	a.objPage = maxInt(0, minInt(a.objPage, pages-1))
	for i := a.objPage * per; i < minInt(len(objs), (a.objPage+1)*per); i++ {
		o := objs[i]
		_, fg, tag := colors(o)
		r := Rect{x, 72 + i%per*56, w, 50}
		id := fmt.Sprintf("o_%d", i%per)
		a.card(r, id)
		c.DrawTTF(r.X+14, r.Y+16, FontMDBold, fmt.Sprint(i+1), fg)
		c.DrawTTF(r.X+42, r.Y+16, FontMD, c.Fit(FontMD, o.Name, w-140), th.Text)
		c.DrawTTFRight(r.X+w-12, r.Y+17, FontSM, tag, fg)
		a.hit(r, id, skip(o))
	}
	if pages > 1 {
		a.btn(Rect{x, 418, 60, 46}, "o_prev", "left", "", btnPlain, func() { a.objPage-- })
		c.DrawTTFCentered(Rect{x + 60, 418, w - 120, 46}, FontMD, fmt.Sprintf("%d / %d", a.objPage+1, pages), th.Muted)
		a.btn(Rect{x + w - 60, 418, 60, 46}, "o_next", "right", "", btnPlain, func() { a.objPage++ })
	}
}

// partsRead tells whether the parts of the file that is printing are known. They are read next to
// the screen: after Open S1 has started anew during a print, the first look at this page went
// through the whole file and the screen stood still for as long as that took.
func (a *TouchApp) partsRead(file string) bool {
	full, clean, err := a.srv.safeGcodePath(file)
	if file == "" || err != nil || footprintKnown(full) {
		return true
	}
	if a.partsBusy.CompareAndSwap(false, true) {
		inBackground(func() {
			ParseGcodeFootprintCached(full, clean)
			a.partsBusy.Store(false)
			a.requestRedraw()
		})
	}
	return footprintKnown(full) // tests read at once
}

// =============================================================================
// Controls
// =============================================================================

func speedName(j JobStatus) string {
	if j.SpeedMode == "custom" {
		return fmt.Sprintf("%d%%", j.Speed)
	}
	return speedTitle(j.SpeedMode)
}

func speedTitle(mode string) string {
	switch mode {
	case "silent":
		return "Silent"
	case "sport":
		return "Sport"
	case "ludicrous":
		return "Ludicrous"
	}
	return "Standard"
}

func (a *TouchApp) fanSpeeds(f *touchFrame) [3]int {
	var out [3]int
	for i, k := range []string{"fan", "fan_generic box_fan", "fan_generic air_filter_fan"} {
		m, _ := f.st[k].(map[string]any)
		out[i] = int(toFloat(m["speed"])*100 + 0.5)
	}
	return out
}

func (a *TouchApp) pageControl(f *touchFrame) {
	c, th := a.canvas, f.th
	fans, on := a.fanSpeeds(f), 0
	for _, v := range fans {
		if v > 0 {
			on++
		}
	}
	fanText := "All off"
	if on > 0 {
		fanText = fmt.Sprintf("%d running", on)
	}
	a.drawPrinter(pageX+346, 108, 292)
	a.infoCard(Rect{pageX, 16, 238, 84}, "c_fans", "fan", "Fans", fanText, th.Text, func() { a.open("control", "fans") })
	a.infoCard(Rect{pageX + 250, 16, 212, 84}, "c_speed", "gauge", "Speed", speedName(f.job), th.Text, func() { a.open("control", "speed") })
	a.infoCard(Rect{pageX + 474, 16, pageW - 474, 84}, "c_motion", "move", "Motion", "X Y Z", th.Text, func() { a.open("control", "motion") })
	a.infoCard(Rect{pageX, 112, 238, 108}, "c_nozzle", "nozzle", "Nozzle and extruder", tempText(f.ext), th.Nozzle, func() { a.open("control", "nozzle") })
	a.infoCard(Rect{pageX, 232, 238, 108}, "c_bed", "bed", "Heated bed", tempText(f.bed), th.Bed, func() { a.open("control", "bed") })
	a.infoCard(Rect{pageX, 352, 238, 112}, "c_level", "grid", "Bed leveling", meshText(f.st), th.Text, func() { a.open("settings", "level") })

	a.btn(Rect{pageX + 250, 408, 238, 56}, "c_heat", "flame", "Preheat", btnPlain, func() { a.open("control", "preheat") })
	r := Rect{pageR - 188, 408, 188, 56}
	c.FillRoundRect(r.X, r.Y, r.W, r.H, 10, th.Surface)
	bulb := th.Muted
	if a.led() {
		bulb = th.Amber
	}
	c.DrawSVG(r.X+16, r.Y+16, 24, "bulb", bulb)
	c.DrawTTF(r.X+50, r.Y+18, FontTitle, "Light", th.Text)
	a.toggle(r.X+r.W-70, r.Y+12, "c_light", a.led(), a.toggleLight)
	a.hit(r, "c_light", a.toggleLight)
}

func (a *TouchApp) toControl() { a.open("control", "") }

func (a *TouchApp) pageFans(f *touchFrame) {
	a.header("Fans", a.toControl)
	a.btn(Rect{pageR - 140, 12, 140, 46}, "fn_off", "fan", "All off", btnPlain, func() {
		a.gcode("M106 S0\nSET_FAN_SPEED FAN=box_fan SPEED=0\nSET_FAN_SPEED FAN=air_filter_fan SPEED=0", "All fans off")
	})
	c, th, now := a.canvas, f.th, a.fanSpeeds(f)
	for i, fan := range []struct{ name, detail, cmd string }{
		{"Part cooling", "Cools the plastic as it leaves the nozzle", "M106 S%d"},
		{"Auxiliary", "Extra cooling for fast prints", "SET_FAN_SPEED FAN=box_fan SPEED=%.2f"},
		{"Air filter", "Pulls chamber air through the filter", "SET_FAN_SPEED FAN=air_filter_fan SPEED=%.2f"},
	} {
		y := 72 + i*132
		a.card(Rect{pageX, y, pageW, 120}, "")
		col := th.Muted
		if now[i] > 0 {
			col = th.Accent
		}
		a.iconDisc(pageX+36, y+34, 20, "fan", col)
		c.DrawTTF(pageX+70, y+14, FontMDBold, fan.name, th.Text)
		c.DrawTTF(pageX+70, y+36, FontSM, fan.detail, th.Muted)
		c.DrawTTFRight(pageR-18, y+22, FontXL, fmt.Sprintf("%d%%", now[i]), th.Text)
		levels := []int{0, 25, 50, 75, 100}
		sel := (now[i] + 12) / 25
		a.segments(Rect{pageX + 14, y + 64, pageW - 28, 44}, fmt.Sprintf("fn%d_", i), []string{"Off", "25%", "50%", "75%", "100%"}, sel, func(n int) {
			var cmd string
			if i == 0 {
				cmd = fmt.Sprintf(fan.cmd, levels[n]*255/100)
			} else {
				cmd = fmt.Sprintf(fan.cmd, float64(levels[n])/100)
			}
			a.gcode(cmd, fmt.Sprintf("%s fan %d%%", fan.name, levels[n]))
		})
	}
}

func (a *TouchApp) pageSpeed(f *touchFrame) {
	a.header("Print speed", a.toControl)
	c, th := a.canvas, f.th
	cur := f.job.SpeedMode
	for i, m := range [][2]string{{"silent", "Quieter and slower"}, {"standard", "As sliced"}, {"sport", "Faster than sliced"}, {"ludicrous", "Fastest, for rough parts"}} {
		r := Rect{pageX + i%2*(pageW/2+6), 72 + i/2*152, pageW/2 - 6, 140}
		id := "sp_" + m[0]
		a.card(r, id)
		disc, text := th.Text, th.Text
		if cur == m[0] {
			c.FillRoundRect(r.X, r.Y, r.W, r.H, 10, th.AccentBg)
			c.StrokeRoundRect(r.X, r.Y, r.W, r.H, 10, th.Accent)
			disc, text = th.Accent, th.Accent
		}
		a.iconDisc(r.X+46, r.Y+70, 26, "gauge", disc)
		c.DrawTTF(r.X+92, r.Y+46, FontXL, speedTitle(m[0]), text)
		c.DrawTTF(r.X+92, r.Y+82, FontMD, m[1], th.Muted)
		mode := m[0]
		a.hit(r, id, func() {
			a.run("", func() error {
				_, pct, err := a.srv.ApplySpeedMode(mode)
				if err == nil {
					a.toast(fmt.Sprintf("%s, %d%%", speedTitle(mode), pct))
				}
				return err
			})
		})
	}
	c.DrawTTFCentered(Rect{pageX, 384, pageW, 26}, FontMD, fmt.Sprintf("Running at %d%% of the sliced speed.", f.job.Speed), th.Text)
	c.DrawTTFCentered(Rect{pageX, 410, pageW, 26}, FontMD, "The nozzle temperature does not change with it. Every print starts at 100%.", th.Muted)
}

func (a *TouchApp) pageMotion(f *touchFrame) {
	a.header("Motion", a.toControl)
	c, th := a.canvas, f.th
	tool, _ := f.st["toolhead"].(map[string]any)
	if pos, _ := tool["position"].([]any); len(pos) >= 3 {
		c.DrawTTFRight(pageR, 24, FontMD, fmt.Sprintf("X %.1f    Y %.1f    Z %.2f", toFloat(pos[0]), toFloat(pos[1]), toFloat(pos[2])), th.Muted)
	}
	jog := func(axis string, dir float64) func() {
		return func() {
			feed := 6000
			if axis == "Z" {
				feed = 600
			}
			a.gcode(fmt.Sprintf("G91\nG1 %s%.2f F%d\nG90", axis, a.jogStep*dir, feed), fmt.Sprintf("%s %+g mm", axis, a.jogStep*dir))
		}
	}
	l := Rect{pageX, 72, 392, 310}
	a.card(l, "")
	c.DrawTTF(l.X+18, l.Y+14, FontMDBold, "Toolhead", th.Text)
	bx, by := l.X+103, l.Y+52
	a.btn(Rect{bx + 63, by, 62, 74}, "m_y+", "up", "", btnPlain, jog("Y", 1))
	a.btn(Rect{bx - 32, by + 84, 86, 62}, "m_x-", "left", "", btnPlain, jog("X", -1))
	a.btn(Rect{bx + 63, by + 84, 62, 62}, "m_home", "nav_home", "", btnOn, func() { a.gcode("G28 X Y", "Homing X and Y") })
	a.btn(Rect{bx + 134, by + 84, 86, 62}, "m_x+", "right", "", btnPlain, jog("X", 1))
	a.btn(Rect{bx + 63, by + 156, 62, 74}, "m_y-", "down", "", btnPlain, jog("Y", -1))

	r := Rect{l.X + l.W + 12, 72, pageW - l.W - 12, 310}
	a.card(r, "")
	c.DrawTTF(r.X+18, r.Y+14, FontMDBold, "Bed", th.Text)
	a.btn(Rect{r.X + 18, r.Y + 52, 120, 74}, "m_z-", "up", "Up", btnPlain, jog("Z", -1))
	a.btn(Rect{r.X + 18, r.Y + 208, 120, 74}, "m_z+", "down", "Down", btnPlain, jog("Z", 1))
	a.btn(Rect{r.X + 18, r.Y + 136, 120, 62}, "m_hz", "nav_home", "Z", btnOn, func() { a.gcode("G28 Z", "Homing Z") })
	a.btn(Rect{r.X + 152, r.Y + 52, r.W - 170, 74}, "m_all", "nav_home", "All", btnPrimary, func() { a.gcode("G28", "Homing all axes") })
	a.btn(Rect{r.X + 152, r.Y + 136, r.W - 170, 146}, "m_off", "power", "Motors", btnPlain, func() { a.gcode("M84", "Motors released") })

	a.btn(Rect{pageX + 130, 12, 170, 46}, "m_zh", "nozzle", "Nozzle height", btnPlain, func() { a.open("control", "height") })

	steps := []float64{0.1, 1, 10, 50}
	sel := 0
	for i, s := range steps {
		if s == a.jogStep {
			sel = i
		}
	}
	a.segments(Rect{pageX, 398, pageW, 56}, "m_st", []string{"0.1 mm", "1 mm", "10 mm", "50 mm"}, sel, func(i int) { a.jogStep = steps[i] })
}

func (a *TouchApp) heaterCard(f *touchFrame, y int, id, icon string, m map[string]any, col Color, top int, cmd string, names []string, temps []int) {
	c, th := a.canvas, f.th
	a.card(Rect{pageX, y, pageW, 168}, "")
	a.iconDisc(pageX+42, y+48, 24, icon, col)
	c.DrawTTF(pageX+82, y+15, FontHuge, fmt.Sprintf("%.0f°", toFloat(m["temperature"])), th.Text)
	target := int(toFloat(m["target"]))
	label := "Off"
	if target > 0 {
		label = fmt.Sprintf("%d°C", target)
	}
	set := func(t int) func() {
		return func() {
			t := maxInt(0, minInt(top, t))
			a.gcode(fmt.Sprintf("%s S%d", cmd, t), fmt.Sprintf("Target %d°C", t))
		}
	}
	for i, d := range []int{-10, -5, 5, 10} {
		bx := pageR - 18 - 392 + i*68
		if i > 1 {
			bx += 120
		}
		a.btn(Rect{bx, y + 24, 60, 50}, fmt.Sprintf("%s%+d", id, d), "", fmt.Sprintf("%+d", d), btnPlain, set(target+d))
	}
	c.DrawTTFCentered(Rect{pageR - 18 - 392 + 128, y + 18, 128, 24}, FontSM, "Target", th.Muted)
	c.DrawTTFCentered(Rect{pageR - 18 - 392 + 128, y + 42, 128, 30}, FontXL, label, th.Text)
	sel := -1
	for i, t := range temps {
		if t == target {
			sel = i
		}
	}
	a.segments(Rect{pageX + 14, y + 104, pageW - 28, 50}, id+"p", names, sel, func(i int) { set(temps[i])() })
}

func (a *TouchApp) pageNozzle(f *touchFrame) {
	a.header("Nozzle and extruder", a.toControl)
	c, th := a.canvas, f.th
	a.heaterCard(f, 72, "n", "nozzle", f.ext, th.Nozzle, 320, "M104",
		[]string{"Off", "PLA 210", "PLA 220", "PETG 240", "ABS 260", "GF 280"}, []int{0, 210, 220, 240, 260, 280})

	l := Rect{pageX, 252, 338, 212}
	a.card(l, "")
	c.DrawTTF(l.X+18, l.Y+16, FontMDBold, "Extruder", th.Text)
	amounts, pick := []int{10, 25, 50}, 0
	for i, n := range amounts {
		if n == a.pushLen {
			pick = i
		}
	}
	a.segments(Rect{l.X + 18, l.Y + 48, l.W - 36, 44}, "n_len", []string{"10 mm", "25 mm", "50 mm"}, pick, func(i int) { a.pushLen = amounts[i] })
	push := func(mm int) func() {
		return func() {
			a.gcode(fmt.Sprintf("SAVE_GCODE_STATE NAME=opens1_ui\nM83\nG1 E%d F300\nRESTORE_GCODE_STATE NAME=opens1_ui", mm), fmt.Sprintf("Filament %+d mm", mm))
		}
	}
	a.tallBtn(Rect{l.X + 18, l.Y + 104, 145, 90}, "n_out", "up", "Retract", btnPlain, push(-a.pushLen))
	a.tallBtn(Rect{l.X + 175, l.Y + 104, 145, 90}, "n_in", "down", "Extrude", btnPlain, push(a.pushLen))

	r := Rect{l.X + l.W + 12, 252, pageW - l.W - 12, 212}
	a.card(r, "")
	c.DrawTTF(r.X+18, r.Y+16, FontMDBold, "Nozzle size", th.Text)
	c.DrawTTF(r.X+18, r.Y+38, FontSM, "Must match the nozzle that is fitted", th.Muted)
	sizes := []float64{0.2, 0.4, 0.6, 0.8}
	cur, sel := toFloat(f.ext["Nozzle_diameter"]), -1
	for i, s := range sizes {
		if math.Abs(s-cur) < 0.01 {
			sel = i
		}
	}
	a.segments(Rect{r.X + 18, r.Y + 72, r.W - 36, 122}, "n_sz", []string{"0.2", "0.4", "0.6", "0.8"}, sel, func(i int) {
		a.ask("Change nozzle size", fmt.Sprintf("Tell the printer it has a %.1f mm nozzle?", sizes[i]), "Choose the size that is really fitted.", "Change", false, func() {
			a.startTask(func() error { return a.srv.changeNozzle(sizes[i]) })
		})
	})
}

func (a *TouchApp) pageBed(f *touchFrame) {
	a.header("Heated bed", a.toControl)
	th := f.th
	a.heaterCard(f, 72, "b", "bed", f.bed, th.Bed, 120, "M140",
		[]string{"Off", "PLA 60", "PETG 80", "ABS 100"}, []int{0, 60, 80, 100})
	a.infoCard(Rect{pageX, 252, pageW, 100}, "b_lvl", "grid", "Bed leveling", meshText(f.st), th.Text, func() { a.open("settings", "level") })
	a.btn(Rect{pageX, 368, pageW, 64}, "b_cool", "", "Turn all heaters off", btnPlain, func() { a.gcode("TURN_OFF_HEATERS", "Heaters off") })
}

func (a *TouchApp) pagePreheat(f *touchFrame) {
	a.header("Preheat", a.toControl)
	c, th := a.canvas, f.th
	for i, m := range []struct {
		name        string
		nozzle, bed int
	}{{"PLA", 210, 60}, {"PETG", 240, 80}, {"ABS", 260, 100}} {
		r := Rect{pageX + i*(pageW/3+4), 72, pageW/3 - 8, 220}
		id := "ph_" + m.name
		a.card(r, id)
		a.iconDisc(r.X+r.W/2, r.Y+66, 30, "flame", th.Nozzle)
		c.DrawTTFCentered(Rect{r.X, r.Y + 112, r.W, 34}, FontXL, m.name, th.Text)
		c.DrawTTFCentered(Rect{r.X, r.Y + 150, r.W, 24}, FontMD, fmt.Sprintf("Nozzle %d°C", m.nozzle), th.Muted)
		c.DrawTTFCentered(Rect{r.X, r.Y + 174, r.W, 24}, FontMD, fmt.Sprintf("Bed %d°C", m.bed), th.Muted)
		a.hit(r, id, func() {
			a.run("Heating for "+m.name, func() error { return a.srv.preheat(m.name, float64(m.nozzle), float64(m.bed)) })
		})
	}
	half := pageW/2 - 8
	a.btn(Rect{pageX, 308, half, 64}, "ph_off", "", "Turn all heaters off", btnPlain, func() { a.gcode("TURN_OFF_HEATERS", "Heaters off") })
	// Heaters that were forgotten: the engine never switches them off by itself.
	idle, at := a.srv.settings.Get().IdleHeatMinutes, 0
	for i, m := range idleHeatSteps {
		if m <= idle {
			at = i
		}
	}
	set := func(d int) func() {
		return func() {
			next := idleHeatSteps[min(max(at+d, 0), len(idleHeatSteps)-1)]
			a.srv.settings.Update(func(s *OpenS1Settings) { s.IdleHeatMinutes = next })
		}
	}
	text := "never"
	if idle > 0 {
		text = fmt.Sprintf("%d min", idleHeatSteps[at])
	}
	rx := pageX + pageW/2 + 12
	c.DrawTTF(rx, 314, FontMD, "Off by itself", th.Text)
	c.DrawTTF(rx, 340, FontMD, "when forgotten", th.Muted)
	a.stepper(pageX+pageW-212, 318, 212, "ph_idle", text, set(-1), set(1))
	a.statusStrip(f, 384)
}

// pageHeight is the live nozzle height (Z offset) with fine steps, plus the value kept for all prints.
func (a *TouchApp) pageHeight(f *touchFrame) {
	back := a.toControl
	if f.job.Active {
		back = func() { a.open("home", "") }
	}
	a.header("Nozzle height", back)
	c, th := a.canvas, f.th
	a.card(Rect{pageX, 72, pageW, 184}, "")
	c.DrawTTF(pageX+20, 92, FontMD, "Now", th.Muted)
	c.DrawTTF(pageX+20, 114, FontXL, fmt.Sprintf("%+.3f mm", f.job.ZOffset), th.Text)
	c.DrawTTFRight(pageR-20, 92, FontMD, "Gaps between first layer lines: go lower.", th.Muted)
	c.DrawTTFRight(pageR-20, 114, FontMD, "Rough or see-through first layer: go higher.", th.Muted)
	steps := []float64{-0.05, -0.01, 0.01, 0.05}
	for i, d := range steps {
		icon := "down"
		if d > 0 {
			icon = "up"
		}
		w := (pageW - 40 - 36) / 4
		a.btn(Rect{pageX + 20 + i*(w+12), 170, w, 68}, fmt.Sprintf("z_%d", i), icon, fmt.Sprintf("%+.2f", d), btnPlain, a.nudgeZ(d))
	}
	a.row(272, 88, "Added to every print", "Applied when the first layer begins")
	trim := func(d float64) func() {
		return func() { a.srv.SetZTrim(a.srv.settings.Get().FirstLayerTrim + d) }
	}
	a.stepper(pageR-218, 294, 204, "z_t", fmt.Sprintf("%+.2f mm", a.srv.settings.Get().FirstLayerTrim), trim(-0.01), trim(0.01))
	live := a.srv.liveTrim()
	label, kind := fmt.Sprintf("Keep %+.2f mm for all prints", live), btnPrimary
	if live == 0 {
		label, kind = "No change to keep yet", btnPlain
	}
	a.btn(Rect{pageX, 376, pageW, 64}, "z_keep", "save", label, kind, func() {
		if live != 0 {
			a.srv.SaveZTrim()
			a.toast("Saved for all future prints")
		}
	})
}

// =============================================================================
// Filament
// =============================================================================

func (a *TouchApp) toFilament() { a.open("filament", "") }

// hubState returns the spool hub's slots even while an external spool is in use.
func hubState(st map[string]any) (slots []AceSlot, external bool, hub map[string]any) {
	fh, _ := st["filament_hub"].(map[string]any)
	external = truthy(fh["ext_spool"])
	copyFH := map[string]any{}
	for k, v := range fh {
		copyFH[k] = v
	}
	copyFH["ext_spool"] = 0
	slots, _ = aceSlots(map[string]any{"filament_hub": copyFH})
	if hubs, _ := fh["filament_hubs"].([]any); len(hubs) > 0 {
		hub, _ = hubs[0].(map[string]any)
	}
	return slots, external, hub
}

func dryerText(hub map[string]any) (string, bool) {
	d, _ := hub["dryer_status"].(map[string]any)
	if s := toString(d["status"]); s == "" || s == "stop" {
		return "Dryer off", false
	}
	return fmt.Sprintf("%.0f°C, %s left", toFloat(d["target_temp"]), durText(int(toFloat(d["remain_time"]))*60)), true
}

func (a *TouchApp) pageFilament(f *touchFrame) {
	c, th := a.canvas, f.th
	all, external, _ := hubState(f.st)
	box, boxes := a.shownBox(f.st)
	slots, hub := slotsOfBox(all, box.ID), box.Hub
	if len(slots) == 0 {
		c.DrawSpool(float64(pageX+pageW/2), 180, 170, nil, th, external)
		c.DrawTTFCentered(Rect{pageX, 290, pageW, 30}, FontTitle, "No ACE Pro connected", th.Text)
		c.DrawTTFCentered(Rect{pageX, 322, pageW, 24}, FontMD, "The printer uses the external spool.", th.Muted)
		return
	}
	n := minInt(len(slots), 4)
	if a.slot >= n {
		a.slot = 0
	}
	a.boxPicker(Rect{pageX, 4, min(len(boxes)*130, pageW), 44}, "a_b", f.st)
	const spoolY, step = 176, 112
	x0 := pageX + 76
	// Hub body behind the spools.
	c.FillRoundRect(pageX+8, 124, n*step+44, 150, 18, th.Surface)
	busY, headX := 316, pageX+236
	for i := 0; i < n; i++ {
		s := slots[i]
		cx := x0 + i*step
		var fill *Color
		name := "Empty"
		if s.Status != "empty" && s.Status != "" {
			col := rgb(brighten(s.Color))
			fill = &col
			name = nonEmpty(s.Type, "Unknown")
		}
		c.DrawTTFCentered(Rect{cx - step/2, 56, step, 24}, FontMDBold, c.Fit(FontMDBold, name, step-8), th.Text)
		for y := 84; y < 116; y += 6 {
			c.FillRect(cx, y, 1, 3, th.Muted)
		}
		c.DrawSpool(float64(cx), spoolY, 118, fill, th, i == a.slot)
		// Tube from the slot to the toolhead, in the filament's colour when loaded.
		col, wide := th.SurfaceHover, 2.0
		if s.Loaded && !external && fill != nil {
			col, wide = rgb(brighten(s.Color)), 5
		}
		if !s.Loaded || external {
			c.DrawLine(float64(cx), 274, float64(cx), float64(busY), wide, col, 255)
			c.DrawLine(float64(cx), float64(busY), float64(headX), float64(busY), wide, col, 255)
		}
		n := i
		a.hit(Rect{cx - step/2, 50, step, 176}, fmt.Sprintf("a_%d", i), func() {
			if a.slot == n { // the chosen one again
				a.editSlot(s)
				return
			}
			a.slot = n
		})
		// The number of the slot, and the way to say what is in it.
		id, pill := fmt.Sprintf("a_e%d", i), th.SurfaceAlt
		if a.pressedID == id {
			pill = th.SurfaceHover
		}
		c.FillRoundRect(cx-42, 236, 84, 34, 17, pill)
		c.DrawTTFCentered(Rect{cx - 38, 236, 40, 34}, FontMDBold, fmt.Sprint(s.Index+1), th.Text)
		c.DrawSVG(cx+6, 243, 20, "edit", th.Accent)
		a.hit(Rect{cx - step/2, 226, step, 54}, id, func() {
			a.slot = n
			a.editSlot(s)
		})
	}
	ex := pageR - 90
	c.DrawTTFCentered(Rect{ex - 60, 56, 120, 24}, FontMDBold, "External", th.Text)
	a.hit(Rect{ex - 56, 50, 112, 200}, "a_ext", func() { a.extSpool = true; a.open("filament", "spool") })
	for y := 84; y < 116; y += 6 {
		c.FillRect(ex, y, 1, 3, th.Muted)
	}
	c.DrawSpool(float64(ex), spoolY, 118, nil, th, external)
	tube := th.SurfaceHover
	if external {
		tube = th.Accent
	}
	c.DrawLine(float64(ex), 240, float64(ex), float64(busY), 2, tube, 255)
	c.DrawLine(float64(ex), float64(busY), float64(headX), float64(busY), 2, tube, 255)
	c.DrawLine(float64(headX), float64(busY), float64(headX), 348, 2, th.SurfaceHover, 255)
	if !external {
		for i := 0; i < n; i++ {
			if s := slots[i]; s.Loaded {
				col, cx := rgb(brighten(s.Color)), float64(x0+i*step)
				c.DrawLine(cx, 274, cx, float64(busY)+2.5, 5, col, 255)
				c.DrawLine(cx, float64(busY), float64(headX), float64(busY), 5, col, 255)
				c.DrawLine(float64(headX), float64(busY)-2.5, float64(headX), 348, 5, col, 255)
			}
		}
	}
	c.FillRoundRect(headX-22, 346, 44, 40, 8, th.SurfaceHover)
	c.FillCircle(headX, 366, 9, th.PrimaryBg)
	c.FillPoly([]Pt{{float64(headX - 10), 386}, {float64(headX + 10), 386}, {float64(headX + 4), 396}, {float64(headX - 4), 396}}, th.SurfaceHover, 255)

	// Dryer readout beside the hub.
	dry, drying := dryerText(hub)
	hx := pageX + n*step + 66
	col := th.Muted
	if drying {
		col = th.Amber
	}
	c.DrawSVG(hx, 160, 28, "drop", col)
	if t := toFloat(hub["temp"]); t > 0 {
		c.DrawTTF(hx-6, 192, FontMDBold, fmt.Sprintf("%.0f°C", t), th.Text)
	}

	s := slots[a.slot]
	c.DrawTTF(pageX, 412, FontTitle, fmt.Sprintf("Slot %d", s.Index+1), th.Text)
	state := map[bool]string{true: "In the nozzle", false: strings.ToUpper(s.Status[:minInt(1, len(s.Status))]) + s.Status[minInt(1, len(s.Status)):]}[s.Loaded]
	if left, known := a.srv.spools.left(fmt.Sprint(s.Index)); known && s.Status != "empty" {
		state = fmt.Sprintf("%.0f g left", left)
	}
	c.DrawTTF(pageX, 438, FontSM, state, th.Muted)
	bx := pageX + 128
	a.btn(Rect{bx, 408, 122, 56}, "a_load", "down", "Load", btnPrimary, func() {
		a.moveSpool("load", s.Index, fmt.Sprintf("Loading slot %d", s.Index+1))
	})
	a.btn(Rect{bx + 132, 408, 122, 56}, "a_unload", "up", "Unload", btnPlain, func() {
		a.moveSpool("unload", s.Index, fmt.Sprintf("Unloading slot %d", s.Index+1))
	})
	lbl := "Dryer"
	if drying {
		lbl = dry
	}
	a.btn(Rect{bx + 264, 408, pageR - bx - 264 - 132, 56}, "a_dry", "drop", lbl, btnPlain, func() { a.open("filament", "dryer") })
	a.btn(Rect{pageR - 122, 408, 122, 56}, "a_opt", "nav_control", "Options", btnPlain, func() { a.open("filament", "options") })
}

// shownBox is the ACE that the pages for filament are about.
func (a *TouchApp) shownBox(st map[string]any) (aceBox, []aceBox) {
	boxes := aceBoxes(st)
	for _, b := range boxes {
		if b.ID == a.box {
			return b, boxes
		}
	}
	if len(boxes) == 0 {
		return aceBox{}, nil
	}
	a.box = boxes[0].ID
	return boxes[0], boxes
}

// boxPicker chooses between several ACEs. With one there is nothing to choose.
func (a *TouchApp) boxPicker(r Rect, id string, st map[string]any) {
	boxes := aceBoxes(st)
	if len(boxes) < 2 {
		return
	}
	sel := 0
	names := make([]string, len(boxes))
	for i, b := range boxes {
		names[i] = fmt.Sprintf("ACE %d", b.ID+1)
		if b.ID == a.box {
			sel = i
		}
	}
	a.segments(r, id, names, sel, func(i int) { a.box, a.slot = boxes[i].ID, 0 })
}

func (a *TouchApp) pageDryer(f *touchFrame) {
	a.header("Filament dryer", a.toFilament)
	c, th := a.canvas, f.th
	box, boxes := a.shownBox(f.st)
	hub := box.Hub
	a.boxPicker(Rect{pageR - min(len(boxes)*110, 440), 12, min(len(boxes)*110, 440), 46}, "d_b", f.st)
	text, on := dryerText(hub)
	a.card(Rect{pageX, 72, pageW, 104}, "")
	col := th.Muted
	if on {
		col = th.Amber
	}
	a.iconDisc(pageX+52, 124, 28, "drop", col)
	c.DrawTTF(pageX+100, 98, FontXL, text, th.Text)
	c.DrawTTF(pageX+100, 134, FontMD, fmt.Sprintf("Inside %s: %.0f°C", boxName(box.ID, len(boxes)), toFloat(hub["temp"])), th.Muted)
	if on {
		a.btn(Rect{pageR - 168, 98, 150, 52}, "d_stop", "stop", "Stop", btnDanger, func() {
			a.run("Stopping the dryer", func() error { _, err := a.srv.klipper.StopACEDrying(box.ID); return err })
		})
	}
	c.DrawTTF(pageX, 200, FontMDBold, "Time", th.Text)
	hours := []int{4, 6, 8, 12}
	sel := 0
	for i, h := range hours {
		if h == a.dryHours {
			sel = i
		}
	}
	a.segments(Rect{pageX, 228, pageW, 52}, "d_h", []string{"4 h", "6 h", "8 h", "12 h"}, sel, func(i int) { a.dryHours = hours[i] })
	c.DrawTTF(pageX, 304, FontMDBold, "Start drying", th.Text)
	temps := []int{45, 50, 55}
	a.segments(Rect{pageX, 332, pageW, 76}, "d_t", []string{"PLA  45°C", "TPU  50°C", "PETG, ABS  55°C"}, -1, func(i int) {
		h := a.dryHours
		a.run(fmt.Sprintf("Drying at %d°C for %d h", temps[i], h), func() error {
			_, err := a.srv.klipper.StartACEDrying(box.ID, temps[i], h*60, 7000)
			return err
		})
	})
}

func (a *TouchApp) pageFilamentOptions(f *touchFrame) {
	a.header("Filament options", a.toFilament)
	st := a.srv.settings.Get()
	hubSet := func(key string, v any) {
		a.run("", func() error {
			_, err := a.srv.setHubConfig(map[string]any{key: v})
			return err
		})
	}
	refill, stuck := "When a spool runs out, continue with the same material and colour", "Pauses when the filament does not follow: a tangle or a clog"
	live := a.srv.klipper.GetStatusSnapshot()
	if on, known := hubSays(live, "auto_refill"); known && on != st.AceAutoRefill {
		refill = "The printer still reports this as " + map[bool]string{true: "on", false: "off"}[on]
	}
	canStuck := engineLooksAfter(live, "stuck")
	if !canStuck {
		stuck = "Anycubic's engine does this in its own way, always"
	}
	a.row(68, 74, "Automatic refill", refill)
	a.toggle(pageR-76, 89, "o_ref", st.AceAutoRefill, func() {
		ns := a.srv.settings.Update(func(s *OpenS1Settings) { s.AceAutoRefill = !s.AceAutoRefill })
		hubSet("auto_refill", boolInt(ns.AceAutoRefill))
	})
	a.row(150, 74, "Notice a stuck spool", stuck)
	if canStuck {
		a.toggle(pageR-76, 171, "o_st", st.AceClogDetect, func() {
			ns := a.srv.settings.Update(func(s *OpenS1Settings) { s.AceClogDetect = !s.AceClogDetect })
			hubSet("stuck_detect", boolInt(ns.AceClogDetect))
		})
	}
	a.row(232, 74, "Purge amount", "Filament flushed at a colour change. Less saves plastic")
	purge := func(d float64) func() {
		return func() {
			ns := a.srv.settings.Update(func(s *OpenS1Settings) {
				s.AceFlushMultiplier = math.Round(clampF(s.AceFlushMultiplier+d, 0.4, 2)*10) / 10
			})
			a.run("", func() error { return a.srv.setPurge(ns.AceFlushMultiplier) })
		}
	}
	a.stepper(pageR-218, 247, 204, "o_pg", fmt.Sprintf("%.1fx", st.AceFlushMultiplier), purge(-0.1), purge(0.1))
	a.row(314, 74, "Unload all slots", "Pulls every filament back onto its spool")
	a.btn(Rect{pageR - 152, 327, 138, 48}, "o_all", "", "Unload all", btnPlain, func() { a.moveSpool("unload_all", 0, "Unloading all slots") })
	a.row(396, 74, "Keep the spools tight", "Unloads in short pieces, so that no loop catches on other spools")
	a.toggle(pageR-76, 417, "o_ti", st.TightenSpool, func() {
		a.srv.settings.Update(func(s *OpenS1Settings) { s.TightenSpool = !s.TightenSpool })
	})
}

// moveSpool loads or unloads. The printer heats up for it by itself.
func (a *TouchApp) moveSpool(action string, slot int, label string) {
	if a.srv.activePrintState() != "paused" {
		label = ""
	}
	a.run(label, func() error {
		started, err := a.srv.filamentCommand(action, slot)
		if err == nil && started {
			a.startTask(func() error { return nil })
		}
		return err
	})
}

// =============================================================================
// Settings
// =============================================================================

func (a *TouchApp) toSettings() { a.open("settings", "") }

func (a *TouchApp) pageSettings(f *touchFrame) {
	c, th := a.canvas, f.th
	light := "Dark"
	if th.Name == "light" {
		light = "Light"
	}
	saved := a.srv.settings.Get()
	waiting := "Empty"
	if n := len(a.srv.queue.items()); n > 0 {
		waiting = fmt.Sprintf("%d prints", n)
	}
	firmware := "Open S1 " + OpenS1Version
	if r := a.srv.updates.offered(); r != nil {
		firmware = r.Version + " is available"
	}
	tiles := []struct {
		icon, name, detail string
		act                func()
	}{
		{"nav_control", "Calibration", "Flow, vibration, test", func() { a.open("settings", "calibration") }},
		{"grid", "Leveling", meshText(f.st), func() { a.open("settings", "level") }},
		{"play", "Print options", "Prints and engine", func() { a.open("settings", "print") }},
		{"wifi", "Network", nonEmpty(a.ip(), "Not connected"), func() { a.open("settings", "network") }},
		{"camera", "Failure watch", map[bool]string{true: "On", false: "Off"}[saved.SpaghettiEnabled], func() {
			a.srv.settings.Update(func(s *OpenS1Settings) { s.SpaghettiEnabled = !s.SpaghettiEnabled })
		}},
		{map[bool]string{true: "sun", false: "moon"}[th.Name == "light"], "Screen", light + ", rest, PIN", func() { a.open("settings", "screen") }},
		{"chip", "Firmware", firmware, func() { a.open("settings", "device") }},
		{"power", "Restart", "Printer or motion", func() { a.open("settings", "device") }},
		{"layers", "Waiting list", waiting, func() { a.open("home", "queue") }},
		{"bulb", "Light and air", "By themselves", func() { a.open("settings", "extras") }},
		{"phone", "On your phone", "At home, from outside", func() { a.open("settings", "phone") }},
		{"nozzle", "Unclog", "Step by step", func() { a.open("settings", "unclog") }},
	}
	const gw, gh, gap = 163, 142, 12
	for i, t := range tiles {
		r := Rect{pageX + i%4*(gw+gap), 16 + i/4*(gh+gap), gw, gh}
		id := fmt.Sprintf("st_%d", i)
		a.card(r, id)
		a.iconDisc(r.X+gw/2, r.Y+44, 28, t.icon, th.Text)
		c.DrawTTFCentered(Rect{r.X, r.Y + 82, gw, 26}, FontMDBold, t.name, th.Text)
		c.DrawTTFCentered(Rect{r.X, r.Y + 106, gw, 22}, FontSM, c.Fit(FontSM, t.detail, gw-16), th.Muted)
		a.hit(r, id, t.act)
	}
}

func meshPoints(st map[string]any) [][]float64 {
	bm, _ := st["bed_mesh"].(map[string]any)
	raw, _ := bm["probed_matrix"].([]any)
	if len(raw) == 0 {
		profs, _ := bm["profiles"].(map[string]any)
		def, _ := profs["default"].(map[string]any)
		raw, _ = def["points"].([]any)
	}
	var out [][]float64
	for _, r := range raw {
		cells, _ := r.([]any)
		var row []float64
		for _, v := range cells {
			row = append(row, toFloat(v))
		}
		if len(row) > 0 {
			out = append(out, row)
		}
	}
	return out
}

func meshRange(pts [][]float64) (lo, hi float64) {
	lo, hi = math.Inf(1), math.Inf(-1)
	for _, r := range pts {
		for _, v := range r {
			lo, hi = math.Min(lo, v), math.Max(hi, v)
		}
	}
	return lo, hi
}

func meshText(st map[string]any) string {
	pts := meshPoints(st)
	if len(pts) == 0 {
		return "Not measured"
	}
	lo, hi := meshRange(pts)
	return fmt.Sprintf("%.2f mm range", hi-lo)
}

func (a *TouchApp) pageLevel(f *touchFrame) {
	a.header("Bed leveling", a.toSettings)
	c, th := a.canvas, f.th
	l := Rect{pageX, 72, 300, 392}
	a.card(l, "")
	pts := meshPoints(f.st)
	if len(pts) > 0 {
		lo, hi := meshRange(pts)
		rows := len(pts)
		size := 268 / rows
		for r, row := range pts {
			for q, v := range row {
				t := 0.5
				if hi > lo {
					t = (v - lo) / (hi - lo)
				}
				col := mix(th.Bed, th.Ok, math.Min(1, t*2))
				if t > 0.5 {
					col = mix(th.Ok, th.Nozzle, t*2-1)
				}
				// The first row of the mesh is the front of the bed.
				cw := 268 / len(row)
				c.FillRoundRect(l.X+16+q*cw, l.Y+16+(rows-1-r)*size, cw-3, size-3, 4, col)
			}
		}
		c.DrawTTF(l.X+18, l.Y+300, FontXL, fmt.Sprintf("%.2f mm", hi-lo), th.Text)
		c.DrawTTF(l.X+18, l.Y+336, FontSM, fmt.Sprintf("Between %+.2f and %+.2f mm", lo, hi), th.Muted)
		c.DrawTTF(l.X+18, l.Y+356, FontSM, "Front of the bed is at the bottom", th.Muted)
	} else {
		c.DrawTTFCentered(Rect{l.X, l.Y + 170, l.W, 30}, FontTitle, "Not measured yet", th.Muted)
	}

	x, w := l.X+l.W+16, pageR-(l.X+l.W+16)
	st := a.srv.settings.Get()
	// Six settings and the button share the height of the page: 50 px each, 6 px apart.
	const rowH, pitch = 50, 56
	y := 72 - pitch
	line := func(title, detail string) {
		y += pitch
		c.FillRoundRect(x, y, w, rowH, 10, th.Surface)
		c.DrawTTF(x+16, y+6, FontMDBold, title, th.Text)
		c.DrawTTF(x+16, y+28, FontSM, detail, th.Muted)
	}
	flip := func(id string, on bool, change func(*OpenS1Settings)) {
		a.toggle(x+w-76, y+9, id, on, func() { a.srv.settings.Update(change) })
	}
	line("Points", "More is slower, finer")
	size := func(d int) func() {
		return func() {
			ns := a.srv.settings.Update(func(s *OpenS1Settings) { s.MeshGridSize += d })
			a.run("", func() error { return ApplyMeshGridToConfig(a.srv.printerCfg, ns.MeshGridSize) })
		}
	}
	a.stepper(x+w-196, y+3, 182, "l_n", fmt.Sprintf("%d x %d", st.MeshGridSize, st.MeshGridSize), size(-1), size(1))
	line("Level before each print", "In manual mode, too")
	flip("l_ad", st.AdaptiveMeshEnabled, func(s *OpenS1Settings) { s.AdaptiveMeshEnabled = !s.AdaptiveMeshEnabled })
	line("Only under the part", "A few points instead of the whole bed")
	flip("l_ar", st.AreaLeveling, func(s *OpenS1Settings) { s.AreaLeveling = !s.AreaLeveling })
	line("Quick bed check", "A few touches if the map still fits")
	flip("l_qc", st.QuickBedCheck, func(s *OpenS1Settings) { s.QuickBedCheck = !s.QuickBedCheck })
	line("Clean the nozzle first", "Wipe and press it, 2 minutes")
	flip("l_cl", st.CleanNozzle, func(s *OpenS1Settings) { s.CleanNozzle = !s.CleanNozzle })
	line("First layer height", "Added to every print")
	trim := func(d float64) func() {
		return func() { a.srv.SetZTrim(a.srv.settings.Get().FirstLayerTrim + d) }
	}
	a.stepper(x+w-196, y+3, 182, "l_z", fmt.Sprintf("%+.2f", st.FirstLayerTrim), trim(-0.01), trim(0.01))
	a.btn(Rect{x, y + pitch, w, 56}, "l_go", "grid", "Level the bed now", btnPrimary, func() {
		a.ask("Level the bed", fmt.Sprintf("Measure %d points?", st.MeshGridSize*st.MeshGridSize), "The plate must be empty and clean.", "Start", false, func() {
			a.startTask(func() error { return a.srv.startLeveling(st.MeshGridSize) })
		})
	})
}

func (a *TouchApp) pagePrintOptions(f *touchFrame) {
	a.header("Print options", a.toSettings)
	a.optionPager(1)
	st, eng := a.srv.settings.Get(), a.srv.engineNow()
	y := 72
	// Six lines share the height of the page: 58 px each, 8 px apart.
	const rowH, pitch = 58, 66
	line := func(id, title, detail string, on bool, flip func(*OpenS1Settings)) {
		a.row(y, rowH, title, detail)
		a.toggle(pageR-76, y+13, id, on, func() { a.srv.settings.Update(flip) })
		y += pitch
	}
	line("po_a", "Automatic calibration", "Before each print, only what is needed. You can skip it", st.AutoCalibrate, func(s *OpenS1Settings) { s.AutoCalibrate = !s.AutoCalibrate })
	for i, o := range calSwitches(st) {
		if i == 1 && !eng.CanFlow || i == 2 && !eng.CanVibration {
			o.detail = "Not in this version of the open engine"
		}
		line(fmt.Sprintf("po_%d", i), o.title, o.detail, o.on, o.flip)
	}
	line("po_3", "Timelapse", "Save a video of each print on the printer", st.TimelapseEnabled, func(s *OpenS1Settings) { s.TimelapseEnabled = !s.TimelapseEnabled })
	// The tune that greets a finished print: its switch, and its name, which steps to the next tune.
	tuneY := y
	line("po_5", "Tune when a print is done", "Played by the motors", st.FinishTune, func(s *OpenS1Settings) { s.FinishTune = !s.FinishTune })
	a.btn(Rect{pageR - 76 - 18 - 150, tuneY + 7, 150, 44}, "po_tn", "", tuneShortTitle(st.FinishTuneName), btnPlain, func() {
		a.srv.settings.Update(func(s *OpenS1Settings) { s.FinishTuneName = nextTuneKey(s.FinishTuneName) })
	})
}

// pageCamera holds what the camera looks after.
func (a *TouchApp) pageCamera(f *touchFrame) {
	a.header("Camera checks", a.toSettings)
	a.optionPager(2)
	st := a.srv.settings.Get()
	const rowH, pitch = 74, 84
	line := func(i int, title, detail string, on bool, flip func(*OpenS1Settings)) {
		y := 72 + i*pitch
		a.row(y, rowH, title, detail)
		a.toggle(pageR-76, y+21, fmt.Sprintf("pc_%d", i), on, func() { a.srv.settings.Update(flip) })
	}
	line(0, "Check the first layer", "Stops before layer 2 for a look, about a minute, and goes on by itself", st.FirstLayerCheck,
		func(s *OpenS1Settings) { s.FirstLayerCheck = !s.FirstLayerCheck })
	line(1, "Failure watch", "Looks for plastic on the plate where the print has none", st.SpaghettiEnabled,
		func(s *OpenS1Settings) { s.SpaghettiEnabled = !s.SpaghettiEnabled })
	line(2, "Pause when the print fails", "Needs Failure watch to be on", st.SpaghettiAutoPause,
		func(s *OpenS1Settings) { s.SpaghettiAutoPause = !s.SpaghettiAutoPause })
	c, th := a.canvas, f.th
	server := "A trained server on your own computer can help: see the web page."
	if st.FailureAI != "" {
		server = "Also asks " + st.FailureAI
	}
	for i, l := range []string{"The camera tells coloured filament from the plate. White, grey and black it cannot.", server} {
		c.DrawTTF(pageX+4, 336+i*28, FontMD, c.Fit(FontMD, l, pageW-8), th.Muted)
	}
}

func (a *TouchApp) pageNetwork(f *touchFrame) {
	a.header("Network", a.toSettings)
	c, th := a.canvas, f.th
	ip := nonEmpty(a.ip(), "not connected")
	a.card(Rect{pageX, 72, pageW, 232}, "")
	c.DrawSVG(pageX+24, 96, 40, "wifi", th.Accent)
	c.DrawTTF(pageX+84, 92, FontXL, ip, th.Text)
	where := "Everything stays on your own network. No cloud."
	if a.srv.outside.config().On {
		where = "The way from outside is on: Settings, On your phone."
	}
	c.DrawTTF(pageX+84, 126, FontMD, where, th.Muted)
	for i, l := range [][2]string{{"Wi-Fi", a.wifiLabel()}, {"In a browser", "http://" + ip}, {"In OrcaSlicer", ip + ":7125  (Klipper, Moonraker)"}, {"By name", "opens1.local"}} {
		c.DrawTTF(pageX+84, 166+i*32, FontMD, l[0], th.Muted)
		c.DrawTTF(pageX+220, 166+i*32, FontMDBold, c.Fit(FontMDBold, l[1], pageW-240), th.Text)
	}
	half := pageW/2 - 6
	a.btn(Rect{pageX, 320, half, 60}, "w_new", "wifi", "Choose a network", btnPrimary, a.openWifi)
	a.btn(Rect{pageX + half + 12, 320, half, 60}, "w_re", "refresh", "Reconnect Wi-Fi", btnPlain, func() {
		a.run("Reconnecting", func() error { return shellCommand(wifiReconnectScript) })
	})
	on := a.srv.auth.on()
	detail, label := "Everybody on your network can use the printer", "Set one"
	if on {
		detail, label = "OrcaSlicer needs this as API key:  "+a.srv.auth.key(), "Take it away"
	}
	a.row(396, 74, "Password for the web page: "+map[bool]string{true: "on", false: "off"}[on], detail)
	a.btn(Rect{pageR - 152, 409, 138, 48}, "w_pw", "", label, btnPlain, func() {
		if !on {
			a.keyLine, a.keyErr = touchText{max: 63, secret: true}, ""
			a.open("settings", "webkey")
			return
		}
		a.ask("Take the password away", "Everybody on your network can use the printer then.", "Every browser and OrcaSlicer come in without it.", "Take it away", true, func() {
			a.run("The password is gone", func() error {
				err := a.srv.auth.set("")
				if err == nil {
					a.srv.outside.closeNow()
				}
				return err
			})
		})
	})
}

const wifiReconnectScript = `[ -f /oem/usr/ko/cfg80211.ko ] && insmod /oem/usr/ko/cfg80211.ko 2>/dev/null
[ -f /oem/usr/ko/RTL8723DS.ko ] && insmod /oem/usr/ko/RTL8723DS.ko 2>/dev/null
ifconfig wlan0 up
killall wpa_supplicant udhcpc 2>/dev/null
sleep 1
wpa_supplicant -Dnl80211 -i wlan0 -c /userdata/wifi_cfg/wpa_supplicant.conf >/tmp/wpa.log 2>&1 &
sleep 2
udhcpc -b -i wlan0 >/tmp/udhcpc.log 2>&1 &`

func (a *TouchApp) pageDevice(f *touchFrame) {
	a.header("Firmware and restart", a.toSettings)
	line := func(i int, title, detail, id, label string, kind btnKind, act func()) {
		y := 72 + i*79
		a.row(y, 72, title, detail)
		if act != nil {
			a.btn(Rect{pageR - 132, y + 13, 118, 46}, id, "", label, kind, act)
		}
	}
	build := "Build " + BuildID
	if _, free, ok := diskUsage(a.srv.gcodeDir); ok {
		build += ", " + sizeText(free) + " free"
	}
	news, kind := "Updates", btnPlain
	if a.srv.updates.offered() != nil {
		news, kind = "Update", btnPrimary
	}
	line(0, "Open S1 "+OpenS1Version, build, "dv_up", news, kind, func() { a.open("settings", "update") })
	line(1, "Save the configuration", "Writes calibration results to printer.cfg", "dv_sv", "Save", btnPrimary, func() {
		a.gcode("SAVE_CONFIG", "Saving printer.cfg")
	})
	line(2, "Restart the motion system", "Needed after an emergency stop", "dv_fw", "Restart", btnPlain, func() {
		a.ask("Restart the motion system", "Restart it now?", "A running print would be lost.", "Restart", true, func() {
			a.run("Restarting", func() error { a.srv.restartMotion(); return nil })
		})
	})
	line(3, "Restart the printer", "Takes about a minute", "dv_re", "Restart", btnPlain, func() {
		a.ask("Restart the printer", "Restart it now?", "A running print would be lost.", "Restart", true, func() {
			systemCommand("reboot")
			a.toast("Restarting")
		})
	})
	line(4, "Go back to Anycubic firmware", "Open S1 files stay on the printer", "dv_st", "Restore", btnDanger, func() {
		a.ask("Restore Anycubic firmware", "Return to the original start-up?", "The printer restarts with the Anycubic screen.", "Restore", true, func() {
			systemCommand("sh", "/userdata/opens1/restore_stock.sh")
			a.toast("Restoring")
		})
	})
}

// systemCommand and shellCommand are replaced in tests.
var (
	systemCommand = scheduleSystemCommand
	shellCommand  = func(script string) error { return exec.Command("sh", "-c", script).Run() }
)

// =============================================================================
// Health
// =============================================================================

func (a *TouchApp) pageHealth(f *touchFrame) {
	c, th := a.canvas, f.th
	c.DrawTTF(pageX, 23, FontTitle, "Health", th.Text)
	if len(f.alerts) == 0 {
		a.iconDisc(pageX+pageW/2, 190, 48, "check", th.Ok)
		c.DrawTTFCentered(Rect{pageX, 256, pageW, 30}, FontTitle, "Everything is fine", th.Text)
		return
	}
	for i, al := range f.alerts[:minInt(len(f.alerts), 4)] {
		y := 64 + i*102
		a.card(Rect{pageX, y, pageW, 94}, "")
		col := map[string]Color{"critical": th.Danger, "warning": th.Amber}[al.Severity]
		if al.Severity == "info" {
			col = th.Bed
		}
		a.iconDisc(pageX+38, y+47, 22, "alert", col)
		w := pageW - 76 - 176
		c.DrawTTF(pageX+76, y+13, FontMDBold, c.Fit(FontMDBold, al.Title, w), th.Text)
		for k, l := range c.Wrap(FontSM, al.Description, w, 2) {
			c.DrawTTF(pageX+76, y+37+k*19, FontSM, l, th.Muted)
		}
		if act := a.fixAction(al); act != nil {
			a.btn(Rect{pageR - 160, y + 24, 146, 46}, fmt.Sprintf("hf_%d", i), "", al.FixLabel, btnPlain, act)
		}
	}
}

// fixAction returns what the button of a health message does, or nil when it needs the web page.
func (a *TouchApp) fixAction(al HMSAlert) func() {
	switch act := al.FixAction; {
	case act == "dismiss_print_error":
		return a.srv.prep.clearError
	case act == "pause_print":
		return func() { a.gcode("PAUSE", "Pausing") }
	case act == "firmware_restart":
		return func() { a.open("settings", "device") }
	case act == "accept_bed":
		return a.srv.hms.AcceptBed
	case act == "level_7x7":
		return func() { a.open("settings", "level") }
	case act == "input_shaper":
		return func() { a.open("settings", "calibration") }
	case strings.HasPrefix(act, "service:"):
		return func() { a.srv.hms.MarkServiced(strings.TrimPrefix(act, "service:")) }
	}
	return nil
}
