package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Print start pipeline: check the file, repair it for the S1 engine, map ACE slots, arm the
// engine's own pre-print calibration stages, then start. Also holds the "is it safe to move
// the printer now" interlock used by every calibration and maintenance route.

type PrintOptions struct {
	Slots map[int]int // tool index -> ACE slot index (hub*4 + slot); empty means automatic
}

// printPrep tracks the print being prepared. The zero value is ready to use.
type printPrep struct {
	mu        sync.Mutex
	busy      bool
	cancelled bool
	stage     string
	file      string
	lastErr   string
	lastFile  string
	needSlot  bool
	notes     []string
	ignored   []string
}

var (
	errPrepCancelled = errors.New("print cancelled")
	prepPollInterval = time.Second // shortened by tests
	bedHeatTimeout   = 15 * time.Minute
)

func (p *printPrep) begin(file string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy {
		return false
	}
	p.busy, p.cancelled, p.needSlot = true, false, false
	p.file, p.stage, p.lastErr = file, "Checking file", ""
	p.lastFile, p.notes, p.ignored = file, nil, nil
	return true
}

func (p *printPrep) setStage(stage string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancelled {
		return errPrepCancelled
	}
	p.stage = stage
	return nil
}

func (p *printPrep) isCancelled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cancelled
}

func (p *printPrep) finish(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy, p.stage, p.file = false, "", ""
	if err != nil && !errors.Is(err, errPrepCancelled) {
		p.lastErr = err.Error()
		var mismatch *SlotMismatchError
		p.needSlot = errors.As(err, &mismatch)
	}
}

// requestCancel reports whether a print was being prepared.
func (p *printPrep) requestCancel() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy {
		p.cancelled = true
	}
	return p.busy
}

func (p *printPrep) clearError() {
	p.mu.Lock()
	p.lastErr, p.needSlot = "", false
	p.mu.Unlock()
}

func (p *printPrep) snapshot() map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]any{
		"active":    p.busy,
		"stage":     p.stage,
		"file":      p.file,
		"error":     p.lastErr,
		"last_file": p.lastFile,
		"need_slot": p.needSlot,
		"notes":     append([]string{}, p.notes...),
		"ignored":   append([]string{}, p.ignored...),
	}
}

// activePrintState returns the engine's print state while a job owns the machine, or "".
// Unknown states count as active: gklib also reports leveling, resonance, flow_cali,
// ace_drying, heating and others during a job.
func (s *OpenS1Server) activePrintState() string {
	ps, _ := s.klipper.GetStatusSnapshot()["print_stats"].(map[string]any)
	st := strings.ToLower(toString(ps["state"]))
	switch st {
	case "", "standby", "ready", "idle", "complete", "completed", "cancelled", "canceled", "error":
		return ""
	}
	return st
}

func (s *OpenS1Server) busyReason() string {
	s.klipper.RefreshPrintState()
	if p := s.prep.snapshot(); p["active"] == true {
		return "a print is being prepared"
	}
	if st := s.activePrintState(); st != "" {
		return "a print is active (" + st + ")"
	}
	if s.resuming() {
		return "the interrupted print is being continued"
	}
	return ""
}

// requireIdle blocks homing, probing and calibration while a job owns the machine. Running G28
// or a bed mesh mid-print would drive the nozzle through the part.
func (s *OpenS1Server) requireIdle(w http.ResponseWriter) bool {
	if why := s.busyReason(); why != "" {
		s.writeError(w, http.StatusConflict, "Not possible now: "+why+". Wait for it to finish or cancel it first.")
		return false
	}
	return true
}

// requireFilamentAccess also allows a paused print, when spools are normally changed.
func (s *OpenS1Server) requireFilamentAccess(w http.ResponseWriter) bool {
	s.klipper.RefreshPrintState()
	if s.activePrintState() == "paused" {
		return true
	}
	return s.requireIdle(w)
}

