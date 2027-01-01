package main

import (
	"fmt"
	"strings"
	"time"
)

// Pages of the touchscreen that came with 1.5: the waiting list, a print for later, light and air,
// the screen itself, the helper for a clogged nozzle, and the phone.

// laterPick is what is chosen on the page for a later print.
type laterPick struct {
	file    string
	minutes int // after midnight, by the user's clock
	in      int // half hours from now, when the printer does not know the time
	dry     int // hours
}

// leftText is how long it is until the planned print, as the screens say it.
func (s *OpenS1Server) laterText(p *laterPrint) string {
	left, ok := s.queue.left(p, time.Now())
	if !ok {
		return "Waits for the printer's clock"
	}
	if left <= 0 {
		return "Starts as soon as the printer is free"
	}
	text := "Starts in " + durText(int(left.Seconds()))
	if now, known := s.localNow(); known {
		text = "Starts at " + clockText(now, now.Add(left))
	}
	return text
}

func clockText(now, at time.Time) string {
	at = at.Round(time.Minute)
	if at.YearDay() == now.YearDay() && at.Year() == now.Year() || at.Sub(now) < 20*time.Hour {
		return at.Format("15:04")
	}
	return at.Format("Mon 15:04")
}

// askNext starts the next print of the list, after a question about the plate.
func (a *TouchApp) askNext(q queuedPrint) {
	text := "The plate must be empty and seated. The printer heats up and moves right away."
	if short := a.srv.spoolWarning(q.File); short != "" {
		text = short + " " + text
	}
	if p := a.srv.queue.later(); p != nil {
		text = "The planned print will not start then. " + text
	}
	a.ask("Next print", plainName(q.File), text, "Plate is empty", false, func() {
		a.dismissed = ""
		a.srv.notices.remove(func(n Notice) bool { return n.Print })
		a.open("home", "")
		a.run("Preparing the print", func() error { return a.srv.startQueued(q.ID) })
	})
}

