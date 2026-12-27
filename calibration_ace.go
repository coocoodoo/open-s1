package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Auto Calibration Suite + Speed Presets + Smart ACE Pro-Mode for OpenS1 v4.1

var (
	reCfgKeyVal = regexp.MustCompile(`(?m)^\s*([a-zA-Z0-9_]+)\s*[:=]\s*([^#\r\n]+)`)
)

func parseSectionValues(cfgText, sectionName string) map[string]string {
	out := map[string]string{}
	target := "[" + strings.ToLower(strings.TrimSpace(sectionName)) + "]"
	inSec := false
	for _, raw := range strings.Split(cfgText, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			// Handle inline comments like "[pause_resume] #..."
			if idx := strings.Index(line, "]"); idx > 0 {
				hdr := strings.ToLower(strings.TrimSpace(line[:idx+1]))
				inSec = (hdr == target)
			} else {
				inSec = false
			}
			continue
		}
		if !inSec {
			continue
		}
		if idx := strings.IndexAny(line, ":="); idx > 0 {
			k := strings.ToLower(strings.TrimSpace(line[:idx]))
			v := line[idx+1:]
			if ci := strings.Index(v, "#"); ci >= 0 {
				v = v[:ci]
			}
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

func (s *OpenS1Server) GetCalibrationInfo() map[string]any {
	cfgBytes, _ := os.ReadFile(s.printerCfg)
	cfgText := string(cfgBytes)

	shaper := parseSectionValues(cfgText, "input_shaper")
	flow := parseSectionValues(cfgText, "flow_calibration")
	extCfg := parseSectionValues(cfgText, "extruder")
	bedCfg := parseSectionValues(cfgText, "heater_bed")
	hubCfg := parseSectionValues(cfgText, "filament_hub")

	st := s.klipper.GetStatusSnapshot()
	extLive, _ := st["extruder"].(map[string]any)

	nozzleDia := toFloat(extLive["Nozzle_diameter"])
	if nozzleDia <= 0 {
		nozzleDia, _ = strconv.ParseFloat(extCfg["nozzle_diameter"], 64)
	}
	nozzleMat := toString(extLive["Nozzle_material"])
	if nozzleMat == "" {
		nozzleMat = "standard"
	}
	paLive := toFloat(extLive["pressure_advance"])
	smoothLive := toFloat(extLive["smooth_time"])
	paComp, _ := strconv.ParseFloat(flow["pa_min_nozzled_comp"], 64)
	needs06Fix := nozzleDia >= 0.55 && paComp >= 0.009

	flushMult := s.settings.Get().AceFlushMultiplier
	if v, err := strconv.ParseFloat(hubCfg["flush_multiplier"], 64); err == nil && v > 0 {
		if flushMult == 0 {
			flushMult = v
		}
	}

	mode, _ := speedMode(s.klipper.GetStatusSnapshot())
	return map[string]any{
		"shaper_freq_x":       shaper["shaper_freq_x"],
		"shaper_freq_y":       shaper["shaper_freq_y"],
		"shaper_type_x":       shaper["shaper_type_x"],
		"shaper_type_y":       shaper["shaper_type_y"],
		"pressure_advance":    paLive,
		"smooth_time":         smoothLive,
		"nozzle_diameter":     nozzleDia,
		"nozzle_material":     nozzleMat,
		"pa_min_nozzled_comp": paComp,
		"dyna_pa_enabled":     strings.EqualFold(flow["enable_dyna_pa"], "true"),
		"needs_06mm_pa_fix":   needs06Fix,
		"ext_pid":             map[string]string{"kp": extCfg["pid_kp"], "ki": extCfg["pid_ki"], "kd": extCfg["pid_kd"]},
		"bed_pid":             map[string]string{"kp": bedCfg["pid_kp"], "ki": bedCfg["pid_ki"], "kd": bedCfg["pid_kd"]},
		"cfg_flush_mult":      hubCfg["flush_multiplier"],
		"speed_mode":          mode,
	}
}

// setPAMinForNozzle sets pa_min_nozzled_comp in printer.cfg for the fitted nozzle, following
// Anycubic's own comment (#PA_MIN=0.005(0.6mm,0.8mm),0.01(0.2mm,0.4mm)).
func setPAMinForNozzle(cfgPath string, diameter float64) error {
	val := "0.01"
	if diameter >= 0.55 {
		val = "0.005"
	}
	_, err := setPAMin(cfgPath, val)
	return err
}

// Apply06mmNozzlePAFix sets the 0.6/0.8 mm pressure advance minimum.
func Apply06mmNozzlePAFix(cfgPath string) (bool, error) {
	return setPAMin(cfgPath, "0.005")
}

func setPAMin(cfgPath, val string) (bool, error) {
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return false, err
	}
	orig := string(b)
	re := regexp.MustCompile(`(?m)^(\s*pa_min_nozzled_comp\s*[:=]\s*)([0-9.]+)`)
	if !re.MatchString(orig) {
		return false, fmt.Errorf("pa_min_nozzled_comp not found in printer.cfg")
	}
	updated := re.ReplaceAllString(orig, "${1}"+val)
	if updated == orig {
		return false, nil
	}
	_ = os.WriteFile(cfgPath+".bak", b, 0644)
	return true, writeFileAtomic(cfgPath, []byte(updated))
}

// writeFileAtomic replaces a file in one step, so losing power mid-write cannot leave the
// printer with a truncated printer.cfg.
func writeFileAtomic(path string, data []byte) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real // replace the file itself, not a link to it
	}
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	serr := f.Sync()
	cerr := f.Close()
	for _, e := range []error{werr, serr, cerr} {
		if e != nil {
			_ = os.Remove(tmp)
			return e
		}
	}
	return os.Rename(tmp, path)
}

