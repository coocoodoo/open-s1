package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Wi-Fi: which networks are near, and joining one of them. The touchscreen's wizard and the web
// page both use this. How a change is tried and taken back is in host.go (switchWifi).

type wifiKind int

const (
	wifiPassword wifiKind = iota
	wifiOpen
	wifiCompany // a login of its own for every person
	wifiOnlyWPA3
	wifiOld // WEP
)

// joinable says whether the printer can join a network of this kind.
func (k wifiKind) joinable() bool { return k == wifiPassword || k == wifiOpen }

type wifiNetwork struct {
	Name   string
	Signal int // dBm: -40 is next to the router, -85 hardly there
	Kind   wifiKind
}

// bars is the signal as 1 to 4 bars.
func (n wifiNetwork) bars() int {
	switch {
	case n.Signal >= -55:
		return 4
	case n.Signal >= -65:
		return 3
	case n.Signal >= -75:
		return 2
	}
	return 1
}

// wifiState is what is known about the networks.
type wifiState struct {
	scanMu sync.Mutex // one scan at a time

	mu       sync.Mutex
	nets     []wifiNetwork
	current  string // the network the printer is on
	scanning bool
	scanErr  string
	trying   string // the network that is being tried
	since    time.Time
	failed   string // why the last try did not work; empty when it did
}

type wifiView struct {
	Nets            []wifiNetwork
	Current, Trying string
	Scanning        bool
	ScanErr, Failed string
	Since           time.Time
}

func (w *wifiState) view() wifiView {
	w.mu.Lock()
	defer w.mu.Unlock()
	return wifiView{Nets: append([]wifiNetwork(nil), w.nets...), Current: w.current, Trying: w.trying, Scanning: w.scanning, ScanErr: w.scanErr, Failed: w.failed, Since: w.since}
}

func (w *wifiState) seen(name string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, n := range w.nets {
		if n.Name == name {
			return true
		}
	}
	return false
}

// wifiSystem is the printer's side of it. Tests put their own in its place.
type wifiSystem struct {
	path      string
	cli       func(args ...string) (string, error) // wpa_cli
	start     func() error                         // sees to it that wpa_supplicant runs
	reconnect func()                               // takes the network from the file
	ip        func() string                        // the address on the Wi-Fi, empty without one
	settle    time.Duration                        // a scan takes this long
	wait      time.Duration                        // a network has this long to answer
}

const (
	wpaConfigPath = "/userdata/wifi_cfg/wpa_supplicant.conf"
	// A printer that never had a network has no such file, and then nothing starts wpa_supplicant.
	// For looking around it gets this one, which names no network.
	wpaLookPath = "/tmp/opens1_wifi_look.conf"
	wifiWait    = 60 * time.Second
)

// wifiSys is nil where there is no printer.
var wifiSys = func() *wifiSystem {
	if runtime.GOOS != "linux" {
		return nil
	}
	return &wifiSystem{path: wpaConfigPath, cli: wpaCli, start: startSupplicant, reconnect: wifiReconnect, ip: wlanIP, settle: 4 * time.Second, wait: wifiWait}
}()

func wpaCli(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "wpa_cli", append([]string{"-i", "wlan0"}, args...)...).CombinedOutput()
	return string(out), err
}

// wlanIP is the address of the Wi-Fi itself. getLocalIP may be the one of a network cable, and it
// remembers its answer for a few seconds.
func wlanIP() string {
	dev, err := net.InterfaceByName("wlan0")
	if err != nil {
		return ""
	}
	addrs, _ := dev.Addrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLinkLocalUnicast() {
			return n.IP.String()
		}
	}
	return ""
}

// wifiAddress is the address to tell the user.
func wifiAddress() string {
	if wifiSys != nil {
		if ip := wifiSys.ip(); ip != "" {
			return ip
		}
	}
	return getLocalIP()
}