func (a *TouchApp) pageQueue(f *touchFrame) {
	a.header("Waiting list", func() { a.open("home", "") })
	c, th := a.canvas, f.th
	y := 72
	if p := a.srv.queue.later(); p != nil {
		a.card(Rect{pageX, y, pageW, 66}, "")
		c.DrawSVG(pageX+18, y+19, 28, "clock", th.Accent)
		text := a.srv.laterText(p)
		if p.DryHours > 0 {
			text += map[bool]string{true: ", drying now", false: fmt.Sprintf(", dries %d h before", p.DryHours)}[p.Drying]
		}
		c.DrawTTF(pageX+62, y+12, FontMDBold, c.Fit(FontMDBold, plainName(p.File), pageW-240), th.Text)
		c.DrawTTF(pageX+62, y+36, FontSM, text, th.Muted)
		a.btn(Rect{pageR - 144, y + 10, 132, 46}, "q_drop", "", "Do not start", btnPlain, func() {
			a.srv.dropLater(p.ID, "")
			a.toast("It will not start by itself")
		})
		y += 76
	}
	items := a.srv.queue.items()
	if len(items) == 0 {
		c.DrawTTFCentered(Rect{pageX, 210, pageW, 30}, FontTitle, "Nothing is waiting", th.Text)
		c.DrawTTFCentered(Rect{pageX, 244, pageW, 24}, FontMD, "Open a print file and choose Later to put it here.", th.Muted)
		return
	}
	const rowH, pitch = 56, 64
	per := (396 - y + pitch - rowH) / pitch
	pages := (len(items) + per - 1) / per
	a.queuePage = min(max(a.queuePage, 0), pages-1)
	if pages > 1 {
		a.btn(Rect{pageR - 172, 14, 48, 42}, "q_prev", "left", "", btnPlain, func() { a.queuePage-- })
		c.DrawTTFCentered(Rect{pageR - 124, 14, 76, 42}, FontMD, fmt.Sprintf("%d / %d", a.queuePage+1, pages), th.Muted)
		a.btn(Rect{pageR - 48, 14, 48, 42}, "q_next", "right", "", btnPlain, func() { a.queuePage++ })
	}
	for i := a.queuePage * per; i < min(len(items), (a.queuePage+1)*per); i++ {
		q, n := items[i], i%per
		r := Rect{pageX, y + n*pitch, pageW, rowH}
		a.card(r, "")
		c.DrawTTF(r.X+18, r.Y+18, FontMDBold, fmt.Sprint(i+1), th.Accent)
		detail, col := "", th.Muted
		if full, _, err := a.srv.safeGcodePath(q.File); err != nil || !fileExists(full) {
			detail, col = "The file is gone", th.Danger
		} else if t := a.srv.printSeconds(full); t > 0 {
			detail = durText(int(t))
		}
		nameY := r.Y + 18
		if detail != "" {
			nameY = r.Y + 8
			c.DrawTTF(r.X+50, r.Y+31, FontSM, detail, col)
		}
		c.DrawTTF(r.X+50, nameY, FontMDBold, c.Fit(FontMDBold, plainName(q.File), pageW-240), th.Text)
		if i > 0 {
			a.btn(Rect{r.X + r.W - 118, r.Y + 6, 50, 44}, fmt.Sprintf("q_u%d", n), "up", "", btnPlain, func() { a.srv.queue.move(q.ID, i-1) })
		}
		a.btn(Rect{r.X + r.W - 60, r.Y + 6, 50, 44}, fmt.Sprintf("q_x%d", n), "trash", "", btnPlain, func() { a.srv.queue.remove(q.ID) })
	}
	next := a.srv.nextInList()
	if why := a.srv.busyReason(); f.job.Active || why != "" || next == nil {
		c.DrawTTFCentered(Rect{pageX, 412, pageW, 44}, FontMD, "The next one can start when the printer is free and the plate is empty.", th.Muted)
		return
	}
	a.btn(Rect{pageX, 408, pageW, 56}, "q_go", "play", c.Fit(FontMDBold, "Print the next one: "+plainName(next.File), pageW-90), btnPrimary, func() { a.askNext(*next) })
}

