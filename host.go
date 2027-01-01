package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The Linux side of the printer: storage, load, clock, Wi-Fi, and the rule that nothing may
// restart the machine under a running print by accident.

const mb = 1 << 20

var diskUsage = platformDiskUsage // replaced in tests

// enoughSpace reports whether a folder can take that many more bytes and keep a reserve. An
// unknown size counts as enough.
func enoughSpace(dir string, need uint64) bool {
	_, free, ok := diskUsage(dir)
	return !ok || free >= need
}

const (
	reserveUpload    = 64 * mb
	reserveTimelapse = 120 * mb // the timelapse folder shares its partition with printer.cfg
	reservePreview   = 150 * mb
	lowStorage       = 200 * mb
)

func getDiskUsage(path string) map[string]any {
	total, free, ok := diskUsage(path)
	if !ok {
		return map[string]any{"total": 0, "used": 0, "free": 0}
	}
	return map[string]any{"total": total, "used": total - free, "free": free}
}

func folderSize(dir string) (bytes int64, files int) {
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				bytes += info.Size()
				files++
			}
		}
		return nil
	})
	return bytes, files
}

// printFiles counts what can be printed. The printer keeps a small file with the slots beside each.
func printFiles(dir string) (n int) {
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.EqualFold(filepath.Ext(d.Name()), ".gcode") {
			n++
		}
		return nil
	})
	return n
}

type storageInfo struct {
	Total     uint64 `json:"total"`
	Free      uint64 `json:"free"`
	Gcode     int64  `json:"gcode"`
	GcodeN    int    `json:"gcode_files"`
	Timelapse int64  `json:"timelapse"`
	TimelapsN int    `json:"timelapse_files"`
	Previews  int64  `json:"previews"`
	Internal  uint64 `json:"internal_free"` // partition with the settings and timelapses
}

func (s *OpenS1Server) storage() storageInfo {
	var i storageInfo
	i.Total, i.Free, _ = diskUsage(s.gcodeDir)
	i.Gcode, _ = folderSize(s.gcodeDir)
	i.GcodeN = printFiles(s.gcodeDir)
	if s.vision != nil {
		i.Timelapse, i.TimelapsN = folderSize(s.vision.dir)
		_, i.Internal, _ = diskUsage(s.vision.dir)
	}
	if s.preview != nil {
		i.Previews, _ = folderSize(s.preview.dir)
	}
	return i
}

func sizeText(b uint64) string {
	if b >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(b)/(1<<30))
	}
	return fmt.Sprintf("%d MB", b/mb)
}

// cpuMeter turns the kernel's running counters into the load since the last reading.
type cpuMeter struct {
	mu         sync.Mutex
	busy, all  uint64
	last       float64
	lastSample time.Time
}

func (m *cpuMeter) percent() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Since(m.lastSample) < time.Second {
		return m.last
	}
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0
	}
	line, _, _ := strings.Cut(string(b), "\n")
	var all, idle uint64
	for i, f := range strings.Fields(line)[1:] {
		v, _ := strconv.ParseUint(f, 10, 64)
		if i < 8 {
			all += v
		}
		if i == 3 || i == 4 { // idle and waiting for storage
			idle += v
		}
	}
	busy := all - idle
	if d := all - m.all; m.all > 0 && d > 0 {
		m.last = float64(int(float64(busy-m.busy)/float64(d)*1000)) / 10
	}
	m.busy, m.all, m.lastSample = busy, all, time.Now()
	return m.last
}

func memInfo() (totalKB, availableKB int) {
	b, _ := os.ReadFile("/proc/meminfo")
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		v, _ := strconv.Atoi(f[1])
		switch f[0] {
		case "MemTotal:":
			totalKB = v
		case "MemAvailable:":
			availableKB = v
		}
	}
	return totalKB, availableKB
}

// localNow is the user's local time. The printer's clock runs on UTC, so the web page tells it
// the difference. ok is false while the clock or the difference is unknown.
func (s *OpenS1Server) localNow() (t time.Time, ok bool) {
	c := s.settings.Get()
	t = time.Now()
	return t.UTC().Add(time.Duration(c.UTCOffsetMin) * time.Minute), c.UTCOffsetKnown && t.Year() >= 2025
}

