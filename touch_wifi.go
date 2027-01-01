package main

import (
	"fmt"
	"strings"
	"time"
)

// The Wi-Fi wizard: choose a network, type its password, and see whether it works. The pages are
// settings/wifi, settings/wifikey and settings/wifigo.

type wifiWizard struct {
	page   int
	pick   wifiNetwork
	picked bool      // pick is known; before that the name of a hidden network is typed
	hidden bool      // the name was typed
	line   touchText // the line on the keyboard
	err    string
}

const (
	wifiPerPage = 5
	maxPassword = 63
)

func (a *TouchApp) inWifiWizard() bool {
	return a.tab == "settings" && strings.HasPrefix(a.sub, "wifi")
}

func (a *TouchApp) toNetwork() { a.open("settings", "network") }

// openWifi starts the wizard, or shows how the network that is being tried is doing.
func (a *TouchApp) openWifi() {
	if a.srv.wifiBusy.Load() {
		a.open("settings", "wifigo")
		return
	}
	a.wizard = wifiWizard{}
	a.open("settings", "wifi")
}

func (a *TouchApp) typeWifiName() {
	name := ""
	if a.wizard.hidden && a.wizard.picked { // back from the password, to correct the name
		name = a.wizard.pick.Name
	}
	a.wizard.picked, a.wizard.hidden, a.wizard.err = false, true, ""
	a.wizard.line = touchText{max: 32, text: name}
	a.open("settings", "wifikey")
}

func (a *TouchApp) typeWifiPassword(n wifiNetwork) {
	a.wizard.pick, a.wizard.picked, a.wizard.err = n, true, ""
	a.wizard.line = touchText{max: maxPassword, secret: true}
	a.open("settings", "wifikey")
}

func (a *TouchApp) joinWifi(name, password string) {
	if err := a.srv.connectWifi(name, password); err != nil {
		a.wizard.err = capital(err.Error())
		return
	}
	a.wizard.err = ""
	a.open("settings", "wifigo")
}