func (a *TouchApp) pageLater(f *touchFrame) {
	if a.selected == nil {
		a.open("home", "files")
		return
	}
	file, c, th := *a.selected, a.canvas, f.th
	a.header(c.Fit(FontTitle, "Later: "+plainName(file.Path), pageW-60), func() { a.open("home", "file") })
	now, known := a.srv.localNow()
	k := &a.later
	if k.file != file.Path {
		*k = laterPick{file: file.Path, minutes: 6 * 60, in: 4}
	}
	opt := queuedPrint{File: file.Path}
	if a.skipCal && a.calFile == file.Path {
		opt.Calibration = calSkip
	}
	a.row(72, 78, "On the waiting list", "You start it yourself when the plate is empty")
	a.btn(Rect{pageR - 152, 85, 138, 52}, "l_add", "plus", "Add", btnPlain, func() {
		if err := a.srv.queueAdd(opt); err != nil {
			a.toast(sentence(err.Error()))
			return
		}
		a.open("home", "queue")
	})

	var in time.Duration
	label := ""
	if known {
		in, _ = a.srv.untilClock(k.minutes)
		a.row(160, 78, "Start by itself at", "In "+durText(int(in.Seconds())))
		step := func(d int) func() { return func() { k.minutes = (k.minutes + d + 24*60) % (24 * 60) } }
		a.stepper(pageR-394, 177, 186, "l_h", fmt.Sprintf("%02d h", k.minutes/60), step(-60), step(60))
		a.stepper(pageR-200, 177, 186, "l_m", fmt.Sprintf("%02d m", k.minutes%60), step(-15), step(15))
	} else {
		in = time.Duration(k.in) * 30 * time.Minute
		a.row(160, 78, "Start by itself in", "The printer does not know the time yet")
		a.stepper(pageR-218, 177, 204, "l_i", strings.TrimSuffix(durText(k.in*1800), " 00m"), func() { k.in = max(k.in-1, 1) }, func() { k.in = min(k.in+1, 48) })
	}
	_, ace := aceSlots(f.st)
	if ace {
		a.row(248, 78, "Dry the filament before", "All spools in that ACE Pro")
		hours := []int{0, 4, 6, 8}
		sel := 0
		for i, h := range hours {
			if h == k.dry {
				sel = i
			}
		}
		a.segments(Rect{pageR - 332, 262, 318, 50}, "l_d", []string{"No", "4 h", "6 h", "8 h"}, sel, func(i int) { k.dry = hours[i] })
	} else {
		k.dry = 0
	}
	if dry := time.Duration(k.dry) * time.Hour; dry > in {
		in = dry
		c.DrawTTF(pageX+4, 342, FontMD, "Drying takes longer than that, so the print starts right after it.", th.Amber)
	} else {
		c.DrawTTF(pageX+4, 342, FontMD, "The plate has to be empty now and stay empty until then.", th.Muted)
	}
	label = "Start in " + durText(int(in.Seconds()))
	if known {
		label = "Start at " + clockText(now, now.Add(in))
	}
	a.btn(Rect{pageX, 400, pageW, 64}, "l_go", "clock", label, btnPrimary, func() {
		a.ask(label, plainName(file.Path), "Is the plate empty and seated? The printer starts by itself then, also when nobody is there.", "Plate is empty", false, func() {
			dry := k.dry
			a.run("", func() error {
				if err := a.srv.planLater(opt, in, dry); err != nil {
					return err
				}
				a.toast(label)
				return nil
			})
			a.open("home", "")
		})
	})
}

// =============================================================================
// Light, air, and the screen itself
// =============================================================================

func stepText(minutes int) string {
	if minutes <= 0 {
		return "Never"
	}
	return fmt.Sprintf("%d min", minutes)
}

// stepIn is the next or the one before in a list of steps; a value between them goes to the nearest.
func stepIn(steps []int, now, dir int) int {
	at := 0
	for i, s := range steps {
		if s <= now {
			at = i
		}
	}
	return steps[min(max(at+dir, 0), len(steps)-1)]
}

func (a *TouchApp) pageExtras(f *touchFrame) {
	a.header("Light and air", a.toSettings)
	c, th, st := a.canvas, f.th, a.srv.settings.Get()
	a.row(72, 78, "Light on for a print", "As soon as a print is prepared. The camera sees more, too")
	a.toggle(pageR-76, 95, "x_on", st.LightOnPrint, func() {
		a.srv.settings.Update(func(s *OpenS1Settings) { s.LightOnPrint = !s.LightOnPrint })
	})
	a.row(160, 78, "Light off after a print", "Later when somebody is using the printer")
	off := func(d int) func() {
		return func() {
			a.srv.settings.Update(func(s *OpenS1Settings) { s.LightOffMinutes = stepIn(lightOffSteps, s.LightOffMinutes, d) })
		}
	}
	a.stepper(pageR-232, 177, 218, "x_off", stepText(st.LightOffMinutes), off(-1), off(1))
	c.FillRoundRect(pageX, 248, pageW, 150, 10, th.Surface)
	c.DrawTTF(pageX+18, 262, FontMDBold, "Air filter for ABS, ASA and other filaments that smell", th.Text)
	c.DrawTTF(pageX+18, 287, FontSM, "After a print it runs for 10 minutes. During one it also takes warm air away,", th.Muted)
	c.DrawTTF(pageX+18, 305, FontSM, "which can make large ABS parts come loose.", th.Muted)
	modes := []string{filterOff, filterAfter, filterDuring}
	sel := 0
	for i, m := range modes {
		if m == st.AirFilter {
			sel = i
		}
	}
	a.segments(Rect{pageX + 14, 334, pageW - 28, 52}, "x_f", []string{"Off", "After the print", "During and after"}, sel, func(i int) {
		a.srv.settings.Update(func(s *OpenS1Settings) { s.AirFilter = modes[i] })
	})
	c.DrawTTF(pageX+4, 416, FontMD, "Drying before a print: open the file and choose Later.", th.Muted)
}

