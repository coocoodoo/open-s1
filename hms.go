package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// OpenS1 HMS (Health Management System) & Maintenance Tracker
// Decodes live Klipper/ACE/Thermal/CV/Calibration telemetry into plain-English alerts
// with 1-tap fix actions, plus persistent print-hour & maintenance interval tracking.

type MaintenanceItem struct {
	ID               string  `json:"id"`
	Name             string  `json:"name"`
	IntervalHours    float64 `json:"interval_hours"`
	LastServiceHours float64 `json:"last_service_hours"`
	RemainingHours   float64 `json:"remaining_hours"`
	PercentUsed      float64 `json:"percent_used"`
	Due              bool    `json:"due"`
}

type PrinterLifetimeStats struct {
	TotalPrintHours  float64            `json:"total_print_hours"`
	NozzleHours      float64            `json:"nozzle_hours"`
	PrintsCompleted  int                `json:"prints_completed"`
	PrintsCanceled   int                `json:"prints_canceled"`
	FilamentMeters   float64            `json:"filament_meters"`
	LastServiceHours map[string]float64 `json:"last_service_hours"`
	UpdatedAt        string             `json:"updated_at"`
}

type HMSAlert struct {
	Code        string `json:"code"`
	Severity    string `json:"severity"` // "critical", "warning", "info"
	Title       string `json:"title"`
	Description string `json:"description"`
	FixLabel    string `json:"fix_label,omitempty"`
	FixAction   string `json:"fix_action,omitempty"`
}

var defaultMaintenanceSchedule = []struct {
	ID       string
	Name     string
	Interval float64
}{
	{"xy_rods_clean", "Clean & Wipe CoreXY Rods", 100},
	{"leadscrew_grease", "Lubricate Z Leadscrews", 150},
	{"belt_tension", "Inspect XY Belt Tension", 250},
	{"carbon_filter", "Replace Activated Carbon Air Filter", 300},
	{"nozzle_wear", "Inspect Hardened Nozzle Wear", 500},
}

type HMSService struct {
	srv  *OpenS1Server
	path string

	mu            sync.RWMutex
	stats         PrinterLifetimeStats
	lastState     string
	seen          bool // a status has been processed since the start
	jobOpen       bool // a job started and its result is not counted yet
	lastFilamentM float64
	lastSave      time.Time
}

func NewHMSService(srv *OpenS1Server, otaDir string) *HMSService {
	h := &HMSService{
		srv:  srv,
		path: filepath.Join(otaDir, "stats.json"),
		stats: PrinterLifetimeStats{
			LastServiceHours: map[string]float64{},
		},
	}
	if b, err := os.ReadFile(h.path); err == nil {
		var loaded PrinterLifetimeStats
		if json.Unmarshal(b, &loaded) == nil {
			if loaded.LastServiceHours == nil {
				loaded.LastServiceHours = map[string]float64{}
			}
			h.stats = loaded
		}
	}
	return h
}

func (h *HMSService) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				h.save()
				return
			case <-ticker.C:
				h.tick(5.0)
			}
		}
	}()
}

func (h *HMSService) tick(dtSec float64) {
	st := h.srv.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	curState := strings.ToLower(toString(ps["state"]))
	filMM := toFloat(ps["filament_used"])
	filM := filMM / 1000.0

	dirty := false
	h.mu.Lock()
	if curState == "printing" {
		h.jobOpen = true
		dh := dtSec / 3600.0
		h.stats.TotalPrintHours += dh
		h.stats.NozzleHours += dh
		if !h.seen {
			h.lastFilamentM = filM // started in the middle of a print: that much is counted already
		}
		if filM > h.lastFilamentM && filM-h.lastFilamentM < 50 {
			h.stats.FilamentMeters += (filM - h.lastFilamentM)
		}
		h.lastFilamentM = filM
		dirty = true
	} else {
		// Paused prints are usually cancelled from the paused state, so remember the open job
		// instead of looking only at the previous state.
		if h.jobOpen {
			switch curState {
			case "complete":
				h.stats.PrintsCompleted++
				h.jobOpen, dirty = false, true
			case "cancelled", "error", "standby":
				h.stats.PrintsCanceled++
				h.jobOpen, dirty = false, true
			}
		}
		if curState != "paused" {
			h.lastFilamentM = 0
		}
	}
	h.lastState = curState
	h.seen = h.seen || len(ps) > 0
	needSave := dirty && (time.Since(h.lastSave) > 60*time.Second || curState != "printing")
	h.mu.Unlock()

	if needSave {
		h.save()
	}
}

