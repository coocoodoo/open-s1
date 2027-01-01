package main

import (
	"fmt"
	"slices"
	"strings"
)

// "Pause before a layer", for the print that runs.
func (a *TouchApp) pagePauses(f *touchFrame) {
	back := func() { a.open("home", "") }
	a.header("Pause before a layer", back)
	c, th, j := a.canvas, f.th, f.job
	if !j.Active || j.Task {
		c.DrawTTFCentered(Rect{pageX, 200, pageW, 30}, FontTitle, "Nothing is printing", th.Muted)
		return
	}
	lowest, highest := max(j.Layer+1, 2), j.Layers
	if highest <= 0 {
		highest = 99999
	}
	if a.pauseLayer < lowest {
		a.pauseLayer = lowest
	}
	a.pauseLayer = min(a.pauseLayer, highest)
	n := a.pauseLayer
	c.DrawTTFCentered(Rect{pageX, 70, pageW, 24}, FontMD, fmt.Sprintf("Now printing layer %d of %d", j.Layer, j.Layers), th.Muted)
	c.DrawTTFCentered(Rect{pageX, 104, pageW, 60}, FontHuge, fmt.Sprint(n), th.Text)
	const gap = 12
	w := (pageW - 5*gap) / 6
	for i, d := range []int{-100, -10, -1, 1, 10, 100} {
		a.btn(Rect{pageX + i*(w+gap), 180, w, 64}, fmt.Sprintf("u_%d", i), "", fmt.Sprintf("%+d", d), btnPlain, func() {
			a.pauseLayer = min(max(a.pauseLayer+d, lowest), highest)
		})
	}
	a.btn(Rect{pageX, 258, pageW, 60}, "u_add", "plus", fmt.Sprintf("Pause before layer %d", n), btnPrimary, func() {
		if lowest > highest {
			a.toast("The last layer has begun already")
			return
		}
		if err := a.srv.setPauses(append(slices.Clone(j.PauseAt), n)); err != nil {
			a.toast(sentence(err.Error()))
			return
		}
		a.toast(fmt.Sprintf("The print pauses before layer %d", n))
	})
	if len(j.PauseAt) == 0 {
		text := "To change the colour, or to put in a magnet or a nut. Resume when you are done."
		if !engineLooksAfter(f.st, "pause_at") {
			text = "Anycubic's engine stops some seconds into the layer, the open engine right before it."
		}
		c.DrawTTFCentered(Rect{pageX, 350, pageW, 24}, FontMD, text, th.Muted)
		return
	}
	c.DrawTTF(pageX, 338, FontMD, "It will pause before these layers. Tap one to take it off the list.", th.Muted)
	const per = 7
	cw := (pageW - (per-1)*gap) / per
	for i, l := range j.PauseAt {
		if i == 2*per {
			break
		}
		a.btn(Rect{pageX + i%per*(cw+gap), 368 + i/per*52, cw, 44}, fmt.Sprintf("u_l%d", i), "", fmt.Sprint(l), btnPlain, func() {
			rest := slices.DeleteFunc(slices.Clone(j.PauseAt), func(v int) bool { return v == l })
			if err := a.srv.setPauses(rest); err != nil {
				a.toast(sentence(err.Error()))
			}
		})
	}
}

func pauseText(layers []int) string {
	var parts []string
	for i, l := range layers {
		if i == 3 {
			parts = append(parts, "...")
			break
		}
		parts = append(parts, fmt.Sprint(l))
	}
	return strings.Join(parts, ", ")
}