func (s *OpenS1Server) startPrintFile(rel string, opts ...PrintOptions) error {
	full, clean, err := s.safeGcodePath(rel)
	if err != nil {
		return err
	}
	var opt PrintOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	s.klipper.RefreshPrintState()
	if st := s.activePrintState(); st != "" {
		return fmt.Errorf("cannot start %s: a print is already active (%s)", clean, st)
	}
	if !s.prep.begin(clean) {
		return fmt.Errorf("cannot start %s: another print is already being prepared", clean)
	}

	analysis, err := s.prepareForPrint(full, opt)
	if err != nil {
		s.prep.finish(err)
		log.Printf("[print] not started: %v", err)
		return err
	}

	if s.settings != nil && s.settings.Get().AdaptiveMeshEnabled {
		// Heating and probing take minutes: run them in the background so the upload request
		// from OrcaSlicer returns instead of timing out.
		go func() {
			err := s.heatAndMesh(full, clean, analysis)
			if err == nil {
				err = s.launchPrint(clean)
			} else if herr := s.klipper.RunGcode("M104 S0\nM140 S0"); herr != nil {
				log.Printf("[print] could not switch the heaters off: %v", herr)
			}
			s.prep.finish(err)
			if err != nil && !errors.Is(err, errPrepCancelled) {
				log.Printf("[print] not started: %v", err)
				TriggerBuzzer(400)
			}
		}()
		return nil
	}

	err = s.launchPrint(clean)
	s.prep.finish(err)
	return err
}

// prepareForPrint makes the file printable on this machine and writes the ACE slot mapping.
func (s *OpenS1Server) prepareForPrint(full string, opt PrintOptions) (*GcodeAnalysis, error) {
	if !strings.EqualFold(filepath.Ext(full), ".gcode") {
		return nil, fmt.Errorf("the printer only accepts .gcode files, not %s", filepath.Ext(full))
	}
	a, err := AnalyzeGcode(full, loadSDWhitelist(s.printerCfg))
	if err != nil {
		return nil, err
	}

	status := s.klipper.GetStatusSnapshot()
	ext, _ := status["extruder"].(map[string]any)
	if set := toFloat(ext["Nozzle_diameter"]); set > 0 && a.NozzleDiameter > 0 && diff(set, a.NozzleDiameter) > 0.001 {
		return nil, fmt.Errorf("this file was sliced for a %.2g mm nozzle but the printer is set to %.2g mm: re-slice it, or change the nozzle size under Calibration", a.NozzleDiameter, set)
	}

	slots, aceActive := aceSlots(status)
	var mapping map[int]int
	if aceActive {
		if mapping, err = MapToolsToSlots(a, slots, opt.Slots); err != nil {
			return nil, err
		}
	}
	rel, _ := filepath.Rel(s.gcodeDir, full)
	oldKey := s.preview.KeyFor(rel)
	notes, err := PrepareGcode(full, a, aceActive)
	if err != nil {
		return nil, err
	}
	s.preview.Rekey(oldKey, s.preview.KeyFor(rel))
	if aceActive {
		if err := WriteSlotMapping(full, a, slots, mapping); err != nil {
			return nil, fmt.Errorf("could not write the ACE slot mapping: %w", err)
		}
		tools := make([]int, 0, len(mapping))
		for t := range mapping {
			tools = append(tools, t)
		}
		sort.Ints(tools)
		for _, t := range tools {
			notes = append(notes, fmt.Sprintf("T%d uses ACE slot %d", t, mapping[t]+1))
		}
	} else {
		_ = os.Remove(acmPath(full)) // a stale mapping must not outlive the ACE
	}

	ignored := make([]string, 0, len(a.Ignored))
	for cmd := range a.Ignored {
		ignored = append(ignored, cmd)
	}
	sort.Strings(ignored)
	s.prep.mu.Lock()
	s.prep.notes, s.prep.ignored = notes, ignored
	s.prep.mu.Unlock()
	for _, n := range notes {
		log.Printf("[print] %s", n)
	}
	if len(ignored) > 0 {
		log.Printf("[print] the engine will skip these commands in the file: %s", strings.Join(ignored, ", "))
	}
	return a, nil
}

func diff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