// refuseDuringPrint stops anything that would kill a running print unless the caller repeats
// the request with force=1. A crashed motion system does not count as printing.
func (s *OpenS1Server) refuseDuringPrint(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("force") == "1" {
		return false
	}
	if why := s.printAtRisk(); why != "" {
		s.writeJSON(w, http.StatusConflict, map[string]any{
			"print_active": true,
			"error":        map[string]any{"code": http.StatusConflict, "message": "This would stop the print: " + why + "."},
		})
		return true
	}
	return false
}

func (s *OpenS1Server) printAtRisk() string {
	switch st := strings.ToLower(toString(s.klipper.GetInfo()["state"])); st {
	case "shutdown", "error", "disconnected":
		return ""
	}
	return s.busyReason()
}

// buildWPAConfig writes the network the way wpa_supplicant reads it: the name in hex, so any
// character works, and the password as it is, because quotes are not escaped in that file. A
// hidden network answers only when it is called by its name.
func buildWPAConfig(ssid, password string, hidden bool) (string, error) {
	if ssid == "" || len(ssid) > 32 {
		return "", errors.New("the network name must have 1 to 32 characters")
	}
	cfg := "ctrl_interface=/var/run/wpa_supplicant\nupdate_config=1\n\nnetwork={\n\tssid=" + hex.EncodeToString([]byte(ssid)) + "\n"
	if hidden {
		cfg += "\tscan_ssid=1\n"
	}
	switch _, hexErr := hex.DecodeString(password); {
	case password == "":
		cfg += "\tkey_mgmt=NONE\n"
	case len(password) == 64 && hexErr == nil:
		cfg += "\tpsk=" + password + "\n\tkey_mgmt=WPA-PSK\n"
	case len(password) >= 8 && len(password) <= 63 && !strings.ContainsFunc(password, func(r rune) bool { return r < 32 || r > 126 }):
		cfg += "\tpsk=\"" + password + "\"\n\tkey_mgmt=WPA-PSK\n"
	default:
		return "", errors.New("a Wi-Fi password has 8 to 63 letters, digits or signs")
	}
	return cfg + "}\n", nil
}

// switchWifi tries a new network and goes back to the old one if it does not connect. A typing
// mistake would otherwise cut the printer off until someone comes with a USB stick.
//
// While the new network is tried, the one from before waits in a file next to it. Before 1.1.13
// it was only in memory: a power cut during the try left the printer with a network it had never
// reached, and a power cut during the write with none at all.
//
// online says whether the new network is there. An error from it ends the try before its time.
func switchWifi(path, cfg string, reconnect func(), online func() (bool, error), wait time.Duration) error {
	old, readErr := os.ReadFile(path)
	had := readErr == nil && len(old) > 0
	if had {
		if err := writeSynced(path+wifiKept, old, 0600); err != nil {
			return err
		}
	}
	if err := replaceFile(path, []byte(cfg), 0600); err != nil {
		_ = os.Remove(path + wifiKept)
		return err
	}
	reconnect()
	why := errors.New("it did not answer. It may be too far away, or the name or the password is wrong")
	for end := time.Now().Add(wait); time.Now().Before(end); time.Sleep(wait / 30) {
		ok, err := online()
		if ok {
			_ = os.Remove(path + wifiKept)
			return nil
		}
		if err != nil {
			why = err
			break
		}
	}
	if !had {
		return &wifiFailure{why: why}
	}
	if err := replaceFile(path, old, 0600); err != nil {
		return err
	}
	_ = os.Remove(path + wifiKept)
	reconnect()
	return &wifiFailure{why: why, back: true}
}

// wifiFailure is a network that could not be joined.
type wifiFailure struct {
	why  error
	back bool // the printer went back to the network from before
}

func (f *wifiFailure) Error() string {
	if f.back {
		return f.why.Error() + ". The printer went back to the network from before"
	}
	return f.why.Error()
}

const wifiKept = ".before" // the network from before a change, while the new one is tried

