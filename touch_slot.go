package main

import (
	"fmt"
	"math"
)

// "What is in this slot": the material and colour of a spool that the ACE cannot read by itself.

// slotEdit is what is chosen on that page and not saved yet.
type slotEdit struct {
	slot  int // AceSlot.Index
	kind  string
	was   string // the material before anything was tapped
	group int
	color [3]int
}

func (a *TouchApp) editSlot(sl AceSlot) {
	if sl.Status == "" || sl.Status == "empty" {
		a.toast(fmt.Sprintf("Slot %d is empty. Put a spool in first", sl.Index+1))
		return
	}
	_, g := kindOf(sl.Type)
	a.edit = &slotEdit{slot: sl.Index, kind: sl.Type, was: sl.Type, group: max(g, 0), color: sl.Color}
	a.open("filament", "slot")
}

// pickGroup shows the materials of a group and chooses its plain one. Only showing them was a trap:
// with "PETG" lit at the top, Save kept the PLA from before. "Other" has no plain one.
func (e *slotEdit) pickGroup(i int) {
	if e.group == i {
		return
	}
	e.group = i
	if _, g := kindOf(e.was); g == i {
		e.kind = e.was
	} else if e.kind = ""; filamentGroups[i].Name != "Other" {
		e.kind = filamentGroups[i].Kinds[0].Name
	}
}

func (a *TouchApp) pageSlot(f *touchFrame) {
	e := a.edit
	if e == nil {
		at := a.box*4 + a.slot
		a.edit = &slotEdit{slot: at}
		e = a.edit
		if sl, ok := findSlot(f.st, at); ok {
			_, g := kindOf(sl.Type)
			e.slot, e.kind, e.was, e.group, e.color = sl.Index, sl.Type, sl.Type, max(g, 0), sl.Color
		}
	}
	a.header(fmt.Sprintf("What is in slot %d", e.slot+1), a.toFilament)
	c, th := a.canvas, f.th
	slot, kind, color := e.slot, e.kind, e.color
	a.btn(Rect{pageR - 140, 8, 140, 50}, "s_save", "check", "Save", btnPrimary, func() {
		a.toFilament()
		a.run(fmt.Sprintf("Slot %d is now %s, %s", slot+1, nonEmpty(kind, "?"), colorName(color)), func() error {
			return a.srv.setSlotFilament(slot, kind, color)
		})
	})

	// The spool as it will look, and what OrcaSlicer will make of it.
	const left = 150
	fill := rgb(brighten(e.color))
	c.DrawSpool(float64(pageX+left/2), 150, 128, &fill, th, true)
	line := func(y int, style FontStyle, text string, col Color) {
		c.DrawTTFCentered(Rect{pageX, y, left, 22}, style, c.Fit(style, text, left), col)
	}
	line(232, FontMDBold, nonEmpty(e.kind, "Choose one"), th.Text)
	line(256, FontSM, colorName(e.color), th.Muted)
	if preset, _ := orcaPreset(e.kind, nozzleOf(f.st)); preset != "" {
		line(296, FontSM, "In OrcaSlicer:", th.Muted)
		for i, l := range c.Wrap(FontSM, preset, left, 2) {
			line(316+i*20, FontSM, l, th.Text)
		}
	}
	amount := "How much is left"
	if g, known := a.srv.spools.left(fmt.Sprint(slot)); known {
		amount = fmt.Sprintf("%.0f g left", g)
	}
	a.btn(Rect{pageX, 362, left, 44}, "s_left", "", amount, btnPlain, func() { a.extSpool = false; a.open("filament", "spool") })
	if sl, ok := findSlot(f.st, e.slot); ok && sl.Tagged {
		a.btn(Rect{pageX, 414, left, 44}, "s_tag", "", "Read the tag", btnPlain, func() {
			a.toFilament()
			a.run(fmt.Sprintf("Slot %d is what the tag of the spool says", slot+1), func() error { return a.srv.useSpoolTag(slot) })
		})
	}

	const x0, w, gap = pageX + left + 18, pageW - left - 18, 8
	names := make([]string, len(filamentGroups))
	for i, g := range filamentGroups {
		names[i] = g.Name
	}
	a.segments(Rect{x0, 70, w, 44}, "s_g", names, e.group, e.pickGroup)
	bw := (w - 3*gap) / 4
	for i, k := range filamentGroups[e.group].Kinds {
		look, k := btnPlain, k
		if k.Name == e.kind {
			look = btnOn
		}
		r := Rect{x0 + i%4*(bw+gap), 130 + i/4*52, bw, 44}
		bg, fg := look.colors(th)
		c.DrawBtnIcon(r, "", k.Name, bg, bg, fg, FontSMBold, a.pressedID == "s_k"+fmt.Sprint(i))
		a.hit(r, "s_k"+fmt.Sprint(i), func() { e.kind = k.Name })
	}

	const cols, ch = 8, 44
	cw := (w - (cols-1)*gap) / cols
	for i, p := range filamentColors {
		r := Rect{x0 + i%cols*(cw+gap), 246 + i/cols*(ch+gap), cw, ch}
		c.FillRoundRect(r.X, r.Y, r.W, r.H, 10, rgb(p.RGB))
		if p.RGB == e.color {
			c.StrokeRoundRect(r.X-3, r.Y-3, r.W+6, r.H+6, 13, th.Accent)
			c.StrokeRoundRect(r.X-2, r.Y-2, r.W+4, r.H+4, 12, th.Accent)
			mark := th.White
			if p.RGB[0]*3+p.RGB[1]*6+p.RGB[2] > 1500 {
				mark = Color{20, 20, 20}
			}
			c.DrawSVG(r.X+(r.W-22)/2, r.Y+(r.H-22)/2, 22, "check", mark)
		} else {
			c.StrokeRoundRect(r.X, r.Y, r.W, r.H, 10, th.SurfaceHover)
		}
		a.hit(r, fmt.Sprintf("s_c%d", i), func() { e.color = p.RGB })
	}
	half := (w - gap) / 2
	a.btn(Rect{x0, 408, half, 48}, "s_dark", "minus", "Darker", btnPlain, func() { e.color = tint(e.color, false) })
	a.btn(Rect{x0 + half + gap, 408, half, 48}, "s_light", "plus", "Lighter", btnPlain, func() { e.color = tint(e.color, true) })
}

