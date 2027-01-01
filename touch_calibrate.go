package main

import (
	"fmt"
	"strings"
)

// Touchscreen pages for calibration: what runs before a print, the flow test, and what the
// printer knows about each filament.

// calSwitches are the steps that can be chosen: those of the automatic mode, or the ones that
// run before every print when the automatic mode is off.
func calSwitches(st OpenS1Settings) []struct {
	title, detail string
	on            bool
	flip          func(*OpenS1Settings)
} {
	type sw = struct {
		title, detail string
		on            bool
		flip          func(*OpenS1Settings)
	}
	if st.AutoCalibrate {
		return []sw{
			{"Bed leveling", "Every time, with a clean nozzle", st.AutoLevel, func(s *OpenS1Settings) { s.AutoLevel = !s.AutoLevel }},
			{"Flow of a new filament", "Measured once, then remembered", st.AutoFlow, func(s *OpenS1Settings) { s.AutoFlow = !s.AutoFlow }},
			{"Vibration when due", "The first time, then every 100 print hours", st.AutoVibration, func(s *OpenS1Settings) { s.AutoVibration = !s.AutoVibration }},
		}
	}
	return []sw{
		{"Bed leveling", "Measure the whole bed before every print", st.PrintAutoLevel, func(s *OpenS1Settings) { s.PrintAutoLevel = !s.PrintAutoLevel }},
		{"Flow calibration", "By the printer itself, before every print", st.PrintFlowCal, func(s *OpenS1Settings) { s.PrintFlowCal = !s.PrintFlowCal }},
		{"Vibration calibration", "Measure ringing before every print", st.PrintVibrationCal, func(s *OpenS1Settings) { s.PrintVibrationCal = !s.PrintVibrationCal }},
	}
}

func (a *TouchApp) pageCalibration(f *touchFrame) {
	a.header("Calibration", a.toSettings)
	task := func(start func() error) func() { return func() { a.startTask(start) } }
	ghosting := "Print a tower and choose the section without waves"
	if v := a.srv.outerAccel(); v > 0 {
		ghosting = fmt.Sprintf("Your outer wall acceleration for OrcaSlicer: %d mm/s²", v)
	}
	for i, it := range []struct {
		title, detail, button string
		start                 func()
	}{
		{"Vibration", "Shakes the toolhead to measure and cancel ringing", "Start", task(func() error { return a.srv.runCalibration("vibration", nil, "", 0) })},
		{"Flow", "Choose a filament. The printer loads, heats and measures it", "Choose", nil},
		{"First layer test", "Print seven pads, choose the best, and the printer remembers it", "Open", nil},
		{"Flow test print", "Find the exact amount of plastic for a filament", "Open", nil},
		{"Saved filaments", fmt.Sprintf("%d with their own values", len(a.srv.cal.list())), "Open", nil},
		{"Nozzle heater", "PID tuning at 220°C", "Start", task(func() error { return a.srv.tuneHeater(false, 220) })},
		{"Bed heater", "PID tuning at 65°C", "Start", task(func() error { return a.srv.tuneHeater(true, 65) })},
		{"Ghosting test", ghosting, "Open", nil},
	} {
		y := 66 + i*51
		a.row(y, 47, it.title, it.detail)
		kind, act := btnPrimary, func() {
			a.ask(it.title+" calibration", "Start now?", "The plate must be empty. The printer moves or heats by itself.", "Start", false, it.start)
		}
		if it.start == nil {
			page := map[int]string{1: "flowcal", 2: "layertest", 3: "flowtest", 4: "filaments", 7: "ghosttest"}[i]
			act = func() { a.calPage, a.fineTest = 0, false; a.open("settings", page) }
			if page != "flowcal" {
				kind = btnPlain
			}
		}
		a.btn(Rect{pageR - 132, y + 3, 118, 41}, fmt.Sprintf("cal_%d", i), "", it.button, kind, act)
	}
}

func (a *TouchApp) toCalibration() { a.open("settings", "calibration") }

func percent(v float64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", v*100), ".0") + "%"
}