const wifiDriverScript = `mkdir -p /userdata/wifi_cfg /var/run/wpa_supplicant
if [ ! -d /sys/class/net/wlan0 ]; then
  [ -f /oem/usr/ko/cfg80211.ko ] && insmod /oem/usr/ko/cfg80211.ko 2>/dev/null
  sleep 1
  [ -f /oem/usr/ko/RTL8723DS.ko ] && insmod /oem/usr/ko/RTL8723DS.ko 2>/dev/null
  sleep 2
fi
ifconfig wlan0 up 2>/dev/null
`

func runSupplicant(config string) {
	_ = exec.Command("sh", "-c", wifiDriverScript+"killall wpa_supplicant 2>/dev/null; sleep 1\nwpa_supplicant -Dnl80211 -i wlan0 -c "+config+" >/tmp/wpa.log 2>&1 &\nsleep 2").Run()
}

func supplicantAnswers() bool {
	out, _ := wpaCli("ping")
	return strings.Contains(out, "PONG")
}

func startSupplicant() error {
	if supplicantAnswers() {
		return nil
	}
	config := wpaConfigPath
	if st, err := os.Stat(config); err != nil || st.Size() == 0 {
		config = wpaLookPath
		if err := os.WriteFile(config, []byte("ctrl_interface=/var/run/wpa_supplicant\n"), 0600); err != nil {
			return err
		}
	}
	runSupplicant(config)
	if !supplicantAnswers() {
		return errors.New("the printer's Wi-Fi did not start")
	}
	return nil
}

// supplicantLooksOnly says that the running wpa_supplicant is the one for looking around. It would
// read its own file again and never see the network that was chosen.
func supplicantLooksOnly() bool {
	files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && strings.HasPrefix(filepath.Base(strings.SplitN(string(b), "\x00", 2)[0]), "wpa_supplicant") && strings.Contains(string(b), wpaLookPath) {
			return true
		}
	}
	return false
}

func wifiReconnect() {
	_ = exec.Command("sh", "-c", "ip addr flush dev wlan0 2>/dev/null").Run()
	if supplicantLooksOnly() || !supplicantAnswers() {
		runSupplicant(wpaConfigPath)
	} else {
		_, _ = wpaCli("reconfigure")
	}
	_ = exec.Command("sh", "-c", "killall udhcpc 2>/dev/null; udhcpc -b -i wlan0 >/tmp/udhcpc.log 2>&1 &").Run()
}

// wifiName undoes how wpa_cli writes a name: "Caf\xc3\xa9" is Café.
func wifiName(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			out = append(out, s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'e':
			out = append(out, 27)
		case 'x':
			if i+2 < len(s) {
				if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					out = append(out, byte(v))
					i += 2
					continue
				}
			}
			out = append(out, '\\', 'x')
		default: // \\ and \"
			out = append(out, s[i])
		}
	}
	return string(out)
}

func wifiKindOf(flags string) wifiKind {
	switch {
	case strings.Contains(flags, "PSK"):
		return wifiPassword
	case strings.Contains(flags, "EAP"):
		return wifiCompany
	case strings.Contains(flags, "SAE"), strings.Contains(flags, "OWE"):
		return wifiOnlyWPA3
	case strings.Contains(flags, "WEP"):
		return wifiOld
	}
	return wifiOpen
}

// parseWifiScan reads the answer of "scan_results": the strongest first, every name once.
func parseWifiScan(out string) []wifiNetwork {
	best := map[string]wifiNetwork{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(strings.TrimRight(line, "\r"), "\t", 5)
		if len(f) < 5 {
			continue
		}
		signal, err := strconv.Atoi(f[2])
		name := wifiName(f[4])
		if err != nil || strings.Trim(name, "\x00") == "" { // the heading, or a network that hides its name
			continue
		}
		if old, ok := best[name]; !ok || signal > old.Signal {
			best[name] = wifiNetwork{Name: name, Signal: signal, Kind: wifiKindOf(f[3])}
		}
	}
	list := make([]wifiNetwork, 0, len(best))
	for _, n := range best {
		list = append(list, n)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Signal != list[j].Signal {
			return list[i].Signal > list[j].Signal
		}
		return list[i].Name < list[j].Name
	})
	return list
}