func (a *TouchApp) pageScreen(f *touchFrame) {
	a.header("Screen", a.toSettings)
	th, st := f.th, a.srv.settings.Get()
	const h, pitch = 72, 79
	y := 68
	row := func(title, detail string) int {
		a.row(y, h, title, detail)
		y += pitch
		return y - pitch
	}
	at := row("Look", "")
	sel := 0
	if th.Name == "light" {
		sel = 1
	}
	a.segments(Rect{pageR - 262, at + 11, 248, 50}, "sc_t", []string{"Dark", "Light"}, sel, func(i int) { SetThemeMode([]string{"dark", "light"}[i]) })
	at = row("Brightness", "")
	bright := func(d int) func() {
		return func() {
			ns := a.srv.settings.Update(func(s *OpenS1Settings) { s.ScreenBright += d })
			a.setLevel(ns.ScreenBright)
		}
	}
	a.stepper(pageR-262, at+14, 248, "sc_b", fmt.Sprintf("%d%%", st.ScreenBright), bright(-10), bright(10))
	at = row("Rests when nobody touches it for", "A touch or a message wakes it")
	rest := func(d int) func() {
		return func() {
			a.srv.settings.Update(func(s *OpenS1Settings) { s.ScreenMinutes = stepIn(screenRestSteps, s.ScreenMinutes, d) })
		}
	}
	a.stepper(pageR-262, at+14, 248, "sc_m", stepText(st.ScreenMinutes), rest(-1), rest(1))
	at = row("Then it", "")
	sel = 0
	if st.ScreenRest == screenOff {
		sel = 1
	}
	a.segments(Rect{pageR - 262, at + 11, 248, 50}, "sc_r", []string{"Gets dark", "Goes off"}, sel, func(i int) {
		a.srv.settings.Update(func(s *OpenS1Settings) { s.ScreenRest = []string{screenDim, screenOff}[i] })
	})
	if !a.srv.lock.on() {
		at = row("PIN: off", "With one, the screen locks when it rests")
		a.btn(Rect{pageR - 152, at + 12, 138, 48}, "sc_pin", "", "Set one", btnPlain, func() { a.newPIN = ""; a.open("settings", "pin") })
		return
	}
	at = row("PIN: on", "The emergency stop works without it")
	a.btn(Rect{pageR - 262, at + 12, 118, 48}, "sc_lock", "", "Lock now", btnPlain, a.srv.lock.lockNow)
	a.btn(Rect{pageR - 134, at + 12, 120, 48}, "sc_nopin", "", "No PIN", btnPlain, func() {
		a.ask("Take the PIN away", "Everybody who stands here can use the printer then.", "", "Take it away", true, func() {
			if err := a.srv.lock.set(""); err != nil {
				a.toast(sentence(err.Error()))
			}
		})
	})
}

