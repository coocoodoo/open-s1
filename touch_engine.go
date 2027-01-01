package main

import (
	"errors"
	"fmt"
	"net/http"
)

// Settings, Print options: the last page chooses the engine that drives the motors and heaters.

// optionPager turns the pages of the print options.
var optionPages = [3]string{"print", "camera", "engine"}

func (a *TouchApp) optionPager(page int) {
	a.stepper(pageR-170, 14, 170, "po_pg", fmt.Sprintf("%d / 3", page),
		func() { a.open("settings", optionPages[max(page-2, 0)]) }, func() { a.open("settings", optionPages[min(page, 2)]) })
}

// engineChoices holds the text in lines that fit: breaking it anew for every picture takes the
// printer too long.
var engineChoices = []struct {
	want, name string
	about      []string
	ask, note  string
}{
	{"stock", "Anycubic",
		[]string{"The engine the printer came with.", "It does everything: leveling, flow", "and vibration tests, and it goes on", "after a power cut."},
		"Use Anycubic's engine?", "The printer homes again before the next move."},
	{"open", "Open S1",
		[]string{"The open source engine, still a test.", "It prints, levels the bed, works with", "the ACE Pro, pauses when a spool runs", "out and goes on after a power cut.",
			"", "After an emergency stop, switch the", "printer off and on."},
		"Use the Open S1 engine?", "The printer homes again before the next move. If this engine does not start, Anycubic's comes back by itself."},
}

func (a *TouchApp) pageEngine(f *touchFrame) {
	a.header("Motion engine", a.toSettings)
	a.optionPager(3)
	c, th, v := a.canvas, f.th, a.srv.engineNow()

	const cardY, cardH = 72, 306
	half := pageW/2 - 6
	for i, e := range engineChoices {
		r := Rect{pageX + i*(half+12), cardY, half, cardH}
		running := v.Running == e.want && !v.Switching
		a.card(r, "")
		if running {
			c.StrokeRoundRect(r.X, r.Y, r.W, r.H, 10, th.Accent)
		}
		c.DrawTTF(r.X+20, r.Y+18, FontTitle, e.name, th.Text)
		for n, l := range e.about {
			c.DrawTTF(r.X+20, r.Y+56+n*23, FontMD, l, th.Muted)
		}
		b := Rect{r.X + 16, r.Y + r.H - 72, r.W - 32, 56}
		switch {
		case v.Switching:
			c.DrawTTFCentered(b, FontMD, "Switching...", th.Muted)
		case running:
			a.btn(b, "en_"+e.want, "check", "Running now", btnOn, func() {})
		case e.want == "open" && !v.Installed:
			c.DrawTTFCentered(b, FontSM, "Its files are not on the printer yet", th.Muted)
		default:
			a.btn(b, "en_"+e.want, "", "Use this engine", btnPlain, func() {
				if why := a.srv.printAtRisk(); why != "" {
					a.toast("Not now: " + why)
					return
				}
				a.ask(e.ask, "This takes about a minute.", e.note, "Switch", false, func() {
					a.run("Switching the engine", func() error {
						if code, text := a.srv.beginEngineSwitch(e.want); code != http.StatusAccepted {
							return errors.New(text)
						}
						return nil
					})
				})
			})
		}
	}
	title, detail := "After switching the printer off and on", "Anycubic's engine starts, whatever is chosen here"
	if v.Switching {
		title, detail = "Switching the engine", "This takes about a minute. A message tells when it is done"
	} else if !v.Installed {
		title, detail = "To use the Open S1 engine", "Put its files on the printer first: web page, System, Motion engine"
	}
	a.row(390, 66, title, detail)
}