// padTest is a test print with seven pads, of which the user chooses the best one, or a tower with
// seven sections.
type padTest struct {
	title, about         string
	fineTitle, fineAbout string // empty: there is no fine test
	tower                bool
	start                func(slot int, kind string, fine bool) error

	// once it is printed
	values                   []string // nil: there is no test to judge
	file                     string   // the print of the test
	fine                     bool
	question, hint, saveText string
	choose                   func(pad int) (again bool, err error)
	drop                     func(d *calData)
}

func (a *TouchApp) pageFlowTest(f *touchFrame) {
	p := padTest{
		title:     "Flow test print",
		about:     "Prints seven small pads with slightly different amounts of plastic. You choose the smoothest one, and the printer uses its value for this filament from then on. It takes about 25 minutes and 12 g.",
		fineTitle: "Fine steps", fineAbout: "1% instead of 3%, around the saved value",
		start:    func(slot int, kind string, fine bool) error { return a.srv.StartFlowTest(slot, kind, 0, 0, fine) },
		question: "Which pad has the smoothest top? The marks in front of it are its number.",
		hint:     "Too little plastic leaves gaps between the lines, too much makes ridges.",
		choose:   func(pad int) (bool, error) { _, again, err := a.srv.ChooseFlowPad(pad); return again, err },
		drop:     func(d *calData) { d.Test = nil },
	}
	if t := a.srv.flowTest(); t != nil {
		p.file = t.File
		p.fine, p.saveText = t.Fine, "Every print with "+nonEmpty(t.Type, "this filament")+" will use it."
		for _, v := range t.Flows {
			p.values = append(p.values, percent(v))
		}
	}
	a.padPage(f, p)
}

func (a *TouchApp) pageLayerTest(f *touchFrame) {
	p := padTest{
		title:     "First layer test",
		about:     "Prints seven small pads, one layer each, from very close to the plate to farther away. You choose the best one, and every later print starts at that height. It takes about 5 minutes after leveling, and 2 g.",
		fineTitle: "Fine steps", fineAbout: "0.02 mm instead of 0.04 mm, around the saved height",
		start:    func(slot int, kind string, fine bool) error { return a.srv.StartLayerTest(slot, kind, 0, 0, fine) },
		question: "Which pad is closed and smooth? The marks in front of it are its number.",
		hint:     "Rough or see-through: too close to the plate. Gaps between the lines: too far away.",
		choose:   func(pad int) (bool, error) { _, again, err := a.srv.ChooseLayerPad(pad); return again, err },
		drop:     func(d *calData) { d.Layer = nil },
	}
	if t := a.srv.layerTest(); t != nil {
		p.file = t.File
		p.fine, p.saveText = t.Fine, "Every print will start at this height."
		for _, v := range t.Heights {
			p.values = append(p.values, fmt.Sprintf("%+.2f mm", v))
		}
	}
	a.padPage(f, p)
}

func (a *TouchApp) pageGhostTest(f *touchFrame) {
	p := padTest{
		title:    "Ghosting test",
		about:    "Prints a hollow tower. The printer accelerates harder in every section, from the bottom to the top. You choose the highest one without waves behind the corners. It takes about 15 minutes after leveling, and 11 g.",
		tower:    true,
		start:    func(slot int, kind string, _ bool) error { return a.srv.StartGhostTest(slot, kind, 0, 0) },
		question: "Which is the highest section without waves behind the corners?",
		hint:     "The front wall is printed from left to right, so look right of its left corner.",
		saveText: "The printer then tells you where to enter it in OrcaSlicer.",
		choose:   func(section int) (bool, error) { _, err := a.srv.ChooseGhostSection(section); return false, err },
		drop:     func(d *calData) { d.Ghost = nil },
	}
	if t := a.srv.ghostTest(); t != nil {
		p.file = t.File
		for _, v := range t.Accels {
			p.values = append(p.values, fmt.Sprintf("%d mm/s²", v))
		}
	}
	a.padPage(f, p)
}