func (h *HMSService) save() {
	h.mu.Lock()
	h.stats.UpdatedAt = time.Now().Format(time.RFC3339)
	snap := h.stats
	snap.LastServiceHours = maps.Clone(h.stats.LastServiceHours)
	h.lastSave = time.Now()
	h.mu.Unlock()

	_ = os.MkdirAll(filepath.Dir(h.path), 0755)
	if b, err := json.MarshalIndent(snap, "", "  "); err == nil {
		_ = writeFileAtomic(h.path, b)
	}
}

func (h *HMSService) MarkServiced(itemID string) {
	h.mu.Lock()
	if itemID == "nozzle_wear" {
		h.stats.NozzleHours = 0
	}
	h.stats.LastServiceHours[itemID] = h.stats.TotalPrintHours
	h.mu.Unlock()
	h.save()
}

func (h *HMSService) buildMaintenance() []MaintenanceItem {
	h.mu.RLock()
	totalH := h.stats.TotalPrintHours
	nozzleH := h.stats.NozzleHours
	lastMap := maps.Clone(h.stats.LastServiceHours) // MarkServiced writes to it from another goroutine
	h.mu.RUnlock()

	items := make([]MaintenanceItem, 0, len(defaultMaintenanceSchedule))
	for _, s := range defaultMaintenanceSchedule {
		last := lastMap[s.ID]
		elapsed := totalH - last
		if s.ID == "nozzle_wear" {
			elapsed = nozzleH
		}
		if elapsed < 0 {
			elapsed = 0
		}
		rem := math.Max(0, s.Interval-elapsed)
		pct := math.Min(100, (elapsed/s.Interval)*100)
		items = append(items, MaintenanceItem{
			ID:               s.ID,
			Name:             s.Name,
			IntervalHours:    s.Interval,
			LastServiceHours: math.Round(last*10) / 10,
			RemainingHours:   math.Round(rem*10) / 10,
			PercentUsed:      math.Round(pct*10) / 10,
			Due:              elapsed >= s.Interval,
		})
	}
	return items
}