// Speed modes scale the sliced speeds and nothing else. Earlier versions also sent
// CLOSE_STEALTHCHOP without the STEPPER it needs, so every change ended in an error after the
// speed had already changed. The motor mode does not belong here anyway: printer.cfg keeps X and
// Y out of StealthChop, and switching drivers in the middle of a move can lose steps. An
// acceleration limit would be overwritten by the next feature in the file, or outlive the print.
var speedModes = map[string]int{"silent": 50, "standard": 100, "sport": 125, "ludicrous": 150}

func BuildSpeedModeGcode(mode string) (string, int, string) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	pct, ok := speedModes[mode]
	if !ok {
		mode, pct = "standard", 100
	}
	return fmt.Sprintf("M220 S%d", pct), pct, mode
}

// speedMode reads the speed the engine really uses. The mode is "custom" between the presets.
func speedMode(status map[string]any) (string, int) {
	gm, _ := status["gcode_move"].(map[string]any)
	pct := int(math.Round(toFloat(gm["speed_factor"]) * 100))
	if pct <= 0 {
		return "standard", 100 // not reported yet
	}
	for name, p := range speedModes {
		if p == pct {
			return name, pct
		}
	}
	return "custom", pct
}

func (s *OpenS1Server) ApplySpeedMode(mode string) (string, int, error) {
	gcode, pct, norm := BuildSpeedModeGcode(mode)
	if err := s.klipper.RunGcode(gcode); err != nil {
		return norm, pct, err
	}
	s.settings.Update(func(cfg *OpenS1Settings) {
		cfg.SpeedMode = norm
	})
	s.klipper.pollOnce() // show the new speed at once
	return norm, pct, nil
}

func (s *OpenS1Server) GetACEProConfig() map[string]any {
	cfg := s.settings.Get()
	out := map[string]any{
		"auto_refill":      cfg.AceAutoRefill,
		"flush_multiplier": cfg.AceFlushMultiplier,
		"clog_detect":      cfg.AceClogDetect,
		"enable_rfid":      true,
	}
	// Query live gklib filament_hub/get_config if supported
	if raw, err := s.klipper.Call("filament_hub/get_config", nil, 3*time.Second); err == nil {
		var gkCfg map[string]any
		if json.Unmarshal(raw, &gkCfg) == nil {
			out["gklib_config"] = gkCfg
			if ar, ok := gkCfg["auto_refill"]; ok {
				out["auto_refill"] = toFloat(ar) != 0
			}
			if fm, ok := gkCfg["flush_multiplier"]; ok && toFloat(fm) > 0 {
				out["flush_multiplier"] = toFloat(fm)
			}
		}
	}
	// Overlay live filament_hub status
	st := s.klipper.GetStatusSnapshot()
	if fh, ok := st["filament_hub"].(map[string]any); ok {
		if ar, ok := fh["auto_refill"]; ok {
			out["auto_refill"] = toFloat(ar) != 0
		}
		if hubs, ok := fh["filament_hubs"].([]any); ok && len(hubs) > 0 {
			if h0, ok := hubs[0].(map[string]any); ok {
				if rfid, ok := h0["enable_rfid"]; ok {
					out["enable_rfid"] = toFloat(rfid) != 0
				}
			}
		}
	}
	return out
}