// heatAndMesh probes only the printed area, with the bed at print temperature. A cold mesh
// does not match the bed's shape once it is hot. BED_MESH_CALIBRATE saves the result as the
// default profile, which G9111 then loads.
func (s *OpenS1Server) heatAndMesh(full, clean string, a *GcodeAnalysis) error {
	if a.BedTemp > 0 {
		if err := s.prep.setStage(fmt.Sprintf("Heating bed to %.0f C", a.BedTemp)); err != nil {
			return err
		}
		// 140 C softens residue on the nozzle (it is the probe) without oozing.
		if err := s.klipper.RunGcode(fmt.Sprintf("M140 S%.0f\nM104 S140", a.BedTemp)); err != nil {
			return errors.New(ExplainEngineError(err))
		}
		deadline := time.Now().Add(bedHeatTimeout)
		for {
			bed, _ := s.klipper.GetStatusSnapshot()["heater_bed"].(map[string]any)
			if toFloat(bed["temperature"]) >= a.BedTemp-1 {
				break
			}
			if s.prep.isCancelled() {
				return errPrepCancelled
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("the bed did not reach %.0f C in time", a.BedTemp)
			}
			time.Sleep(prepPollInterval)
		}
	}
	if err := s.prep.setStage("Probing the print area"); err != nil {
		return err
	}
	meshCmd, _ := BuildAdaptiveMeshPlan(ParseGcodeFootprintCached(full, clean), 8.0)
	log.Printf("[print] adaptive bed mesh: %s", meshCmd)
	if err := s.klipper.RunGcode("G28\n" + meshCmd); err != nil {
		return fmt.Errorf("bed leveling failed: %s", ExplainEngineError(err))
	}
	if s.prep.isCancelled() {
		return errPrepCancelled
	}
	return nil
}

func (s *OpenS1Server) launchPrint(clean string) error {
	if err := s.prep.setStage("Starting"); err != nil {
		return err
	}
	cfg := s.settings.Get()
	// The engine runs these stages itself before the first line of the file, reports them as
	// print states, and stops them when the print is cancelled. Each RPC takes one value, "S".
	for _, f := range []struct {
		method string
		on     bool
	}{
		{"level/auto_level", cfg.PrintAutoLevel && !cfg.AdaptiveMeshEnabled},
		{"reson/resonance_detect", cfg.PrintVibrationCal},
		{"flow/flow_cali", cfg.PrintFlowCal},
	} {
		if _, err := s.klipper.Call(f.method, map[string]any{"S": boolInt(f.on)}, 3*time.Second); err != nil {
			if f.on {
				return fmt.Errorf("could not enable %s: %s", f.method, ExplainEngineError(err))
			}
			log.Printf("[print] %s: %v", f.method, err)
		}
	}
	// The speed factor outlives a print. A first layer at 150% left over from yesterday would not stick.
	if _, pct := speedMode(s.klipper.GetStatusSnapshot()); pct != 100 {
		if err := s.klipper.RunGcode("M220 S100"); err != nil {
			return errors.New(ExplainEngineError(err))
		}
	}
	cmd := fmt.Sprintf(`SDCARD_PRINT_FILE FILENAME="%s"`, clean)
	log.Printf("[print] starting: %s", cmd)
	if err := s.klipper.RunGcode(cmd); err != nil {
		return errors.New(ExplainEngineError(err))
	}
	return nil
}