func (h *HMSService) Evaluate() map[string]any {
	alerts := []HMSAlert{}
	info := h.srv.klipper.GetInfo()
	st := h.srv.klipper.GetStatusSnapshot()
	cal := h.srv.GetCalibrationInfo()
	maint := h.buildMaintenance()

	// 1. Klipper / MCU health
	kState := strings.ToLower(toString(info["state"]))
	if !h.srv.klipper.IsConnected() || kState == "shutdown" || kState == "error" {
		alerts = append(alerts, HMSAlert{
			Code:        "HMS-0001",
			Severity:    "critical",
			Title:       "Motion Controller Disconnected / Shutdown",
			Description: nonEmpty(toString(info["state_message"]), "gklib MCU is not ready."),
			FixLabel:    "Firmware Restart",
			FixAction:   "firmware_restart",
		})
	}

	// 1b. The last print did not start
	if prep := h.srv.prep.snapshot(); prep["error"] != "" {
		alerts = append(alerts, HMSAlert{
			Code:        "HMS-0201",
			Severity:    "warning",
			Title:       "Print did not start: " + toString(prep["last_file"]),
			Description: toString(prep["error"]),
			FixLabel:    "Dismiss",
			FixAction:   "dismiss_print_error",
		})
	}

	// 2. Local CV Spaghetti / Print Failure alert
	if h.srv.vision != nil {
		vs := h.srv.vision.GetSpaghettiStatus()
		if alertOn, _ := vs["alert_active"].(bool); alertOn {
			alerts = append(alerts, HMSAlert{
				Code:        "HMS-0101",
				Severity:    "critical",
				Title:       "Possible Spaghetti / Print Detachment",
				Description: toString(vs["alert_message"]),
				FixLabel:    "Pause Print",
				FixAction:   "pause_print",
			})
		}
	}

	// 3. Bed Mesh health (missing or high warp > 0.60mm)
	if bm, ok := st["bed_mesh"].(map[string]any); ok {
		var pts [][]any
		if pm, ok := bm["probed_matrix"].([]any); ok && len(pm) > 0 {
			for _, row := range pm {
				if r, ok := row.([]any); ok {
					pts = append(pts, r)
				}
			}
		} else if profs, ok := bm["profiles"].(map[string]any); ok {
			if def, ok := profs["default"].(map[string]any); ok {
				if pm, ok := def["points"].([]any); ok {
					for _, row := range pm {
						if r, ok := row.([]any); ok {
							pts = append(pts, r)
						}
					}
				}
			}
		}
		if len(pts) == 0 {
			alerts = append(alerts, HMSAlert{
				Code:        "HMS-0401",
				Severity:    "warning",
				Title:       "No Active Bed Mesh Loaded",
				Description: "Run Auto Bed Leveling so the first layer compensates for bed tilt.",
				FixLabel:    "Run 7x7 Level",
				FixAction:   "level_7x7",
			})
		} else {
			mn, mx := 999.0, -999.0
			for _, r := range pts {
				for _, v := range r {
					fv := toFloat(v)
					if fv < mn {
						mn = fv
					}
					if fv > mx {
						mx = fv
					}
				}
			}
			if mx-mn > 0.65 {
				alerts = append(alerts, HMSAlert{
					Code:        "HMS-0402",
					Severity:    "warning",
					Title:       fmt.Sprintf("High Bed Mesh Variance (%.2f mm)", mx-mn),
					Description: "Check magnetic build plate seating and run a fresh 7x7 high-resolution mesh.",
					FixLabel:    "Run 7x7 Level",
					FixAction:   "level_7x7",
				})
			}
		}
	}

	// 4. 0.6mm Hardened Nozzle PA tuning advisory
	if needsFix, _ := cal["needs_06mm_pa_fix"].(bool); needsFix {
		alerts = append(alerts, HMSAlert{
			Code:        "HMS-0501",
			Severity:    "info",
			Title:       "0.6 mm Nozzle PA Optimization Available",
			Description: "printer.cfg still uses 0.4 mm pa_min_nozzled_comp (0.01). Setting 0.005 improves 0.6 mm corner sharpness.",
			FixLabel:    "Apply 0.6mm Fix",
			FixAction:   "fix_06mm_pa",
		})
	}

	// 5. Factory default 60 Hz Input Shaper advisory
	if toString(cal["shaper_freq_x"]) == "60.0" && toString(cal["shaper_freq_y"]) == "60.0" {
		alerts = append(alerts, HMSAlert{
			Code:        "HMS-0601",
			Severity:    "info",
			Title:       "Input Shaper on Factory Default (60 Hz)",
			Description: "Run the built-in lis2dw12 accelerometer sweep to eliminate high-speed ghosting on your frame.",
			FixLabel:    "Run Shaper Sweep",
			FixAction:   "input_shaper",
		})
	}

	// 5b. Storage nearly full
	for _, d := range []struct{ dir, name string }{{h.srv.gcodeDir, "print files"}, {filepath.Dir(h.path), "settings and timelapses"}} {
		if _, free, ok := diskUsage(d.dir); ok && free < lowStorage {
			alerts = append(alerts, HMSAlert{
				Code:        "HMS-0801",
				Severity:    "warning",
				Title:       fmt.Sprintf("Only %s left for %s", sizeText(free), d.name),
				Description: "Delete files or timelapses you no longer need. New ones are refused when the space runs out.",
			})
			break
		}
	}

	// 6. Maintenance due alerts
	for _, m := range maint {
		if m.Due {
			alerts = append(alerts, HMSAlert{
				Code:        "HMS-0700",
				Severity:    "warning",
				Title:       "Maintenance Due: " + m.Name,
				Description: fmt.Sprintf("Service interval of %.0f print hours reached.", m.IntervalHours),
				FixLabel:    "Mark Done",
				FixAction:   "service:" + m.ID,
			})
		}
	}

	// Compute overall health score (100 - 30*critical - 12*warning - 3*info)
	score := 100
	for _, a := range alerts {
		switch a.Severity {
		case "critical":
			score -= 30
		case "warning":
			score -= 12
		case "info":
			score -= 3
		}
	}
	if score < 10 {
		score = 10
	}

	h.mu.RLock()
	statsCopy := h.stats
	statsCopy.LastServiceHours = maps.Clone(h.stats.LastServiceHours)
	h.mu.RUnlock()
	statsCopy.TotalPrintHours = math.Round(statsCopy.TotalPrintHours*100) / 100
	statsCopy.NozzleHours = math.Round(statsCopy.NozzleHours*100) / 100
	statsCopy.FilamentMeters = math.Round(statsCopy.FilamentMeters*10) / 10

	return map[string]any{
		"health_score": score,
		"status":       map[bool]string{true: "Healthy", false: "Attention Needed"}[score >= 85],
		"alerts":       alerts,
		"stats":        statsCopy,
		"maintenance":  maint,
	}
}

