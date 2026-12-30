package main

import (
	"bytes"
	"errors"
	"fmt"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const scanHead = "bssid / frequency / signal level / flags / ssid\n"

const scanSample = scanHead +
	"02:00:00:00:00:01\t2437\t-48\t[WPA2-PSK-CCMP][WPS][ESS]\tHome\n" +
	"02:00:00:00:00:02\t2412\t-71\t[WPA2-PSK-CCMP][ESS]\tHome\n" +
	"02:00:00:00:00:03\t2462\t-60\t[WPA2-PSK+SAE-CCMP][ESS]\tCaf\\xc3\\xa9 \\\"5\\\" \\\\o/\n" +
	"02:00:00:00:00:04\t2462\t-66\t[ESS]\tGuests\n" +
	"02:00:00:00:00:05\t2462\t-70\t[WPA2-EAP-CCMP][ESS]\tOffice\n" +
	"02:00:00:00:00:06\t2462\t-77\t[RSN-SAE-CCMP][ESS]\tNew only\n" +
	"02:00:00:00:00:07\t2462\t-80\t[WEP][ESS]\tOld router\n" +
	"02:00:00:00:00:08\t2462\t-50\t[WPA2-PSK-CCMP][ESS]\t\n" +
	"02:00:00:00:00:09\t2462\t-50\t[WPA2-PSK-CCMP][ESS]\t\\x00\\x00\\x00\n"

func TestTheNetworksNearby(t *testing.T) {
	want := []wifiNetwork{{"Home", -48, wifiPassword}, {`Café "5" \o/`, -60, wifiPassword}, {"Guests", -66, wifiOpen}, {"Office", -70, wifiCompany}, {"New only", -77, wifiOnlyWPA3}, {"Old router", -80, wifiOld}}
	if got := parseWifiScan(scanSample); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	for _, bad := range []string{"", "FAIL\n", scanHead, "a\tb\tc\td\te"} {
		if got := parseWifiScan(bad); len(got) != 0 {
			t.Errorf("%q gives %v", bad, got)
		}
	}
	for in, out := range map[string]string{`plain`: "plain", `tail\`: `tail\`, `\xzz`: `\xzz`, `a\x4`: `a\x4`, `\e\t`: "\x1b\t"} {
		if got := wifiName(in); got != out {
			t.Errorf("%q becomes %q, want %q", in, got, out)
		}
	}
}

// fakeWifi is a printer's Wi-Fi with one network that has a password.
type fakeWifi struct {
	mu      sync.Mutex
	path    string
	running bool // wpa_supplicant
	starts  int
	scans   int
	refuses int // polls since the wrong password
	extra   string
}

func (f *fakeWifi) config() string { b, _ := os.ReadFile(f.path); return string(b) }

func (f *fakeWifi) on() string {
	c := f.config()
	if strings.Contains(c, `psk="Right-1!"`) && strings.Contains(c, "ssid=486f6d65\n") {
		return "Home"
	}
	if strings.Contains(c, "old network") {
		return "Before"
	}
	return ""
}

func (f *fakeWifi) cli(args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.running {
		return "Failed to connect to non-global ctrl_ifname: wlan0", errors.New("exit status 255")
	}
	switch args[0] {
	case "scan":
		f.scans++
		return "OK\n", nil
	case "scan_results":
		return scanSample + f.extra, nil
	case "status":
		if n := f.on(); n != "" {
			return "bssid=02:00:00:00:00:01\nssid=" + n + "\nwpa_state=COMPLETED\n", nil
		}
		return "wpa_state=SCANNING\n", nil
	case "list_networks":
		f.refuses++
		if f.on() == "" && f.refuses%3 != 0 {
			return "network id / ssid / bssid / flags\n0\tHome\tany\t[TEMP-DISABLED]\n", nil
		}
		return "network id / ssid / bssid / flags\n0\tHome\tany\t[CURRENT]\n", nil
	}
	return "", errors.New("unknown " + args[0])
}

func useFakeWifi(t *testing.T, before string) *fakeWifi {
	f := &fakeWifi{path: filepath.Join(t.TempDir(), "wifi", "wpa_supplicant.conf"), running: before != ""}
	if before != "" {
		_ = os.MkdirAll(filepath.Dir(f.path), 0755)
		if err := os.WriteFile(f.path, []byte(before), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := wifiSys
	wifiSys = &wifiSystem{path: f.path, cli: f.cli, settle: 5 * time.Millisecond, wait: 600 * time.Millisecond, reconnect: func() {},
		start: func() error { f.mu.Lock(); defer f.mu.Unlock(); f.running = true; f.starts++; return nil },
		ip:    func() string { return "192.168.1.77" }}
	t.Cleanup(func() { wifiSys = old })
	return f
}

func tapID(t *testing.T, a *TouchApp, id string) {
	t.Helper()
	a.render()
	for _, b := range a.buttons {
		if b.ID == id {
			x, y := b.Rect.X+b.Rect.W/2, b.Rect.Y+b.Rect.H/2
			a.handleTouch(TouchEvent{X: x, Y: y, Down: true})
			a.handleTouch(TouchEvent{X: x, Y: y})
			a.render()
			return
		}
	}
	t.Fatalf("%s has no button %q", a.pageKey(), id)
}

// typeOn types a text the way a finger does, with the key for capitals and the one for signs.
func typeOn(t *testing.T, a *TouchApp, text string) {
	t.Helper()
	for _, r := range text {
		k := &a.wizard.line
		low := strings.ToLower(string(r))
		letter := low >= "a" && low <= "z"
		onLetters := letter || strings.ContainsRune(keyMoreL, r)
		if digit := r >= '0' && r <= '9'; !digit && r != ' ' && onLetters == k.symbols {
			tapID(t, a, "kb_other")
		}
		id := "kb_" + low
		if r == ' ' {
			id = "kb_space"
		}
		if letter && low != string(r) {
			tapID(t, a, "kb_shift")
		}
		tapID(t, a, id)
	}
}

func (a *TouchApp) scanned() bool { v := a.srv.wifi.view(); return !v.Scanning && len(v.Nets) > 0 }

func TestTheWifiWizard(t *testing.T) {
	a, _ := touchFixture(t)
	f := useFakeWifi(t, "old network")
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	a.open("settings", "network")
	waitFor(t, "the name of the network", func() bool { return a.wifiLabel() == "Before" })
	tapID(t, a, "w_new")
	waitFor(t, "the list", a.scanned)
	if f.scans != 1 {
		t.Errorf("%d scans", f.scans)
	}

	// Networks the printer cannot join say so, and lead nowhere.
	tapID(t, a, "wf_3")
	if a.sub != "wifi" || !strings.Contains(a.toastMsg, "cannot join") {
		t.Errorf("a network with a personal login leads to %q, message %q", a.sub, a.toastMsg)
	}
	// One without a password asks first.
	tapID(t, a, "wf_2")
	if a.modal == nil || !strings.Contains(a.modal.Message, "Guests") {
		t.Fatalf("an open network is joined without a question: %+v", a.modal)
	}
	a.modal = nil

	// Too short, then wrong, then right.
	tapID(t, a, "wf_0")
	typeOn(t, a, "Wrong")
	tapID(t, a, "kb_go")
	if a.sub != "wifikey" || !strings.Contains(a.wizard.err, "at least 8") || f.config() != "old network" {
		t.Fatalf("a short password: page %s, %q", a.sub, a.wizard.err)
	}
	typeOn(t, a, "-1!")
	began := time.Now()
	tapID(t, a, "kb_go")
	if a.sub != "wifigo" {
		t.Fatalf("after Connect: page %s, %q", a.sub, a.wizard.err)
	}
	waitFor(t, "the end of the try", func() bool { return !a.srv.wifiBusy.Load() })
	if took := time.Since(began); took > 450*time.Millisecond {
		t.Errorf("a refused password was tried for %v of 600 ms", took)
	}
	a.render()
	if a.sub != "wifikey" || a.wizard.line.text != "Wrong-1!" || !strings.Contains(a.wizard.err, "password is probably wrong") || f.config() != "old network" {
		t.Fatalf("after a wrong password: page %s, line %q, %q, file %q", a.sub, a.wizard.line.text, a.wizard.err, f.config())
	}
	n := a.srv.notices.next(true)
	if n == nil || n.OK || !strings.Contains(n.Text, "went back") {
		t.Fatalf("notice %+v", n)
	}
	a.srv.notices.confirm(n.ID)
	tapID(t, a, "kb_clear")
	typeOn(t, a, "Right-1!")
	tapID(t, a, "kb_go")
	waitFor(t, "the connection", func() bool { return !a.srv.wifiBusy.Load() })
	a.render()
	if a.sub != "network" || a.wifiLabel() != "Home" || f.on() != "Home" || strings.Contains(f.config(), "scan_ssid") {
		t.Errorf("page %s, on %q, file:\n%s", a.sub, a.wifiLabel(), f.config())
	}
	if n = a.srv.notices.next(true); n == nil || !n.OK || !strings.Contains(n.Text, "192.168.1.77") {
		t.Errorf("notice %+v", n)
	}
	a.srv.notices.confirm(n.ID)
	a.render()
	if a.wizard.line.text != "" {
		t.Error("the password is still in memory")
	}
	if s := logged.String(); strings.Contains(s, "Right-1") || strings.Contains(s, "Wrong-1") {
		t.Errorf("the password is in the log:\n%s", s)
	}
}

// Leaving in the middle forgets what was typed.
func TestALeftPasswordIsForgotten(t *testing.T) {
	a, _ := touchFixture(t)
	useFakeWifi(t, "old network")
	a.typeWifiPassword(wifiNetwork{Name: "Home"})
	typeOn(t, a, "secret12")
	tapID(t, a, "nav_home")
	a.open("settings", "wifikey")
	a.render()
	if a.wizard.line.text != "" || a.wizard.picked {
		t.Errorf("still there: %+v", a.wizard)
	}
}

// The first network of a printer: nothing runs yet, and there is nothing to go back to. A hidden
// one is called by its name.
func TestTheFirstNetworkAndAHiddenOne(t *testing.T) {
	a, _ := touchFixture(t)
	f := useFakeWifi(t, "")
	a.openWifi()
	waitFor(t, "the list", a.scanned)
	if f.starts != 1 {
		t.Errorf("wpa_supplicant was started %d times", f.starts)
	}
	tapID(t, a, "wf_other")
	tapID(t, a, "kb_go")
	if a.wizard.picked || a.wizard.err == "" {
		t.Error("a network without a name was accepted")
	}
	typeOn(t, a, "My Lair")
	tapID(t, a, "kb_go")
	if !a.wizard.picked || a.wizard.pick.Name != "My Lair" {
		t.Fatalf("%+v", a.wizard)
	}
	tapID(t, a, "back")
	if a.wizard.line.text != "My Lair" {
		t.Errorf("the name to correct is %q", a.wizard.line.text)
	}
	tapID(t, a, "kb_go")
	tapID(t, a, "kb_go") // no password: that is a question
	if a.modal == nil {
		t.Fatal("no question about a network without a password")
	}
	a.modal = nil
	typeOn(t, a, "12345678")
	tapID(t, a, "kb_go")
	waitFor(t, "the end of the try", func() bool { return !a.srv.wifiBusy.Load() })
	if c := f.config(); !strings.Contains(c, "ssid=4d79204c616972\n\tscan_ssid=1\n") {
		t.Errorf("file:\n%s", c)
	}
	if n := a.srv.notices.next(true); n == nil || strings.Contains(n.Text, "went back") {
		t.Errorf("notice %+v", n)
	}
}

func TestEverySignCanBeTyped(t *testing.T) {
	a, _ := touchFixture(t)
	var all strings.Builder
	for r := ' '; r <= '~'; r++ {
		all.WriteRune(r)
	}
	a.typeWifiPassword(wifiNetwork{Name: "Home"})
	a.wizard.line.max = 200
	typeOn(t, a, all.String())
	if a.wizard.line.text != all.String() {
		t.Errorf("typed %q", a.wizard.line.text)
	}
	a.wizard.line = touchText{max: 4}
	tapID(t, a, "kb_shift")
	tapID(t, a, "kb_shift")
	for _, id := range []string{"kb_a", "kb_b", "kb_shift", "kb_c", "kb_d", "kb_e"} {
		tapID(t, a, id)
	}
	if a.wizard.line.text != "ABcd" { // and not a fifth one
		t.Errorf("capitals: %q", a.wizard.line.text)
	}
	tapID(t, a, "kb_back")
	if a.wizard.line.text != "ABc" {
		t.Errorf("after Delete: %q", a.wizard.line.text)
	}
}

// A password is not on the screen for others to read, except the letter that was just typed.
func TestAPasswordIsShownAsDots(t *testing.T) {
	k := touchText{max: 63, secret: true}
	k.add("a")
	k.add("b")
	if got := k.visible(); got != "•b" {
		t.Errorf("right after typing: %q", got)
	}
	k.typedAt = time.Now().Add(-time.Minute)
	if got := k.visible(); got != "••" {
		t.Errorf("later: %q", got)
	}
	k.show = true
	if got := k.visible(); got != "ab" {
		t.Errorf("shown: %q", got)
	}
}

// Letters typed while the screen was drawing wait in line. The loop drops taps after a button has
// done its work, and that must not eat them.
func TestFastTypingLosesNothing(t *testing.T) {
	a, _ := touchFixture(t)
	a.typeWifiPassword(wifiNetwork{Name: "Home"})
	a.render()
	at := map[string]Rect{}
	for _, b := range a.buttons {
		at[b.ID] = b.Rect
	}
	acted := false
	for _, id := range []string{"kb_shift", "kb_f", "kb_a", "kb_s", "kb_t"} { // no picture in between
		r := at[id]
		for _, down := range []bool{true, false} {
			if !acted {
				acted = a.handleTouch(TouchEvent{X: r.X + 5, Y: r.Y + 5, Down: down})
			}
		}
	}
	if a.wizard.line.text != "Fast" {
		t.Errorf("typed %q", a.wizard.line.text)
	}
}

func TestTheWebPageGetsTheSameNetworks(t *testing.T) {
	_, _, ts := newTestServer(t, aceStatus(""))
	useFakeWifi(t, "old network")
	res, err := http.Get(ts.URL + "/opens1/wifi/scan")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if s := string(body); !strings.Contains(s, "Café") || strings.Count(s, "Home") != 1 || strings.Index(s, "Home") > strings.Index(s, "Guests") {
		t.Errorf("%s", s)
	}
}

// The keys of both layers and the list with several pages must fit a finger, too. With
// OPENS1_SHOTS=<folder> the pictures are written as well.
func TestTheWifiPagesFitAFinger(t *testing.T) {
	a, _ := touchFixture(t)
	f := useFakeWifi(t, "old network")
	for i := 0; i < 6; i++ {
		f.extra += fmt.Sprintf("02:00:00:00:01:0%d\t2462\t-8%d\t[WPA2-PSK-CCMP][ESS]\tNeighbour with quite a long name %d\n", i, i, i)
	}
	a.srv.wifi.mu.Lock()
	a.srv.wifi.nets, a.srv.wifi.current = parseWifiScan(scanSample+f.extra), "Home"
	a.srv.wifi.mu.Unlock()
	n := 0
	check := func(name string) {
		a.render()
		for i, b := range a.buttons {
			r := b.Rect
			if r.W < 40 || r.H < 40 || r.X < 0 || r.X+r.W > 800 || r.Y+r.H > 490 {
				t.Errorf("%s: %q is at %+v", name, b.ID, r)
			}
			for _, o := range a.buttons[i+1:] {
				if r.X < o.Rect.X+o.Rect.W && o.Rect.X < r.X+r.W && r.Y < o.Rect.Y+o.Rect.H && o.Rect.Y < r.Y+r.H && strings.HasPrefix(b.ID, "kb_") {
					t.Errorf("%s: %q lies on %q", name, o.ID, b.ID)
				}
			}
		}
		if dir := os.Getenv("OPENS1_SHOTS"); dir != "" {
			out, err := os.Create(filepath.Join(dir, fmt.Sprintf("wifi_%02d_%s.png", n, name)))
			if err != nil {
				t.Fatal(err)
			}
			_ = png.Encode(out, a.canvas.Img)
			out.Close()
		}
		n++
	}
	a.tab, a.sub = "settings", "network"
	check("network")
	a.sub = "wifi"
	check("list")
	a.wizard.page = 2
	check("last page")
	a.wizard.hidden = false
	a.typeWifiPassword(wifiNetwork{Name: "Home"})
	check("password empty")
	typeOn(t, a, "Summer-time")
	check("password typed")
	a.wizard.line.show, a.wizard.line.symbols = true, true
	a.wizard.line.text = strings.Repeat("Mw-", 21)
	check("signs and a long one")
	a.wizard.line.symbols, a.wizard.line.caps = false, true
	a.wizard.err = capital((&wifiFailure{why: errWifiRefused, back: true}).Error())
	check("refused")
	a.wizard = wifiWizard{}
	a.typeWifiName()
	check("hidden name")
	a.srv.wifi.mu.Lock()
	a.srv.wifi.trying, a.srv.wifi.since = "Home", time.Now().Add(-20*time.Second)
	a.srv.wifi.mu.Unlock()
	a.sub = "wifigo"
	check("connecting")
	SetThemeMode("light")
	a.sub = "wifi"
	a.wizard.page = 0
	check("list light")
}

// Accented letters used to be drawn as "~", in the names of networks and of files.
func TestTheScreenKnowsMoreThanEnglish(t *testing.T) {
	for in, want := range map[string]string{"Café Für": "Café Für", "Łódź ß": "Łódź ß", "Дом": "Дом", "a\x00\nb": "a~b", "\U0001F680 fast": "~ fast"} {
		if got := truncateText(in, 40); got != want {
			t.Errorf("%q is drawn as %q, want %q", in, got, want)
		}
	}
}