func capital(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func (a *TouchApp) askOpenWifi(name string) {
	a.ask("No password", "Connect to "+a.canvas.Fit(FontMD, name, 300)+" without a password?", "Everyone in reach can use such a network, and then also this printer.", "Connect", false, func() { a.joinWifi(name, "") })
}

func (k wifiKind) text() string {
	switch k {
	case wifiOpen:
		return "No password"
	case wifiCompany:
		return "Asks for a personal login. The printer cannot do that"
	case wifiOnlyWPA3:
		return "WPA3 only. The printer needs WPA2"
	case wifiOld:
		return "WEP, too old to be safe. The printer needs WPA2"
	}
	return "Password needed"
}

func (a *TouchApp) wifiBars(x, y, bars int) {
	for i := 0; i < 4; i++ {
		col := CurrentTheme().SurfaceHover
		if i < bars {
			col = CurrentTheme().Accent
		}
		h := 7 + i*6
		a.canvas.FillRect(x+i*8, y+25-h, 5, h, col)
	}
}

func (a *TouchApp) pageWifi(f *touchFrame) {
	a.header("Choose a network", a.toNetwork)
	c, th, v := a.canvas, f.th, a.srv.wifi.view()
	label := "Search again"
	if v.Scanning {
		label = "Searching..."
	}
	a.btn(Rect{pageR - 180, 12, 180, 46}, "wf_re", "refresh", label, btnPlain, func() { a.srv.refreshWifi(a.requestRedraw) })

	pages := max(1, (len(v.Nets)+wifiPerPage-1)/wifiPerPage)
	a.wizard.page = min(a.wizard.page, pages-1)
	if len(v.Nets) == 0 {
		msg, more := "Looking for networks...", "This takes a few seconds"
		if !v.Scanning {
			msg, more = "No network found", "Is the router on, and near enough?"
			if v.ScanErr != "" {
				msg, more = "The search did not work", capital(v.ScanErr)
			}
		}
		c.DrawSVG(pageX+pageW/2-28, 150, 56, "wifi", th.Muted)
		c.DrawTTFCentered(Rect{pageX, 220, pageW, 30}, FontTitle, msg, th.Text)
		c.DrawTTFCentered(Rect{pageX, 252, pageW, 24}, FontMD, more, th.Muted)
	}
	first := a.wizard.page * wifiPerPage
	for i := first; i < min(first+wifiPerPage, len(v.Nets)); i++ {
		n := v.Nets[i]
		r := Rect{pageX, 72 + (i-first)*64, pageW, 58}
		id := fmt.Sprintf("wf_%d", i-first)
		a.card(r, id)
		a.wifiBars(r.X+20, r.Y+16, n.bars())
		col := th.Text
		if !n.Kind.joinable() {
			col = th.Muted
		}
		c.DrawTTF(r.X+68, r.Y+9, FontMDBold, c.Fit(FontMDBold, n.Name, 420), col)
		c.DrawTTF(r.X+68, r.Y+32, FontSM, n.Kind.text(), th.Muted)
		if n.Name == v.Current {
			c.DrawTTFRight(r.X+r.W-18, r.Y+20, FontMDBold, "Connected", th.Accent)
		}
		a.hit(r, id, func() {
			switch {
			case !n.Kind.joinable():
				a.toast("The printer cannot join this network")
			case n.Kind == wifiOpen:
				a.askOpenWifi(n.Name)
			default:
				a.wizard.hidden = false
				a.typeWifiPassword(n)
			}
		})
	}
	const y = 404
	a.btn(Rect{pageX, y, 210, 56}, "wf_other", "plus", "Hidden network", btnPlain, a.typeWifiName)
	c.DrawTTF(pageX+226, y+10, FontSM, "Not in the list? The printer sees", th.Muted)
	c.DrawTTF(pageX+226, y+29, FontSM, "2.4 GHz networks only, not 5 GHz.", th.Muted)
	if pages > 1 {
		a.stepper(pageR-190, y+6, 190, "wf_pg", fmt.Sprintf("%d / %d", a.wizard.page+1, pages),
			func() { a.wizard.page = max(a.wizard.page-1, 0) }, func() { a.wizard.page++ })
	}
}

func (a *TouchApp) pageWifiKey(f *touchFrame) {
	c, th, w := a.canvas, f.th, &a.wizard
	if w.line.max == 0 { // opened without a network
		w.hidden, w.line = true, touchText{max: 32}
	}
	title, hint, done, note := "Name of the network", "Exactly as the router has it", "Next", "Capital and small letters count"
	back := func() { a.open("settings", "wifi") }
	ready, wrong := w.line.text != "", "Type the name first"
	enter := func() { a.typeWifiPassword(wifiNetwork{Name: w.line.text}) }
	if w.picked {
		name := w.pick.Name
		title, hint, done = c.Fit(FontTitle, "Password for "+name, pageW-60), "Wi-Fi password", "Connect"
		note = "8 to 63 letters, digits or signs"
		ready, wrong = len(w.line.text) >= 8, "A Wi-Fi password has at least 8 letters, digits or signs"
		enter = func() { a.joinWifi(name, w.line.text) }
		if w.hidden {
			back = a.typeWifiName
			if w.line.text == "" {
				note = "Leave it empty if the network has no password"
				ready, enter = true, func() { a.askOpenWifi(name) }
			}
		}
	}
	a.header(title, back)
	a.textField(70, &w.line, hint)
	col := th.Muted
	if w.err != "" {
		note, col = w.err, th.Danger
	}
	c.DrawTTF(pageX+4, 125, FontSM, c.Fit(FontSM, note, pageW-8), col)
	a.keyboard(&w.line, done, ready, func() {
		if !ready {
			w.err = wrong
			return
		}
		w.err = ""
		enter()
	})
}

func (a *TouchApp) pageWifiGo(f *touchFrame) {
	v := a.srv.wifi.view()
	if v.Trying == "" {
		// It is over. The message says how it ended; the page below it is the one to go on with.
		if v.Failed != "" && a.wizard.picked && a.wizard.line.text != "" {
			a.wizard.err = capital(v.Failed)
			a.sub = "wifikey"
			a.pageWifiKey(f)
			return
		}
		a.sub = "network"
		a.pageNetwork(f)
		return
	}
	a.header("Connecting", a.toNetwork)
	c, th := a.canvas, f.th
	a.card(Rect{pageX, 72, pageW, 300}, "")
	a.iconDisc(pageX+pageW/2, 140, 36, "wifi", th.Accent)
	c.DrawTTFCentered(Rect{pageX, 192, pageW, 34}, FontXL, c.Fit(FontXL, v.Trying, pageW-60), th.Text)
	c.DrawProgressBar(pageX+120, 246, pageW-240, 8, time.Since(v.Since).Seconds()/wifiWait.Seconds(), th.SurfaceHover, th.Accent)
	for i, l := range []string{"This takes up to a minute.", "If it does not work, the printer goes back to the network from before."} {
		c.DrawTTFCentered(Rect{pageX, 276 + i*28, pageW, 24}, FontMD, l, th.Muted)
	}
}

// wifiLabel is the network the printer is on, for the Network page.
func (a *TouchApp) wifiLabel() string {
	v := a.srv.wifi.view()
	if v.Trying != "" {
		return "Connecting to " + v.Trying
	}
	return nonEmpty(v.Current, "not connected")
}

// pageWebKey sets the password of the web page. The screen shows it on request, so it is typed once.
func (a *TouchApp) pageWebKey(f *touchFrame) {
	c, th := a.canvas, f.th
	if a.keyLine.max == 0 {
		a.keyLine = touchText{max: 63, secret: true}
	}
	a.header("Password for the web page", a.toNetwork)
	a.textField(70, &a.keyLine, "New password")
	note, col := fmt.Sprintf("At least %d letters, digits or signs", authShortest), th.Muted
	if a.keyErr != "" {
		note, col = a.keyErr, th.Danger
	}
	c.DrawTTF(pageX+4, 125, FontSM, c.Fit(FontSM, note, pageW-8), col)
	ready := len(a.keyLine.text) >= authShortest
	a.keyboard(&a.keyLine, "Save", ready, func() {
		if !ready {
			a.keyErr = fmt.Sprintf("That is too short: at least %d letters, digits or signs", authShortest)
			return
		}
		word := a.keyLine.text
		a.keyLine, a.keyErr = touchText{}, ""
		a.toNetwork()
		a.run("The web page asks for the password now", func() error { return a.srv.auth.set(word) })
	})
}