func (a *TouchApp) pagePIN(f *touchFrame) {
	a.header("Choose a PIN", func() { a.open("settings", "screen") })
	c, th := a.canvas, f.th
	c.DrawTTFCentered(Rect{pageX, 74, 300, 60}, FontHuge, nonEmpty(a.newPIN, "----"), th.Text)
	for i, l := range c.Wrap(FontMD, "4 to 8 digits. The screen asks for them after it has rested. If you forget the PIN, take it away on the web page, or put a USB drive in with an empty file named "+unlockFile+" and press OK.", 300, 9) {
		c.DrawTTF(pageX, 156+i*23, FontMD, l, th.Muted)
	}
	x0, w := pageX+330, pageR-(pageX+330)
	const gap = 10
	bw, bh := (w-2*gap)/3, 88
	for i, k := range []string{"1", "2", "3", "4", "5", "6", "7", "8", "9", "Delete", "0", "Save"} {
		kind := btnPlain
		if k == "Save" && goodPIN(a.newPIN) {
			kind = btnPrimary
		}
		a.btn(Rect{x0 + i%3*(bw+gap), 72 + i/3*(bh+gap), bw, bh}, "kb_new"+k, "", k, kind, func() {
			switch {
			case k == "Delete":
				a.newPIN = a.newPIN[:max(len(a.newPIN)-1, 0)]
			case k == "Save":
				if err := a.srv.lock.set(a.newPIN); a.newPIN == "" || err != nil {
					a.toast("A PIN has 4 to 8 digits")
					return
				}
				a.newPIN = ""
				a.open("settings", "screen")
				a.toast("The screen locks from now on when it rests")
			case len(a.newPIN) < 8:
				a.newPIN += k
			}
		})
	}
}

// =============================================================================
// The helper for a clogged nozzle
// =============================================================================

var unclogKinds = []string{"PLA", "PETG", "ABS", "ASA", "TPU"}

func (a *TouchApp) pageUnclog(f *touchFrame) {
	c, th := a.canvas, f.th
	active, step := a.srv.guide.now()
	a.header("Unclog the nozzle", a.toSettings)
	if !active {
		for i, l := range c.Wrap(FontMD, "The printer leads you through it, from the easy to the hard: pushing hot, a needle from below, and a cold pull, which draws the dirt out with a piece of PLA. It takes 10 to 30 minutes, and you stay with the printer.", pageW, 4) {
			c.DrawTTF(pageX, 80+i*25, FontMD, l, th.Text)
		}
		c.DrawTTF(pageX, 198, FontMDBold, "What was printed last?", th.Text)
		a.unclogKind = min(a.unclogKind, len(unclogKinds)-1)
		a.segments(Rect{pageX, 228, pageW, 56}, "un_k", unclogKinds, a.unclogKind, func(i int) { a.unclogKind = i })
		c.DrawTTF(pageX, 306, FontMD, "Useful to have: the cleaning needle, 30 cm of PLA, pliers or a glove.", th.Muted)
		a.btn(Rect{pageX, 400, pageW, 64}, "un_go", "play", "Begin", btnPrimary, func() {
			kind := unclogKinds[a.unclogKind]
			a.run("", func() error { return a.srv.startUnclog(kind) })
		})
		return
	}
	stop := func() {
		a.ask("Stop", "Stop here?", "The heater goes off. The nozzle stays hot for some minutes.", "Stop", true, func() { a.run("Stopping", a.srv.cancelPrint) })
	}
	a.btn(Rect{pageR - 120, 12, 120, 46}, "un_stop", "stop", "Stop", btnDanger, stop)
	if step == nil {
		a.card(Rect{pageX, 84, pageW, 200}, "")
		c.DrawTTFCentered(Rect{pageX, 128, pageW, 36}, FontXL, "Hands off, the printer is working", th.Text)
		c.DrawTTFCentered(Rect{pageX, 182, pageW, 28}, FontMD, c.Fit(FontMD, toString(f.prep["stage"]), pageW-40), th.Accent)
		a.statusStrip(f, 384)
		return
	}
	a.card(Rect{pageX, 72, pageW, 300}, "")
	c.DrawTTF(pageX+24, 92, FontXL, step.Title, th.Text)
	if step.Hot {
		c.DrawSVG(pageR-52, 92, 28, "flame", th.Danger)
		c.DrawTTFRight(pageR-62, 98, FontMDBold, "Hot", th.Danger)
	}
	y := 140
	for _, p := range step.Text {
		for _, l := range c.Wrap(FontMD, p, pageW-48, 5) {
			c.DrawTTF(pageX+24, y, FontMD, l, th.Text)
			y += 25
		}
		y += 10
	}
	const gap = 12
	n := len(step.Buttons)
	w := (pageW - (n-1)*gap) / n
	for i, label := range step.Buttons {
		kind := btnPlain
		if i == 0 {
			kind = btnPrimary
		}
		id := step.ID
		a.btn(Rect{pageX + i*(w+gap), 392, w, 72}, fmt.Sprintf("un_%d", i), "", label, kind, func() {
			if err := a.srv.guide.answer(id, i); err != nil {
				a.toast(sentence(err.Error()))
			}
		})
	}
}