func (a *TouchApp) padPage(f *touchFrame, p padTest) {
	a.header(p.title, a.toCalibration)
	c, th := a.canvas, f.th
	if p.values != nil {
		// Only while the test itself prints. Any other job, or the spool being rolled up after
		// it, used to count as the test, and the pads could not be chosen.
		if f.job.Active && f.job.File == p.file {
			c.DrawTTF(pageX, 84, FontMD, "The test is being printed. Choose here when it is done.", th.Text)
			return
		}
		c.DrawTTF(pageX, 74, FontMD, p.question, th.Text)
		// As they lie on the plate: 1 to 4 in front, 5 to 7 behind.
		const w, h, gap = 163, 142, 12
		what := "Pad "
		for i, value := range p.values {
			r := Rect{pageX + i%padsPerRow*(w+gap), 262 - i/padsPerRow*(h+gap), w, h}
			id := fmt.Sprintf("ft_%d", i+1)
			if p.tower { // as it stands there: 1 is at the bottom
				what, r = "Section ", Rect{pageX, 368 - i*44, 3*(w+gap) - gap, 41}
				a.card(r, id)
				c.DrawTTF(r.X+22, r.Y+10, FontMDBold, fmt.Sprint(i+1), th.Text)
				c.DrawTTF(r.X+72, r.Y+10, FontMD, value, th.Muted)
			} else {
				a.card(r, id)
				c.DrawTTFCentered(Rect{r.X, r.Y + 28, w, 50}, FontXL, fmt.Sprint(i+1), th.Text)
				c.DrawTTFCentered(Rect{r.X, r.Y + 88, w, 24}, FontMD, value, th.Muted)
			}
			a.hit(r, id, func() {
				a.ask(what+fmt.Sprint(i+1), "Save "+value+"?", p.saveText, "Save", false, func() {
					again, err := p.choose(i + 1)
					switch {
					case err != nil:
						a.toast(err.Error())
					case p.fineTitle == "": // a message says how it goes on
						a.toCalibration()
					case again:
						a.fineTest = false
						a.toast("Saved. It was the last pad, so please test once more")
					case p.fine:
						a.toast("Saved " + value)
						a.toCalibration()
					default:
						a.fineTest = true
						a.toast("Saved " + value + ". A fine test makes it exact")
					}
				})
			})
		}
		a.btn(Rect{pageX + 3*(w+gap), 108, w, h}, "ft_drop", "", "Forget test", btnPlain, func() { a.srv.cal.update(p.drop) })
		c.DrawTTF(pageX, 420, FontSM, p.hint, th.Muted)
		return
	}

	for i, l := range c.Wrap(FontMD, p.about, pageW, 3) {
		c.DrawTTF(pageX, 76+i*24, FontMD, l, th.Muted)
	}
	slots, ace := aceSlots(f.st)
	if ace {
		box, boxes := a.shownBox(f.st)
		slots = slotsOfBox(slots, box.ID)
		a.boxPicker(Rect{pageR - min(len(boxes)*110, 440), 12, min(len(boxes)*110, 440), 46}, "ft_b", f.st)
	}
	var labels []string
	var pick []int
	kinds := []string{"PLA", "PETG", "ABS", "ASA", "TPU"}
	if ace {
		for _, sl := range slots {
			if sl.Status != "empty" && len(labels) < 4 {
				labels, pick = append(labels, fmt.Sprintf("%d  %s", sl.Index+1, nonEmpty(sl.Type, "?"))), append(pick, sl.Index)
			}
		}
	} else {
		labels, pick = kinds, []int{0, 1, 2, 3, 4}
	}
	if len(labels) == 0 {
		c.DrawTTF(pageX, 190, FontMDBold, "Put a spool in the ACE Pro first.", th.Text)
		return
	}
	if a.testPick >= len(labels) {
		a.testPick = 0
	}
	c.DrawTTF(pageX, 172, FontSMBold, map[bool]string{true: "Slot", false: "Material on the spool holder"}[ace], th.Text)
	a.segments(Rect{pageX, 196, pageW, 56}, "ft_s", labels, a.testPick, func(i int) { a.testPick = i })
	if p.fineTitle != "" {
		a.row(268, 72, p.fineTitle, p.fineAbout)
		a.toggle(pageR-76, 288, "ft_fine", a.fineTest, func() { a.fineTest = !a.fineTest })
	}
	a.btn(Rect{pageX, 360, pageW, 64}, "ft_go", "play", "Print the test", btnPrimary, func() {
		a.ask(p.title, "Start the test print?", "Check that the build plate is empty and seated.", "Start", false, func() {
			slot, kind := -1, ""
			if ace {
				slot = pick[a.testPick]
			} else {
				kind = kinds[a.testPick]
			}
			fine := a.fineTest
			a.open("home", "")
			a.run("Preparing the test", func() error { return p.start(slot, kind, fine) })
		})
	})
}