// wifiOn reads the network the printer is on now.
func (sys *wifiSystem) wifiOn() (name string, joined bool) {
	out, _ := sys.cli("status")
	for _, l := range strings.Split(out, "\n") {
		k, v, _ := strings.Cut(strings.TrimRight(l, "\r"), "=")
		switch k {
		case "ssid":
			name = wifiName(v)
		case "wpa_state":
			joined = v == "COMPLETED"
		}
	}
	return name, joined
}

// scanWifi looks for networks. progress is called when what is known already has been read, which
// is a few seconds before the scan is over.
func (s *OpenS1Server) scanWifi(progress func()) error {
	sys := wifiSys
	if sys == nil {
		return errors.New("Wi-Fi can only be set up on the printer")
	}
	s.wifi.scanMu.Lock()
	defer s.wifi.scanMu.Unlock()
	if err := sys.start(); err != nil {
		return err
	}
	read := func() {
		out, _ := sys.cli("scan_results")
		name, joined := sys.wifiOn()
		if !joined {
			name = ""
		}
		list := parseWifiScan(out)
		s.wifi.mu.Lock()
		s.wifi.nets, s.wifi.current = list, name
		s.wifi.mu.Unlock()
	}
	read()
	if s.wifiBusy.Load() { // a scan would get in the way of the network that is being tried
		return nil
	}
	if progress != nil {
		progress()
	}
	_, _ = sys.cli("scan")
	time.Sleep(sys.settle)
	read()
	return nil
}

// refreshWifi scans in the background, for the touchscreen.
func (s *OpenS1Server) refreshWifi(changed func()) {
	s.wifi.mu.Lock()
	if s.wifi.scanning {
		s.wifi.mu.Unlock()
		return
	}
	s.wifi.scanning, s.wifi.scanErr = true, ""
	s.wifi.mu.Unlock()
	go func() {
		err := s.scanWifi(changed)
		s.wifi.mu.Lock()
		s.wifi.scanning = false
		if err != nil {
			s.wifi.scanErr = err.Error()
		}
		s.wifi.mu.Unlock()
		changed()
	}()
}

// refreshWifiName reads the name of the network the printer is on, without a scan.
func (s *OpenS1Server) refreshWifiName(changed func()) {
	sys := wifiSys
	if sys == nil {
		return
	}
	go func() {
		name, joined := sys.wifiOn()
		if !joined {
			name = ""
		}
		s.wifi.mu.Lock()
		s.wifi.current = name
		s.wifi.mu.Unlock()
		changed()
	}()
}

var errWifiRefused = errors.New("it refused the printer, so the password is probably wrong")

// joined returns the question "is the printer on this network now?". The answer has an error when
// more waiting is of no use: after a wrong password wpa_supplicant leaves the network alone for a
// while and tries again, over and over. The second refusal is taken for an answer. One alone can
// be a weak signal.
func (sys *wifiSystem) joined(ssid string) func() (bool, error) {
	refusals, polls, was := 0, 0, false
	return func() (bool, error) {
		if name, ok := sys.wifiOn(); ok && name == ssid {
			return sys.ip() != "", nil
		}
		out, _ := sys.cli("list_networks")
		now := strings.Contains(out, "TEMP-DISABLED")
		if now {
			polls++
			if !was {
				refusals++
			}
		}
		was = now
		if refusals >= 2 || polls >= 8 {
			return false, errWifiRefused
		}
		return false, nil
	}
}

func (s *OpenS1Server) connectWifi(ssid, password string) error {
	// A network that did not show up in a scan may be one that hides its name. It has to be
	// called by its name to answer.
	cfg, err := buildWPAConfig(ssid, password, !s.wifi.seen(ssid))
	sys := wifiSys
	if err != nil || sys == nil {
		return err
	}
	_ = os.MkdirAll(filepath.Dir(sys.path), 0755)
	return s.changeWifi(sys.path, cfg, ssid, sys.reconnect, sys.joined(ssid), sys.wait)
}