func (s *OpenS1Server) registerCalibrationAndACERoutes(mux *http.ServeMux) {
	// Speed presets: Silent, Standard, Sport, Ludicrous
	mux.HandleFunc("/opens1/speed", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			mode, pct := speedMode(s.klipper.GetStatusSnapshot())
			s.writeJSON(w, http.StatusOK, map[string]any{"mode": mode, "percent": pct})
			return
		}
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Mode string `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		norm, pct, err := s.ApplySpeedMode(body.Mode)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": norm, "percent": pct})
	})

	// Auto Calibration info & runner
	mux.HandleFunc("/opens1/calibrate/info", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, s.GetCalibrationInfo())
	})

	mux.HandleFunc("/opens1/calibrate/run", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Kind       string  `json:"kind"` // input_shaper, flow_pa, pid_nozzle, pid_bed, set_pa, fix_06mm_pa, auto_zoffset
			TargetTemp float64 `json:"target_temp"`
			Advance    float64 `json:"advance"`
			SmoothTime float64 `json:"smooth_time"`
			Save       bool    `json:"save"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}

		// Everything except live pressure advance homes, heats or restarts the engine.
		if body.Kind != "set_pa" && !s.requireIdle(w) {
			return
		}

		switch body.Kind {
		case "fix_06mm_pa":
			changed, err := Apply06mmNozzlePAFix(s.printerCfg)
			if err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			// Also apply Anycubic's own 0.6 mm PLA pressure advance until the next calibration
			_ = s.klipper.RunGcode("SET_PRESSURE_ADVANCE ADVANCE=0.015 SMOOTH_TIME=0.04")
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"changed": changed,
				"message": "0.6mm nozzle pa_min_nozzled_comp tuned to 0.005 in printer.cfg (backup saved).",
			})
			return

		case "set_pa":
			adv := clampF(body.Advance, 0.0, 0.25)
			st := body.SmoothTime
			if st <= 0 {
				st = 0.04
			}
			cmd := fmt.Sprintf("SET_PRESSURE_ADVANCE ADVANCE=%.4f SMOOTH_TIME=%.3f", adv, clampF(st, 0.01, 0.2))
			if err := s.klipper.RunGcode(cmd); err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "command": cmd})
			return

		case "input_shaper":
			cmd := "G28\nSHAPER_CALIBRATE"
			if body.Save {
				cmd += "\nSAVE_CONFIG"
			}
			log.Printf("[calibrate] starting Input Shaper sweep")
			if err := s.klipper.RunGcode(cmd); err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "command": cmd})
			return

		case "flow_pa":
			cmd := "G28\nPA_AUTO_CALIBRATE"
			log.Printf("[calibrate] starting Dynamic Flow / PA Auto-Calibration")
			if err := s.klipper.RunGcode(cmd); err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "command": cmd})
			return

		case "pid_nozzle":
			tgt := body.TargetTemp
			if tgt < 170 || tgt > 300 {
				tgt = 220
			}
			cmd := fmt.Sprintf("PID_CALIBRATE HEATER=extruder TARGET=%.0f", tgt)
			if body.Save {
				cmd += "\nSAVE_CONFIG"
			}
			log.Printf("[calibrate] starting Nozzle PID @ %.0fC", tgt)
			if err := s.klipper.RunGcode(cmd); err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "command": cmd})
			return

		case "pid_bed":
			tgt := body.TargetTemp
			if tgt < 40 || tgt > 110 {
				tgt = 65
			}
			cmd := fmt.Sprintf("PID_CALIBRATE HEATER=heater_bed TARGET=%.0f", tgt)
			if body.Save {
				cmd += "\nSAVE_CONFIG"
			}
			log.Printf("[calibrate] starting Bed PID @ %.0fC", tgt)
			if err := s.klipper.RunGcode(cmd); err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "command": cmd})
			return

		case "auto_zoffset":
			cmd := "G28\nLEVIQ2"
			if err := s.klipper.RunGcode(cmd); err != nil {
				s.writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "command": cmd})
			return

		default:
			s.writeError(w, http.StatusBadRequest, "unknown calibration kind")
		}
	})

	// Smart ACE Pro-Mode: Auto-Refill, Purge/Poop Multiplier, Optical Clog Detection, RFID
	mux.HandleFunc("/opens1/ace/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.writeJSON(w, http.StatusOK, s.GetACEProConfig())
			return
		}
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "GET or POST required")
			return
		}
		var body struct {
			AutoRefill      *bool    `json:"auto_refill"`
			FlushMultiplier *float64 `json:"flush_multiplier"`
			ClogDetect      *bool    `json:"clog_detect"`
			EnableRFID      *bool    `json:"enable_rfid"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}

		updated := s.settings.Update(func(cfg *OpenS1Settings) {
			if body.AutoRefill != nil {
				cfg.AceAutoRefill = *body.AutoRefill
			}
			if body.FlushMultiplier != nil {
				cfg.AceFlushMultiplier = *body.FlushMultiplier
			}
			if body.ClogDetect != nil {
				cfg.AceClogDetect = *body.ClogDetect
			}
		})

		// Push live config to gklib filament_hub/set_config
		params := map[string]any{"id": 0}
		if body.AutoRefill != nil {
			ar := 0
			if *body.AutoRefill {
				ar = 1
			}
			params["auto_refill"] = ar
		}
		if body.FlushMultiplier != nil {
			params["flush_multiplier"] = updated.AceFlushMultiplier
		}
		if body.EnableRFID != nil {
			rf := 0
			if *body.EnableRFID {
				rf = 1
			}
			params["enable_rfid"] = rf
		}
		var warnings []string
		if len(params) > 1 {
			if _, err := s.klipper.Call("filament_hub/set_config", params, 5*time.Second); err != nil {
				warnings = append(warnings, "set_config: "+err.Error())
			}
		}
		// Persist flush_multiplier into printer.cfg if changed so it survives gklib restart
		if body.FlushMultiplier != nil {
			if b, err := os.ReadFile(s.printerCfg); err == nil {
				re := regexp.MustCompile(`(?m)^(\s*flush_multiplier\s*[:=]\s*)([0-9.]+)`)
				if re.Match(b) {
					patched := re.ReplaceAllString(string(b), fmt.Sprintf("${1}%.2f", updated.AceFlushMultiplier))
					if err := writeFileAtomic(s.printerCfg, []byte(patched)); err != nil {
						warnings = append(warnings, "printer.cfg: "+err.Error())
					}
				}
			}
		}

		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"config":   s.GetACEProConfig(),
			"warnings": warnings,
		})
	})

	// Customize ACE Pro Slot Material & RGB Color (for non-RFID third-party spools!)
	mux.HandleFunc("/opens1/ace/slot/info", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			ID    int    `json:"id"`
			Index int    `json:"index"`
			Type  string `json:"type"`
			Color []int  `json:"color"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if body.Index < 0 || body.Index > 3 {
			s.writeError(w, http.StatusBadRequest, "slot index must be 0..3")
			return
		}
		if len(body.Color) < 3 {
			body.Color = []int{255, 255, 255}
		}
		if body.Type == "" {
			body.Type = "PLA"
		}
		_, err := s.klipper.Call("filament_hub/set_filament_info", map[string]any{
			"id":    body.ID,
			"index": body.Index,
			"type":  strings.ToUpper(body.Type),
			"color": map[string]int{"R": body.Color[0], "G": body.Color[1], "B": body.Color[2]},
		}, 5*time.Second)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// 1-tap ACE Pro mechanical actions (cut, extrude, clean_pipe, feed, unwind, unwind_all)
	mux.HandleFunc("/opens1/ace/action", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Action string `json:"action"`
			Slot   int    `json:"slot"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if !s.requireFilamentAccess(w) {
			return
		}
		var cmd string
		switch body.Action {
		case "cut":
			cmd = "CUT_FILAMENT"
		case "extrude":
			cmd = "EXTRUDE_FILAMENT"
		case "clean_pipe":
			cmd = "CLEAN_PIPE"
		case "feed":
			cmd = fmt.Sprintf("FEED_FILAMENT ID=0 INDEX=%d", body.Slot)
		case "unwind":
			cmd = fmt.Sprintf("UNWIND_FILAMENT ID=0 INDEX=%d", body.Slot)
		case "unwind_all":
			cmd = "UNWIND_ALL_FILAMENT"
		default:
			s.writeError(w, http.StatusBadRequest, "unknown ACE action")
			return
		}
		if err := s.klipper.RunGcode(cmd); err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "command": cmd})
	})
}