func (s *OpenS1Server) cancelPrint() error {
	if s.prep.requestCancel() {
		return nil // the preparing goroutine stops at its next step and turns the heaters off
	}
	return s.klipper.RunGcode("CANCEL_PRINT")
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SetLight switches the chamber light. The engine's RPC reads the value from "S"; any other
// name is treated as 0, which is why the light used to flash and go out again.
func (s *OpenS1Server) SetLight(on bool) error {
	_, err := s.klipper.Call("led/set_led", map[string]any{"S": boolInt(on)}, 2*time.Second)
	if err == nil {
		return nil
	}
	return SetChamberLED(on) // engine not running: drive the pin directly
}

var supportedNozzles = map[float64]bool{0.2: true, 0.25: true, 0.4: true, 0.6: true, 0.8: true}

// SetNozzle tells the engine which nozzle is fitted. gklib stores it and restarts, and then
// refuses files that were sliced for another size.
func (s *OpenS1Server) SetNozzle(diameter float64) error {
	if !supportedNozzles[diameter] {
		return fmt.Errorf("unsupported nozzle size %.2f mm (use 0.2, 0.25, 0.4, 0.6 or 0.8)", diameter)
	}
	ext, _ := s.klipper.GetStatusSnapshot()["extruder"].(map[string]any)
	material := nonEmpty(toString(ext["Nozzle_material"]), "standard") // both arguments are required
	// Anycubic's note in printer.cfg: PA_MIN is 0.005 for 0.6/0.8 mm and 0.01 for 0.2/0.4 mm.
	if err := setPAMinForNozzle(s.printerCfg, diameter); err != nil {
		log.Printf("[nozzle] pressure advance minimum not updated: %v", err)
	}
	_, err := s.klipper.Call("print/set_extru_diameter", map[string]any{"S": diameter, "M": material}, 20*time.Second)
	if err != nil {
		return errors.New(ExplainEngineError(err))
	}
	return nil
}

func (s *OpenS1Server) registerPrintRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/nozzle", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Diameter float64 `json:"diameter"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if !s.requireIdle(w) {
			return
		}
		if err := s.SetNozzle(body.Diameter); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "diameter": body.Diameter})
	})

	// What OpenS1 would do with a file, without changing or printing it.
	mux.HandleFunc("/opens1/print/check", func(w http.ResponseWriter, r *http.Request) {
		full, clean, err := s.safeGcodePath(r.URL.Query().Get("filename"))
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		a, err := AnalyzeGcode(full, loadSDWhitelist(s.printerCfg))
		if err != nil {
			s.writeError(w, http.StatusNotFound, err.Error())
			return
		}
		slots, aceActive := aceSlots(s.klipper.GetStatusSnapshot())
		out := map[string]any{"filename": clean, "analysis": a, "ace_active": aceActive, "slots": slots}
		if aceActive {
			if m, err := MapToolsToSlots(a, slots, nil); err != nil {
				out["error"] = err.Error()
			} else {
				out["mapping"] = m
			}
		}
		s.writeJSON(w, http.StatusOK, out)
	})
}

// =============================================================================
// Cross-site request protection
// =============================================================================

// extraAllowedOrigins comes from -allow-origins, for example "http://my.mainsail.xyz".
var extraAllowedOrigins = map[string]bool{}

func setAllowedOrigins(list string) {
	for _, o := range strings.Split(list, ",") {
		if o = strings.ToLower(strings.TrimRight(strings.TrimSpace(o), "/")); o != "" {
			extraAllowedOrigins[o] = true
		}
	}
}

// originAllowed accepts pages served from this LAN and rejects pages from the internet, so a
// website open in a browser at home cannot heat, move or re-flash the printer. Slicers and
// scripts send no Origin header and are not affected.
func originAllowed(origin string) bool {
	if origin == "" {
		return true
	}
	if extraAllowedOrigins[strings.ToLower(origin)] {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" {
		return false // includes "null", which sandboxed pages send
	}
	host := strings.ToLower(u.Hostname())
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
	}
	if !strings.Contains(host, ".") {
		return true // localhost and plain LAN host names
	}
	for _, suffix := range []string{".local", ".lan", ".home", ".internal", ".home.arpa", ".localhost"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// Routes that act on the printer. A GET must not trigger them: an image tag on any web page
// can send a GET, and browsers attach no Origin header to it.
var actionRoutes = map[string]bool{
	"/printer/gcode/script":     true,
	"/printer/print/start":      true,
	"/printer/print/pause":      true,
	"/printer/print/resume":     true,
	"/printer/print/cancel":     true,
	"/printer/emergency_stop":   true,
	"/printer/restart":          true,
	"/printer/firmware_restart": true,
	"/machine/reboot":           true,
	"/machine/shutdown":         true,
	"/opens1/ace/dry":           true,
	"/opens1/ace/slot":          true,
	"/opens1/beep":              true,
	"/opens1/spaghetti/reset":   true,
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		allowed := originAllowed(origin)
		w.Header().Set("Vary", "Origin")
		if origin != "" && allowed {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Api-Key, Authorization, X-OpenS1-SHA256")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		readOnly := r.Method == http.MethodGet || r.Method == http.MethodHead
		if !allowed && (!readOnly || r.URL.Path == "/websocket") {
			log.Printf("[security] blocked %s %s from %s", r.Method, r.URL.Path, origin)
			http.Error(w, "blocked: request came from a website outside this network", http.StatusForbidden)
			return
		}
		if readOnly && actionRoutes[r.URL.Path] {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}