func (a *TouchApp) pageFilaments(f *touchFrame) {
	a.header("Saved filaments", a.toCalibration)
	c, th := a.canvas, f.th
	all := a.srv.cal.list()
	if len(all) == 0 {
		c.DrawTTF(pageX, 84, FontMD, "Nothing yet. A new filament is measured before its first print.", th.Muted)
		return
	}
	const per = 5
	if a.calPage*per >= len(all) {
		a.calPage = 0
	}
	for i, fl := range all[a.calPage*per : min(len(all), (a.calPage+1)*per)] {
		y := 72 + i*68
		c.FillRoundRect(pageX, y, pageW, 62, 10, th.Surface)
		if fl.External {
			c.DrawSVG(pageX+20, y+17, 28, "nav_filament", th.Muted)
		} else {
			c.FillCircle(pageX+34, y+31, 15, mix(rgb(fl.Color), th.Text, 0.25))
			c.FillCircle(pageX+34, y+31, 14, rgb(fl.Color))
		}
		c.DrawTTF(pageX+64, y+11, FontMDBold, c.Fit(FontMDBold, fmt.Sprintf("%s%s  ·  %g mm  ·  %d°C", fl.Type, map[bool]string{true: ", external"}[fl.External], fl.Nozzle, fl.Temp), 380), th.Text)
		c.DrawTTF(pageX+64, y+34, FontSM, filamentText(fl), th.Muted)
		if fl.K > 0 {
			a.btn(Rect{pageR - 218, y + 8, 142, 46}, fmt.Sprintf("fl_a%d", i), "", "Measure again", btnPlain, func() {
				a.srv.cal.measureAgain(fl.Key)
				a.toast("Will be measured before the next print")
			})
		}
		a.btn(Rect{pageR - 66, y + 8, 52, 46}, fmt.Sprintf("fl_d%d", i), "trash", "", btnDanger, func() {
			a.ask("Forget filament", fl.Type, "Its saved values are removed. It is measured again when you use it.", "Forget", true, func() { a.srv.cal.forget(fl.Key) })
		})
	}
	if pages := (len(all) + per - 1) / per; pages > 1 {
		a.btn(Rect{pageR - 118, 416, 118, 48}, "fl_n", "", fmt.Sprintf("%d / %d", a.calPage+1, pages), btnPlain, func() { a.calPage = (a.calPage + 1) % pages })
	}
}

func filamentText(f FilamentCal) string {
	k, flow := "pressure not measured", "amount not tested"
	if f.K > 0 {
		k = fmt.Sprintf("pressure %.3f", f.K)
	}
	if f.Flow > 0 {
		flow = "amount " + percent(f.Flow)
	}
	return k + ", " + flow
}