// pageSpool is where the user says how much is on the spool. What is printed is taken off by itself.
func (a *TouchApp) pageSpool(f *touchFrame) {
	c, th := a.canvas, f.th
	slot := a.slot
	if a.edit != nil {
		slot = a.edit.slot
	}
	key, title, back := fmt.Sprint(slot), fmt.Sprintf("Left on the spool in slot %d", slot+1), func() { a.open("filament", "slot") }
	if a.extSpool {
		key, title, back = holderSpool, "Left on the spool on the holder", a.toFilament
	}
	left, known := a.srv.spools.left(key)
	a.header(title, back)
	big, note := "Not known", "Weigh the spool or guess once. Every print is taken off by itself."
	if known {
		big = fmt.Sprintf("%.0f g", left)
		if sl, ok := findSlot(f.st, slot); ok && sl.Type != "" && !a.extSpool {
			note = fmt.Sprintf("About %.0f m of %s. Every print is taken off by itself.", left/gramsOf(1000, sl.Type), sl.Type)
		}
	}
	c.DrawTTFCentered(Rect{pageX, 96, pageW, 60}, FontHuge, big, th.Text)
	c.DrawTTFCentered(Rect{pageX, 162, pageW, 24}, FontMD, note, th.Muted)
	set := func(g float64) func() {
		return func() {
			if g >= 0 {
				g = math.Min(g, mostOnSpool)
			}
			if err := a.srv.spools.set(key, g); err != nil {
				a.toast(sentence(err.Error()))
			}
		}
	}
	const gap = 12
	w := (pageW - 3*gap) / 4
	for i, d := range []float64{-100, -10, 10, 100} {
		a.btn(Rect{pageX + i*(w+gap), 216, w, 72}, fmt.Sprintf("l_%d", i), "", fmt.Sprintf("%+.0f g", d), btnPlain, set(math.Max(0, math.Round(left)+d)))
	}
	for i, o := range []struct {
		text string
		g    float64
	}{{"Full, 1 kg", fullSpool}, {"Half", fullSpool / 2}, {"A quarter", fullSpool / 4}, {"Not known", -1}} {
		a.btn(Rect{pageX + i*(w+gap), 304, w, 72}, fmt.Sprintf("l_s%d", i), "", o.text, btnPlain, set(o.g))
	}
	c.DrawTTFCentered(Rect{pageX, 404, pageW, 24}, FontMD, "Before a print that needs more than there is, the printer says so.", th.Muted)
}
