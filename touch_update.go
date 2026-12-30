package main

import (
	"context"
	"fmt"
	"strings"
)

// Settings, Firmware, Updates: new versions from GitHub, what they bring, and the way back.

var updateModes = []string{updatesOff, updatesTell, updatesAuto}

const newsPer = 10 // lines that fit on the card

// newsText is the list of changes, wrapped to the width of the card. A heading begins with "#". The
// lines are kept: measuring every word again for every picture takes the printer too long.
func (a *TouchApp) newsText(v updateView, width int) []string {
	key := v.New + "|" + v.Version
	if a.newsKey == key {
		return a.newsLines
	}
	var out []string
	for _, c := range v.Changes {
		if len(v.Changes) > 1 {
			out = append(out, "#"+c.Version+", "+c.Date)
		}
		for _, point := range strings.Split(c.Text, "\n") {
			line := ""
			for _, word := range strings.Fields(point) {
				longer := strings.TrimSpace(line + " " + word)
				if w, _ := a.canvas.MeasureTTF(FontSM, longer); w > width && line != "" {
					out, longer = append(out, line), word
				}
				line = longer
			}
			out = append(out, line)
		}
	}
	a.newsKey, a.newsLines, a.newsPage = key, out, 0
	return out
}

func (a *TouchApp) pageUpdate(f *touchFrame) {
	a.header("Updates", func() { a.open("settings", "device") })
	if a.srv.updates == nil {
		return
	}
	c, th, u := a.canvas, f.th, a.srv.updates
	v := u.view()

	a.row(72, 60, "Check every day", "On GitHub, the only outside connection")
	pick := 0
	for i, m := range updateModes {
		if m == v.Mode {
			pick = i
		}
	}
	a.segments(Rect{pageR - 362, 80, 350, 44}, "up_m", []string{"Off", "Tell me", "Install"}, pick, func(i int) {
		a.srv.settings.Update(func(s *OpenS1Settings) { s.UpdateMode = updateModes[i] })
		if updateModes[i] == updatesAuto {
			a.toast("Installs when the printer is unused for 30 minutes")
		}
	})

	card := Rect{pageX, 142, pageW, 256}
	a.card(card, "")
	title, detail, col := "Open S1 "+OpenS1Version+" is running", "What this version brought:", th.Text
	if v.New != "" {
		title, detail, col = "Version "+v.New+" is available", "Of "+v.NewDate+". What it brings:", th.Accent
		if v.Skipped != "" {
			detail = "Not installed by itself: " + v.Skipped + ". What it brings:"
		}
	} else if v.Checked > 0 && v.Failed == "" {
		detail = "This is the newest version. What it brought:"
	}
	dcol := th.Muted
	if v.Doing != "" {
		detail = v.Doing + "..."
		if v.Percent > 0 {
			detail = fmt.Sprintf("%s, %d %%", v.Doing, v.Percent)
			c.DrawProgressBar(card.X+18, card.Y+60, card.W-36, 4, float64(v.Percent)/100, th.SurfaceHover, th.Accent)
		}
	} else if v.Failed != "" {
		detail, dcol = v.Failed, th.Danger
	}
	c.DrawTTF(card.X+18, card.Y+12, FontMDBold, title, col)
	lines := a.newsText(v, card.W-40)
	pages := max(1, (len(lines)+newsPer-1)/newsPer)
	a.newsPage = min(max(a.newsPage, 0), pages-1)
	c.DrawTTF(card.X+18, card.Y+35, FontSM, c.Fit(FontSM, detail, card.W-220), dcol)
	for i := a.newsPage * newsPer; i < min((a.newsPage+1)*newsPer, len(lines)); i++ {
		y, style, tcol, l := card.Y+68+(i%newsPer)*18, FontSM, th.Text, lines[i]
		if l != "" && l[0] == '#' {
			style, tcol, l = FontSMBold, th.Accent, l[1:]
		}
		c.DrawTTF(card.X+18, y, style, l, tcol)
	}
	if pages > 1 {
		a.stepper(card.X+card.W-180, card.Y+8, 170, "up_pg", fmt.Sprintf("%d / %d", a.newsPage+1, pages), func() { a.newsPage-- }, func() { a.newsPage++ })
	}

	half := pageW/2 - 6
	left, right := Rect{pageX, 408, half, 58}, Rect{pageX + half + 12, 408, half, 58}
	if v.New != "" && v.Doing == "" {
		a.btn(left, "up_go", "", "Install "+v.New, btnPrimary, func() {
			a.ask("Install version "+v.New, "Open S1 restarts, which takes a few seconds.", "The version that runs now is kept. If the new one does not run well, it comes back by itself.", "Install", false, func() {
				a.run("", func() error { return u.install(context.Background()) })
			})
		})
	} else {
		a.btn(left, "up_ck", "refresh", "Check now", btnPlain, func() {
			a.run("", func() error { _ = u.check(context.Background()); return nil }) // the page shows what went wrong
		})
	}
	if !v.CanBack {
		c.DrawTTFCentered(right, FontSM, "No earlier version is kept to go back to", th.Muted)
		return
	}
	back := nonEmpty(v.Previous, "the version before")
	a.btn(right, "up_bk", "", "Go back to "+back, btnPlain, func() {
		if why := a.srv.printAtRisk(); why != "" {
			a.toast("Not now: " + why)
			return
		}
		a.ask("Go back to "+back, "Open S1 restarts, which takes a few seconds.", "Your settings stay. Version "+OpenS1Version+" will not be installed by itself again.", "Go back", false, func() {
			a.run("Going back", a.srv.goBack)
		})
	})
}