func (a *TouchApp) pageFlowCal(f *touchFrame) {
	a.header("Flow calibration", a.toCalibration)
	c, th := a.canvas, f.th
	every, external := a.srv.flowChoices(f.st)
	box, boxes := a.shownBox(f.st)
	var all []flowChoice
	for _, ch := range every {
		if ch.Slot/4 == box.ID {
			all = append(all, ch)
		}
	}
	all = append(all, external[a.flowKind])
	a.boxPicker(Rect{pageR - min(len(boxes)*110, 440), 12, min(len(boxes)*110, 440), 46}, "fc_b", f.st)
	if a.flowPick < 0 || a.flowPick >= len(all) || all[a.flowPick].Why != "" {
		a.flowPick, a.flowTemp = firstFlowChoice(all), 0
	}
	c.DrawTTF(pageX, 70, FontMD, "Which filament? The printer loads it, heats up and measures by itself.", th.Muted)

	gap := 10
	w := (pageW - gap*(len(all)-1)) / len(all)
	for i, ch := range all {
		r := Rect{pageX + i*(w+gap), 100, w, 172}
		id := fmt.Sprintf("fc_%d", i)
		if i == a.flowPick {
			c.FillRoundRect(r.X-3, r.Y-3, r.W+6, r.H+6, 13, th.Accent)
		}
		a.card(r, id)
		name, note, text := fmt.Sprintf("Slot %d", ch.Slot+1), "New", th.Text
		if ch.Slot < 0 {
			name = "External"
		}
		if ch.K > 0 {
			note = fmt.Sprintf("Saved %.3f", ch.K)
		}
		if ch.Why != "" {
			note, text = ch.Why, th.Muted
		}
		cx := r.X + r.W/2
		c.DrawTTFCentered(Rect{r.X, r.Y + 12, r.W, 22}, FontSMBold, name, th.Muted)
		switch {
		case ch.Slot < 0:
			c.DrawSVG(cx-22, r.Y+44, 44, "nav_filament", text)
		case ch.Empty:
			c.FillCircle(cx, r.Y+66, 22, th.SurfaceHover)
			c.FillCircle(cx, r.Y+66, 20, th.Surface)
		default:
			c.FillCircle(cx, r.Y+66, 23, mix(rgb(ch.Color), th.Text, 0.3))
			c.FillCircle(cx, r.Y+66, 21, rgb(brighten(ch.Color)))
		}
		c.DrawTTFCentered(Rect{r.X, r.Y + 102, r.W, 26}, FontTitle, c.Fit(FontTitle, map[bool]string{true: "Empty", false: nonEmpty(ch.Type, "Unknown")}[ch.Empty], r.W-8), text)
		c.DrawTTFCentered(Rect{r.X, r.Y + 134, r.W, 20}, FontSM, c.Fit(FontSM, note, r.W-8), th.Muted)
		a.hit(r, id, func() {
			if ch.Why != "" {
				a.toast(name + ": " + strings.ToLower(ch.Why[:1]) + ch.Why[1:])
				return
			}
			a.flowPick, a.flowTemp = i, 0
		})
	}

	ch := all[a.flowPick]
	if ch.Slot < 0 {
		a.segments(Rect{pageX, 286, 330, 52}, "fc_m", flowMaterials, a.flowKind, func(i int) { a.flowKind, a.flowTemp = i, 0 })
	} else {
		c.DrawTTF(pageX, 292, FontMDBold, fmt.Sprintf("%s from slot %d", ch.Type, ch.Slot+1), th.Text)
		c.DrawTTF(pageX, 316, FontSM, "The temperature follows the material", th.Muted)
	}
	sp, err := a.srv.flowSpool(ch.Slot, ch.Type, a.flowTemp)
	step := func(d float64) func() {
		return func() { a.flowTemp = clampF(sp.Temp+d, 180, 300) }
	}
	c.DrawTTF(pageR-318, 303, FontMD, "Nozzle", th.Muted)
	a.stepper(pageR-240, 290, 240, "fc_t", fmt.Sprintf("%.0f°C", sp.Temp), step(-5), step(5))

	hint := "Use the temperature you print with. It takes about 8 minutes."
	if ch.Slot < 0 {
		hint = "It takes about 6 minutes. The printer tells you when to push the filament in."
	}
	if err != nil {
		hint = sentence(err.Error())
	}
	c.DrawTTF(pageX, 358, FontSM, hint, th.Muted)
	if err != nil {
		return
	}
	a.btn(Rect{pageX, 388, pageW, 68}, "fc_go", "play", fmt.Sprintf("Measure %s at %.0f°C", sp.Type, sp.Temp), btnPrimary, func() {
		a.ask("Flow calibration", fmt.Sprintf("Measure %s from %s now?", sp.Type, sourceName(ch.Slot)), "The plate must be empty. The printer moves and heats by itself.", "Start", false, func() {
			a.startTask(func() error { return a.srv.startFlowCalibration(ch.Slot, ch.Type, sp.Temp) })
		})
	})
}
