package main

import (
	"encoding/json"
	"fmt"
	"net"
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

var blockedCloudDaemons = []string{"gkapi", "gkcam", "logmain", "K3SysUi"}

// The printer's own address is asked for with every name query on the network, and a home network
// is full of those; for every picture of the screen and every answer to a page too. Looking it up
// means asking the system about all its network parts, so the answer is kept for a moment.
var localIP struct {
	mu sync.Mutex
	at time.Time
	ip string
}

var lookupLocalIP = findLocalIP // replaced in tests

func getLocalIP() string {
	localIP.mu.Lock()
	defer localIP.mu.Unlock()
	keep := 3 * time.Second
	if localIP.ip == "" {
		keep = time.Second // not on the network yet: look again soon
	}
	if localIP.at.IsZero() || time.Since(localIP.at) >= keep {
		localIP.ip, localIP.at = lookupLocalIP(), time.Now()
	}
	return localIP.ip
}

func findLocalIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	var fallback string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil {
				ip := ipnet.IP.String()
				if strings.HasPrefix(iface.Name, "wlan") || strings.HasPrefix(iface.Name, "eth") {
					return ip
				}
				if fallback == "" {
					fallback = ip
				}
			}
		}
	}
	return fallback
}

func scheduleSystemCommand(name string, args ...string) {
	if runtime.GOOS != "linux" {
		return
	}
	go func() {
		time.Sleep(800 * time.Millisecond)
		_ = exec.Command(name, args...).Run()
	}()
}

func (s *OpenS1Server) buildSystemInfo() map[string]any {
	host, _ := os.Hostname()
	return map[string]any{
		"system_info": map[string]any{
			"cpu_info": map[string]any{
				"cpu_count":    runtime.NumCPU(),
				"bits":         "32bit",
				"processor":    "ARMv7 (Rockchip RV1106)",
				"architecture": runtime.GOARCH,
			},
			"distribution": map[string]any{
				"name":     "OpenS1 Local Firmware",
				"id":       "opens1",
				"version":  OpenS1Version,
				"codename": "zero-cloud",
			},
			"network": map[string]any{
				"local_ip": getLocalIP(),
				"hostname": host,
			},
			"available_services": []string{"gklib", "opens1-daemon"},
		},
	}
}

func (s *OpenS1Server) buildProcStats() map[string]any {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	cpu := s.cpu.percent()
	total, available := memInfo()
	return map[string]any{
		"moonraker_stats": []map[string]any{
			{
				"time":      float64(time.Now().Unix()),
				"cpu_usage": cpu,
				"memory":    mem.Sys / 1024,
				"mem_units": "kB",
			},
		},
		"system_uptime": time.Since(s.startedAt).Seconds(),
		"system_cpu_usage": map[string]any{
			"cpu": cpu,
		},
		"system_memory":         map[string]any{"total": total, "available": available, "used": total - available},
		"websocket_connections": s.ws.count(),
	}
}

// chosenConnections names what the user switched on that talks to something else than a browser or
// a slicer. The audit counts connections at one moment; these come and go in between.
func (s *OpenS1Server) chosenConnections() []string {
	list := []string{}
	if s.settings != nil && updateMode(s.settings.Get().UpdateMode) != updatesOff {
		list = append(list, "a daily look for updates on GitHub")
	}
	if s.notify != nil && s.notify.config().Enabled {
		list = append(list, "messages to your own server")
	}
	if s.outside != nil {
		if c := s.outside.config(); c.On {
			list = append(list, "the way from outside, through "+nonEmpty(c.Server, outsidePublic))
		}
	}
	return list
}