// =============================================================================
// The phone
// =============================================================================

// drawQR draws a code with its white edge into a square.
func (a *TouchApp) drawQR(x, y, size int, text string) {
	if a.qrText != text || a.qr == nil {
		a.qr, _ = makeQR(text)
		a.qrText = text
	}
	if a.qr == nil {
		return
	}
	c, n := a.canvas, a.qr.size+8
	dot := size / n
	edge := (size - dot*a.qr.size) / 2
	c.FillRoundRect(x, y, size, size, 8, Color{255, 255, 255})
	for r := 0; r < a.qr.size; r++ {
		for q := 0; q < a.qr.size; q++ {
			if a.qr.at(q, r) {
				c.FillRect(x+edge+q*dot, y+edge+r*dot, dot, dot, Color{0, 0, 0})
			}
		}
	}
}

func (a *TouchApp) pagePhone(f *touchFrame) {
	a.header("On your phone", a.toSettings)
	c, th := a.canvas, f.th
	out := a.srv.outside.config()
	address, problem := a.srv.outside.state()
	show, note := "http://"+nonEmpty(a.ip(), "opens1.local"), "Works in your own Wi-Fi."
	if a.phoneOut && address != "" {
		show, note = address, "Works from everywhere, as long as the way from outside is on."
	}
	a.drawQR(pageX, 72, 290, show)
	x, w := pageX+314, pageR-(pageX+314)
	a.segments(Rect{x, 72, w, 48}, "ph_w", []string{"At home", "From outside"}, map[bool]int{true: 1}[a.phoneOut], func(i int) { a.phoneOut = i == 1 })
	y := 136
	say := func(text string, col Color) {
		for _, l := range c.Wrap(FontMD, text, w, 5) {
			c.DrawTTF(x, y, FontMD, l, col)
			y += 24
		}
		y += 8
	}
	if a.phoneOut && address == "" {
		switch {
		case !a.srv.auth.on():
			say("Needs a password for the web page first.", th.Amber)
		case out.On && problem != "":
			say(problem, th.Amber)
		case out.On:
			say("Building the line. This takes some seconds.", th.Text)
		default:
			say("The way from outside is off. The code shows the address at home.", th.Muted)
		}
	} else {
		say("Point the phone's camera at the code and open the page.", th.Text)
		say("Then add it to the home screen: it looks and works like an app.", th.Text)
		say(note, th.Muted)
	}
	c.DrawTTF(pageX, 372, FontMDBold, c.Fit(FontMDBold, show, pageW), th.Text)
	a.row(398, 66, "The way from outside", "Through "+nonEmpty(out.Server, outsidePublic)+", without a VPN")
	a.toggle(pageR-76, 415, "ph_on", out.On, func() {
		if !a.srv.auth.on() {
			a.toast("Set a password first: Settings, Network")
			return
		}
		on := !out.On
		if !on {
			a.run("The way from outside is closed", func() error { return a.srv.outside.update(outsidePatch{On: &on}) })
			return
		}
		a.ask("Open the way from outside", "Whoever has the address and the password can use the printer.", "The server in the middle, "+nonEmpty(out.Server, outsidePublic)+", could read what passes, the camera too.", "Open it", false, func() {
			a.phoneOut = true
			a.run("", func() error { return a.srv.outside.update(outsidePatch{On: &on}) })
		})
	})
}