// replaceFile puts new content in a file in one step: after a power cut it holds the old content
// or the new, never half of either.
func replaceFile(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := writeSynced(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// restoreWifi is for the start of the printer: a change of network that was never finished,
// because the power went or the printer was switched off while it tried, is taken back.
func restoreWifi(path string) bool {
	old, err := os.ReadFile(path + wifiKept)
	if err != nil {
		return false
	}
	if len(old) > 0 {
		if err := replaceFile(path, old, 0600); err != nil {
			return false
		}
	}
	_ = os.Remove(path + wifiKept)
	return true
}

// changeWifi tries a network in the background, one at a time. A second change that began while
// the first was still being tried took the network of the first for the one to go back to. A
// double click on the button with a wrong password left the printer on a network it had never
// reached, with nothing to go back to.
func (s *OpenS1Server) changeWifi(path, cfg, ssid string, reconnect func(), online func() (bool, error), wait time.Duration) error {
	if !s.wifiBusy.CompareAndSwap(false, true) {
		return errors.New("another network is still being tried. Wait for the message about it")
	}
	s.wifi.mu.Lock()
	s.wifi.trying, s.wifi.since, s.wifi.failed = ssid, time.Now(), ""
	s.wifi.mu.Unlock()
	go func() {
		defer s.wifiBusy.Store(false)
		err := switchWifi(path, cfg, reconnect, online, wait)
		s.wifi.mu.Lock()
		s.wifi.trying = ""
		if err != nil {
			s.wifi.failed = err.Error()
		} else {
			s.wifi.current = ssid
		}
		s.wifi.mu.Unlock()
		if err != nil {
			log.Printf("[wifi] %s: %v", ssid, err)
			s.notices.add(Notice{Title: "Wi-Fi did not connect", Text: "The printer could not join " + ssid + ": " + err.Error() + "."})
			return
		}
		s.notices.add(Notice{Title: "Wi-Fi connected", Text: fmt.Sprintf("The printer is on %s now. Its address is %s.", ssid, wifiAddress()), OK: true})
	}()
	return nil
}

// checkPrinterConfig refuses a printer.cfg that cannot be a complete one, for example after a
// failed load or a stray "select all, delete" in the editor.
func checkPrinterConfig(old, new string) error {
	for _, sec := range []string{"[printer]", "[mcu]", "[extruder]", "[heater_bed]", "[stepper_x]", "[stepper_y]", "[stepper_z]", "[virtual_sdcard]"} {
		if strings.Contains(old, sec) && !strings.Contains(new, sec) {
			return fmt.Errorf("the section %s is missing, so the printer would not start. Nothing was saved", sec)
		}
	}
	return nil
}

func (s *OpenS1Server) registerHostRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/storage", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, s.storage())
	})
	mux.HandleFunc("/opens1/storage/clear-previews", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		s.preview.Clear()
		s.writeJSON(w, http.StatusOK, s.storage())
	})
	// The browser's clock and time zone: the printer has neither a battery nor internet time.
	mux.HandleFunc("/opens1/time", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Unix   int64 `json:"unix"`
				Offset *int  `json:"offset"` // minutes east of UTC
			}
			if json.NewDecoder(r.Body).Decode(&body) == nil {
				if diff := time.Now().Unix() - body.Unix; body.Unix > 1700000000 && runtime.GOOS == "linux" && (diff < -60 || diff > 60) {
					_ = exec.Command("date", "-s", fmt.Sprintf("@%d", body.Unix)).Run()
				}
				if c := s.settings.Get(); body.Offset != nil && *body.Offset >= -14*60 && *body.Offset <= 14*60 && (!c.UTCOffsetKnown || c.UTCOffsetMin != *body.Offset) {
					s.settings.Update(func(c *OpenS1Settings) { c.UTCOffsetMin, c.UTCOffsetKnown = *body.Offset, true })
				}
			}
		}
		local, ok := s.localNow()
		s.writeJSON(w, http.StatusOK, map[string]any{"unix": time.Now().Unix(), "iso": time.Now().Format(time.RFC3339), "local": local.Format("15:04"), "local_known": ok})
	})
}