func (s *OpenS1Server) buildPrivacyAudit() map[string]any {
	runningCloud := []string{}
	hostsSinkholed := false
	externalSockets := []string{}

	if runtime.GOOS == "linux" {
		// Audit /proc for any stock cloud binaries
		if entries, err := os.ReadDir("/proc"); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				if _, err := strconv.Atoi(e.Name()); err != nil {
					continue
				}
				commBytes, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
				if err != nil {
					continue
				}
				comm := strings.TrimSpace(string(commBytes))
				for _, bad := range blockedCloudDaemons {
					if comm == bad {
						runningCloud = append(runningCloud, comm)
					}
				}
			}
		}

		// Verify /etc/hosts sinkhole
		if hb, err := os.ReadFile("/etc/hosts"); err == nil {
			if strings.Contains(string(hb), "anycubic.com") && strings.Contains(string(hb), "0.0.0.0") {
				hostsSinkholed = true
			}
		}

		// Audit active non-LAN TCP connections from /proc/net/tcp
		if tb, err := os.ReadFile("/proc/net/tcp"); err == nil {
			for i, line := range strings.Split(string(tb), "\n") {
				if i == 0 || strings.TrimSpace(line) == "" {
					continue
				}
				fields := strings.Fields(line)
				if len(fields) < 4 || fields[3] != "01" { // 01 = ESTABLISHED
					continue
				}
				rem := fields[2]
				parts := strings.Split(rem, ":")
				if len(parts) != 2 || len(parts[0]) != 8 {
					continue
				}
				v, err := strconv.ParseUint(parts[0], 16, 32)
				if err != nil {
					continue
				}
				ip := net.IPv4(byte(v&0xFF), byte((v>>8)&0xFF), byte((v>>16)&0xFF), byte((v>>24)&0xFF))
				port, _ := strconv.ParseUint(parts[1], 16, 16)
				if !ip.IsLoopback() && !ip.IsPrivate() {
					externalSockets = append(externalSockets, fmt.Sprintf("%s:%d", ip.String(), port))
				}
			}
		}
	}

	return map[string]any{
		"firmware":                 "OpenS1 " + OpenS1Version,
		"cloud_daemons_removed":    blockedCloudDaemons,
		"running_cloud_daemons":    runningCloud,
		"hosts_sinkhole_active":    hostsSinkholed,
		"external_tcp_connections": externalSockets,
		"switched_on_by_you":       s.chosenConnections(),
		"zero_cloud_verified":      len(runningCloud) == 0 && len(externalSockets) == 0,
		"local_ip":                 getLocalIP(),
		"camera":                   s.camera.Status(),
		"stock_backup_available":   fileExists("/userdata/opens1/stock_backup/start.sh"),
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func (s *OpenS1Server) registerOpenS1Routes(mux *http.ServeMux) {
	// Unified dashboard state endpoint (single fast call for Web UI)
	mux.HandleFunc("/opens1/state", func(w http.ResponseWriter, r *http.Request) {
		var visionState any
		if s.vision != nil {
			visionState = s.vision.GetSpaghettiStatus()
		}
		var hmsState any
		if s.hms != nil {
			hmsState = s.hms.Evaluate()
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"version":    OpenS1Version,
			"theme":      GetThemeMode(),
			"connected":  s.klipper.IsConnected(),
			"ip":         getLocalIP(),
			"led":        GetChamberLED(),
			"info":       s.buildPrinterInfo(),
			"status":     s.klipper.GetStatusSnapshot(),
			"temps":      s.klipper.GetTempStore(),
			"ace":        s.klipper.GetACEInfo(),
			"camera":     s.camera.Status(),
			"settings":   s.settings.Get(),
			"vision":     visionState,
			"hms":        hmsState,
			"prep":       s.prep.snapshot(),
			"job":        s.jobStatus(),
			"flow_test":  s.flowTest(),
			"layer_test": s.layerTest(),
			"ghost_test": s.ghostTest(),
			"notice":     s.notices.next(false),
			"resume":     s.resumeInfo(),
			"resuming":   s.resuming(),
			"spools":     s.spools.all(),
			"queue":      s.queueBrief(),
			"guide":      s.guide.on(),
			"door":       s.outside.config().On,
			"storage":    getDiskUsage(s.gcodeDir),
			"z_trim":     map[string]any{"saved": s.settings.Get().FirstLayerTrim, "unsaved": s.liveTrim()},
		})
	})

	// Shared Dark / Light theme persistence (synced across Touch OS & Web UI)
	mux.HandleFunc("/opens1/theme", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var body struct {
				Theme string `json:"theme"`
			}
			if json.NewDecoder(r.Body).Decode(&body) == nil && (body.Theme == "dark" || body.Theme == "light") {
				SetThemeMode(body.Theme)
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"theme": GetThemeMode()})
	})

	mux.HandleFunc("/opens1/privacy", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, s.buildPrivacyAudit())
	})

	// Chamber LED (GPIO 117)
	mux.HandleFunc("/opens1/led", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.writeJSON(w, http.StatusOK, map[string]any{"on": GetChamberLED()})
			return
		}
		var body struct {
			On bool `json:"on"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if err := s.SetLight(body.On); err != nil {
			s.writeError(w, http.StatusInternalServerError, "light: "+err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"on": body.On})
	})

	// Buzzer test
	mux.HandleFunc("/opens1/beep", func(w http.ResponseWriter, r *http.Request) {
		TriggerBuzzer(150)
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// ACE Pro Filament Hub controls (verified gklib RPC params: id, temp, duration, fan_speed)
	mux.HandleFunc("/opens1/ace", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, s.klipper.GetACEInfo())
	})
	mux.HandleFunc("/opens1/ace/dry", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Action   string `json:"action"` // "start" or "stop"
			ID       int    `json:"id"`
			Temp     int    `json:"temp"`
			Duration int    `json:"duration"`
			FanSpeed int    `json:"fan_speed"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Action == "stop" {
			raw, err := s.klipper.StopACEDrying(body.ID)
			if err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": json.RawMessage(raw)})
			return
		}
		raw, err := s.klipper.StartACEDrying(body.ID, body.Temp, body.Duration, body.FanSpeed)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": json.RawMessage(raw)})
	})
	mux.HandleFunc("/opens1/ace/slot", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Action string `json:"action"` // "feed", "unwind", "unwind_all", "switch"
			ID     int    `json:"id"`
			Index  int    `json:"index"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if !s.requireFilamentAccess(w) {
			return
		}
		action := map[string]string{"unwind": "unload", "unwind_all": "unload_all"}[body.Action]
		started, err := s.filamentCommand(nonEmpty(action, "load"), body.ID*4+body.Index)
		if err != nil {
			s.writeError(w, http.StatusConflict, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": started})
	})

	// printer.cfg viewer & safe editor
	mux.HandleFunc("/opens1/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			data, err := os.ReadFile(s.printerCfg)
			if err != nil {
				s.writeError(w, http.StatusNotFound, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"path":    s.printerCfg,
				"content": string(data),
			})
			return
		}
		if r.Method == http.MethodPost {
			var body struct {
				Content string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Content) == "" {
				s.writeError(w, http.StatusBadRequest, "empty config content")
				return
			}
			// Always save automatic backup before writing
			if old, err := os.ReadFile(s.printerCfg); err == nil {
				if err := checkPrinterConfig(string(old), body.Content); err != nil {
					s.writeError(w, http.StatusBadRequest, err.Error())
					return
				}
				_ = os.WriteFile(s.printerCfg+".opens1.bak", old, 0644)
			}
			if err := writeFileAtomic(s.printerCfg, []byte(body.Content)); err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "backup": s.printerCfg + ".opens1.bak"})
			return
		}
		s.writeError(w, http.StatusMethodNotAllowed, "GET or POST required")
	})

	// Local Wi-Fi scanner & connector (wpa_cli)
	mux.HandleFunc("/opens1/wifi/status", func(w http.ResponseWriter, r *http.Request) {
		out := ""
		if runtime.GOOS == "linux" {
			b, _ := exec.Command("wpa_cli", "-i", "wlan0", "status").CombinedOutput()
			out = string(b)
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ip":     getLocalIP(),
			"status": out,
		})
	})
	mux.HandleFunc("/opens1/wifi/scan", func(w http.ResponseWriter, r *http.Request) {
		networks := []string{}
		if wifiSys != nil {
			if err := s.scanWifi(nil); err != nil {
				s.writeError(w, http.StatusServiceUnavailable, err.Error())
				return
			}
			for _, n := range s.wifi.view().Nets {
				networks = append(networks, n.Name)
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"networks": networks})
	})
	mux.HandleFunc("/opens1/wifi/connect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			SSID     string `json:"ssid"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.SSID == "" {
			s.writeError(w, http.StatusBadRequest, "ssid required")
			return
		}
		if err := s.connectWifi(body.SSID, body.Password); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// 1-click safe rollback to stock firmware
	mux.HandleFunc("/opens1/restore-stock", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if s.refuseDuringPrint(w, r) {
			return
		}
		if !fileExists("/userdata/opens1/restore_stock.sh") {
			s.writeError(w, http.StatusNotFound, "stock restore script not found")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Restoring stock startup scripts and rebooting..."})
		scheduleSystemCommand("sh", "/userdata/opens1/restore_stock.sh")
	})

	// mDNS / Bonjour live status & diagnostics
	mux.HandleFunc("/opens1/mdns", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, getMDNSStatus())
	})

	// Local V4L2 MJPEG camera endpoint (Moonraker/OrcaSlicer standard path)
	mux.HandleFunc("/webcam/", s.camera.HandleHTTP)
	mux.HandleFunc("/webcam", s.camera.HandleHTTP)
}