func (s *OpenS1Server) registerHMSRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/hms", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, s.hms.Evaluate())
	})

	mux.HandleFunc("/opens1/hms/service", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Item string `json:"item"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Item == "" {
			s.writeError(w, http.StatusBadRequest, "item id required")
			return
		}
		s.hms.MarkServiced(body.Item)
		s.writeJSON(w, http.StatusOK, s.hms.Evaluate())
	})

	mux.HandleFunc("/opens1/hms/fix", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Action string `json:"action"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Action == "" {
			s.writeError(w, http.StatusBadRequest, "action required")
			return
		}
		if strings.HasPrefix(body.Action, "service:") {
			s.hms.MarkServiced(strings.TrimPrefix(body.Action, "service:"))
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Maintenance marked complete"})
			return
		}
		switch body.Action {
		case "level_7x7", "input_shaper", "fix_06mm_pa":
			if !s.requireIdle(w) {
				return
			}
		}
		switch body.Action {
		case "dismiss_print_error":
			s.prep.clearError()
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Dismissed"})
		case "firmware_restart":
			if s.refuseDuringPrint(w, r) {
				return
			}
			_, _ = s.klipper.Call("gcode/firmware_restart", nil, 5*time.Second)
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Firmware restart triggered"})
		case "pause_print":
			_ = s.klipper.RunGcode("PAUSE")
			if s.vision != nil {
				s.vision.ResetSpaghetti()
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Print paused & alert acknowledged"})
		case "level_7x7":
			sz := 7
			if s.settings != nil && s.settings.Get().MeshGridSize >= 7 {
				sz = s.settings.Get().MeshGridSize
			}
			cmd, _, norm := BuildGridMeshGcode(sz)
			_ = ApplyMeshGridToConfig(s.printerCfg, norm)
			go func() { _ = s.klipper.RunGcode("G28\n" + cmd + "\nSAVE_CONFIG") }()
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": fmt.Sprintf("%dx%d (%d pts) Bed Leveling started", norm, norm, norm*norm)})
		case "fix_06mm_pa":
			_, err := Apply06mmNozzlePAFix(s.printerCfg)
			if err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			_ = s.klipper.RunGcode("SET_PRESSURE_ADVANCE ADVANCE=0.015 SMOOTH_TIME=0.04")
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "0.6 mm nozzle PA compensation updated to 0.005"})
		case "input_shaper":
			go func() { _ = s.klipper.RunGcode("G28\nSHAPER_CALIBRATE\nSAVE_CONFIG") }()
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Input Shaper accelerometer sweep started"})
		default:
			s.writeError(w, http.StatusBadRequest, "unknown HMS fix action")
		}
	})
}
