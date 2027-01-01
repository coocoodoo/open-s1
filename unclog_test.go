package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type unclogPlay struct {
	t   *testing.T
	srv *OpenS1Server
	eng *fakeEngine
	url string
}

// press waits for the step with this title and answers it.
func (p unclogPlay) press(title string, button int) {
	p.t.Helper()
	var step *unclogStep
	waitFor(p.t, "the step "+title, func() bool {
		_, step = p.srv.guide.now()
		return step != nil && step.Title == title
	})
	if code, m := post(p.t, p.url+"/opens1/unclog", fmt.Sprintf(`{"action":"answer","id":%d,"button":%d}`, step.ID, button)); code != 200 {
		p.t.Fatalf("%s: %d %v", title, code, m)
	}
}

func (p unclogPlay) ended() Notice {
	p.t.Helper()
	waitFor(p.t, "the end", func() bool { return p.srv.prep.snapshot()["active"] != true && p.srv.notices.next(false) != nil })
	n := *p.srv.notices.next(false)
	p.srv.notices.confirm(n.ID)
	return n
}

func playUnclog(t *testing.T) unclogPlay {
	t.Helper()
	srv, eng, url := newCalServer(t)
	setHub(srv, eng, "0-0", 1)
	if err := srv.startUnclog("PETG"); err != nil {
		t.Fatal(err)
	}
	return unclogPlay{t, srv, eng, url}
}

func TestUnclogWithAHotPush(t *testing.T) {
	p := playUnclog(t)
	waitFor(t, "the first step", func() bool { _, s := p.srv.guide.now(); return s != nil })
	if s := p.eng.sent(); strings.Contains(s, "G28") || strings.Contains(s, "M104 S2") {
		t.Errorf("moved or heated before anybody said that the hands are out: %q", s)
	}
	writeGcode(t, p.eng, "a.gcode", boxGcode(3))
	if err := p.srv.startPrintFile("a.gcode"); err == nil {
		t.Error("a print starts while somebody has a hand in the printer")
	}
	p.press("Before you start", 0)
	p.press("Look at the nozzle", 2) // again
	p.press("Look at the nozzle", 0) // it flows
	if n := p.ended(); !n.OK || !strings.Contains(n.Text, "small plug") {
		t.Errorf("%+v", n)
	}
	s := p.eng.sent()
	if !strings.Contains(s, "M104 S260") || strings.Count(s, "G1 E30") != 2 || !strings.HasSuffix(strings.TrimSpace(s), "M107") || !strings.Contains(s, "M104 S0\nM107") {
		t.Errorf("%s", s)
	}
}

func TestUnclogWithAColdPull(t *testing.T) {
	p := playUnclog(t)
	p.press("Before you start", 0)
	p.press("Look at the nozzle", 1)
	p.press("A needle from below", 1) // none there
	p.press("Take the tube off", 0)
	p.press("Put the PLA in", 0)
	p.press("Is the PLA in the nozzle?", 1)
	p.press("Is the PLA in the nozzle?", 0)
	p.press("Pull it out", 1) // it holds
	p.press("Pull it out", 0)
	p.press("Look at the tip", 1) // once more
	p.press("Put the PLA in", 0)
	p.press("Is the PLA in the nozzle?", 0)
	p.press("Pull it out", 0)
	p.press("Look at the tip", 0)
	p.press("Put the tube back", 0)
	if n := p.ended(); !n.OK || !strings.Contains(n.Text, "clean") {
		t.Errorf("%+v", n)
	}
	s := p.eng.sent()
	for _, w := range []string{"UNWIND", "G1 E60", "M104 S90\nM106 S255", "M104 S100", "SET_STEPPER_ENABLE STEPPER=extruder ENABLE=0"} {
		if !strings.Contains(s, w) {
			t.Errorf("%q is missing in\n%s", w, s)
		}
	}
	if on := p.srv.guide.on(); on {
		t.Error("still on")
	}
}

func TestUnclogIsStoppedOrLeft(t *testing.T) {
	p := playUnclog(t)
	p.press("Before you start", 0)
	waitFor(t, "the step", func() bool { _, s := p.srv.guide.now(); return s != nil && s.Title == "Look at the nozzle" })
	forget(p.eng)
	if code, _ := post(t, p.url+"/opens1/unclog", `{"action":"stop"}`); code != 200 {
		t.Error(code)
	}
	waitFor(t, "the end", func() bool { return p.srv.prep.snapshot()["active"] != true })
	if s := p.eng.sent(); !strings.Contains(s, "M104 S0") || p.srv.guide.on() {
		t.Errorf("the heater stays on: %q", s)
	}
	if code, _ := post(t, p.url+"/opens1/unclog", `{"action":"answer","id":2,"button":0}`); code != 409 {
		t.Error("an answer to a step that is over")
	}

	old := unclogPatience
	unclogPatience = 30 * time.Millisecond
	defer func() { unclogPatience = old }()
	forget(p.eng)
	if err := p.srv.startUnclog("PLA"); err != nil {
		t.Fatal(err)
	}
	if n := p.ended(); n.OK || !strings.Contains(n.Text, "obody answered") {
		t.Errorf("%+v", n)
	}
	if !strings.Contains(p.eng.sent(), "M104 S0") {
		t.Error("nobody is there, and the heater stays on")
	}
}

func TestTheUnclogPageFollows(t *testing.T) {
	a, eng := touchFixture(t)
	old := prepPollInterval
	prepPollInterval = 5 * time.Millisecond
	defer func() { prepPollInterval = old }()
	setHub(a.srv, eng, "0-0", 1)
	press := func(id string) {
		t.Helper()
		waitFor(t, "the button "+id, func() bool {
			a.show("settings/unclog")
			for _, b := range a.buttons {
				if b.ID == id {
					b.Action()
					return true
				}
			}
			return false
		})
	}
	press("un_go")
	waitFor(t, "the first step", func() bool { _, s := a.srv.guide.now(); return s != nil })
	a.show("home")
	if !strings.Contains(fmt.Sprint(a.buttons), "un_0") {
		t.Error("the home page does not show the step")
	}
	press("un_0")
	waitFor(t, "the next step", func() bool { _, s := a.srv.guide.now(); return s != nil && s.Title == "Look at the nozzle" })
	a.show("settings/unclog")
	for i, b := range a.buttons {
		for _, o := range a.buttons[i+1:] {
			if o.ID != b.ID && o.Rect.Contains(b.Rect.X+b.Rect.W/2, b.Rect.Y+b.Rect.H/2) {
				t.Errorf("%q covers %q", o.ID, b.ID)
			}
		}
	}
	press("un_0")
	waitFor(t, "the end", func() bool { return !a.srv.guide.on() })
}
