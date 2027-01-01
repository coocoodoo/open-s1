package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Skip Failed Objects + KAMP-style Adaptive Bed Mesh for OpenS1
// Parses OrcaSlicer EXCLUDE_OBJECT_DEFINE polygons and G-code extrusion bounding boxes,
// merges live gklib exclude_object state, and generates safe adaptive BED_MESH_CALIBRATE bounds.

const (
	bedSizeX    = 250.0
	bedSizeY    = 250.0
	probeSafeLo = 10.0
	probeSafeHi = 240.0
)

type PrintObject struct {
	Name     string       `json:"name"`
	Center   [2]float64   `json:"center"`
	Polygon  [][2]float64 `json:"polygon,omitempty"`
	MinX     float64      `json:"min_x"`
	MaxX     float64      `json:"max_x"`
	MinY     float64      `json:"min_y"`
	MaxY     float64      `json:"max_y"`
	Excluded bool         `json:"excluded"`
	Current  bool         `json:"current"`
}

type PrintFootprint struct {
	Filename  string        `json:"filename"`
	HasBounds bool          `json:"has_bounds"`
	MinX      float64       `json:"min_x"`
	MaxX      float64       `json:"max_x"`
	MinY      float64       `json:"min_y"`
	MaxY      float64       `json:"max_y"`
	Objects   []PrintObject `json:"objects"`
}

type cachedFootprint struct {
	size int64
	mod  int64
	fp   PrintFootprint
}

var (
	footprintMu    sync.RWMutex
	footprintCache = map[string]cachedFootprint{}

	reExclName    = regexp.MustCompile(`(?i)\bNAME=("[^"]+"|\S+)`)
	reExclCenter  = regexp.MustCompile(`(?i)\bCENTER=([-+]?\d*\.?\d+),([-+]?\d*\.?\d+)`)
	reExclPolygon = regexp.MustCompile(`(?i)\bPOLYGON=(\[\[.*?\]\])`)
	reMoveX       = regexp.MustCompile(`\bX([-+]?\d*\.?\d+)`)
	reMoveY       = regexp.MustCompile(`\bY([-+]?\d*\.?\d+)`)
	reMoveE       = regexp.MustCompile(`\bE([-+]?\d*\.?\d+)`)
)

// footprintKnown tells whether the parts of a file have been read already, or need not be:
// reading them goes through the whole file, which takes seconds for a big one.
func footprintKnown(fullPath string) bool {
	st, err := os.Stat(fullPath)
	if err != nil {
		return true // no file, nothing to read
	}
	footprintMu.RLock()
	defer footprintMu.RUnlock()
	c, ok := footprintCache[fullPath]
	return ok && c.size == st.Size() && c.mod == st.ModTime().Unix()
}

func ParseGcodeFootprintCached(fullPath, relName string) PrintFootprint {
	st, err := os.Stat(fullPath)
	if err != nil {
		return PrintFootprint{Filename: relName}
	}
	footprintMu.RLock()
	if c, ok := footprintCache[fullPath]; ok && c.size == st.Size() && c.mod == st.ModTime().Unix() {
		footprintMu.RUnlock()
		return c.fp
	}
	footprintMu.RUnlock()

	fp := ParseGcodeFootprint(fullPath, relName)
	footprintMu.Lock()
	if len(footprintCache) > 64 {
		footprintCache = map[string]cachedFootprint{}
	}
	footprintCache[fullPath] = cachedFootprint{size: st.Size(), mod: st.ModTime().Unix(), fp: fp}
	footprintMu.Unlock()
	return fp
}

func ParseGcodeFootprint(fullPath, relName string) PrintFootprint {
	fp := PrintFootprint{
		Filename: relName,
		MinX:     math.Inf(1),
		MaxX:     math.Inf(-1),
		MinY:     math.Inf(1),
		MaxY:     math.Inf(-1),
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return PrintFootprint{Filename: relName}
	}
	defer f.Close()

	expand := func(x, y float64) {
		if x < 0 || x > bedSizeX || y < 0 || y > bedSizeY {
			return
		}
		if x < fp.MinX {
			fp.MinX = x
		}
		if x > fp.MaxX {
			fp.MaxX = x
		}
		if y < fp.MinY {
			fp.MinY = y
		}
		if y > fp.MaxY {
			fp.MaxY = y
		}
		fp.HasBounds = true
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 512*1024)
	lines := 0
	moveSamples := 0
	layers := 0
	var curX, curY float64
	haveXY := false

	for sc.Scan() {
		lines++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		// OrcaSlicer / Klipper EXCLUDE_OBJECT_DEFINE declarations live near top of file
		if strings.HasPrefix(line, "EXCLUDE_OBJECT_DEFINE") {
			if obj, ok := parseExcludeObjectDefine(line); ok {
				fp.Objects = append(fp.Objects, obj)
				expand(obj.MinX, obj.MinY)
				expand(obj.MaxX, obj.MaxY)
			}
			continue
		}
		if strings.HasPrefix(line, ";") {
			// The first two layers are all that touches the bed.
			if strings.HasPrefix(line, ";LAYER_CHANGE") || strings.HasPrefix(line, ";LAYER:") {
				if layers++; layers > 2 && fp.HasBounds {
					break
				}
			}
			continue
		}
		// If we already found EXCLUDE_OBJECT_DEFINEs and moved well into the print, stop early
		if len(fp.Objects) > 0 && lines > 6000 {
			break
		}
		// Fallback bounding box scan from G1 extrusion moves (for G-code without object labels)
		if len(fp.Objects) == 0 && (strings.HasPrefix(line, "G1 ") || strings.HasPrefix(line, "G0 ")) {
			if mx := reMoveX.FindStringSubmatch(line); mx != nil {
				curX, _ = strconv.ParseFloat(mx[1], 64)
				haveXY = true
			}
			if my := reMoveY.FindStringSubmatch(line); my != nil {
				curY, _ = strconv.ParseFloat(my[1], 64)
				haveXY = true
			}
			if haveXY && strings.HasPrefix(line, "G1 ") {
				if me := reMoveE.FindStringSubmatch(line); me != nil {
					if ev, _ := strconv.ParseFloat(me[1], 64); ev > 0 {
						// Ignore purge line near Y<3 or X<4 unless it's the only thing
						if curX >= 5 && curX <= 245 && curY >= 5 && curY <= 245 {
							expand(curX, curY)
							moveSamples++
						}
					}
				}
			}
			if layers == 0 && (moveSamples > 4000 || lines > 25000) {
				break
			}
		}
	}

	if !fp.HasBounds {
		fp.MinX, fp.MaxX, fp.MinY, fp.MaxY = 0, 0, 0, 0
	}
	return fp
}

func parseExcludeObjectDefine(line string) (PrintObject, bool) {
	nm := reExclName.FindStringSubmatch(line)
	if nm == nil {
		return PrintObject{}, false
	}
	name := strings.Trim(nm[1], `"`)
	obj := PrintObject{
		Name: name,
		MinX: math.Inf(1),
		MaxX: math.Inf(-1),
		MinY: math.Inf(1),
		MaxY: math.Inf(-1),
	}
	if cm := reExclCenter.FindStringSubmatch(line); cm != nil {
		cx, _ := strconv.ParseFloat(cm[1], 64)
		cy, _ := strconv.ParseFloat(cm[2], 64)
		obj.Center = [2]float64{cx, cy}
	}
	if pm := reExclPolygon.FindStringSubmatch(line); pm != nil {
		var pts [][2]float64
		if json.Unmarshal([]byte(pm[1]), &pts) == nil && len(pts) > 0 {
			obj.Polygon = pts
			for _, pt := range pts {
				if pt[0] < obj.MinX {
					obj.MinX = pt[0]
				}
				if pt[0] > obj.MaxX {
					obj.MaxX = pt[0]
				}
				if pt[1] < obj.MinY {
					obj.MinY = pt[1]
				}
				if pt[1] > obj.MaxY {
					obj.MaxY = pt[1]
				}
			}
		}
	}
	if math.IsInf(obj.MinX, 1) {
		// Center-only fallback (make a 20x20 box around center)
		obj.MinX = math.Max(0, obj.Center[0]-10)
		obj.MaxX = math.Min(bedSizeX, obj.Center[0]+10)
		obj.MinY = math.Max(0, obj.Center[1]-10)
		obj.MaxY = math.Min(bedSizeY, obj.Center[1]+10)
	}
	if obj.Center[0] == 0 && obj.Center[1] == 0 {
		obj.Center = [2]float64{(obj.MinX + obj.MaxX) / 2, (obj.MinY + obj.MaxY) / 2}
	}
	return obj, true
}

func clampF(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

var reProbeCount = regexp.MustCompile(`\b\d,\d\b`)

// BuildAdaptiveMeshPlan describes the bed measurement for one print, see areaFor.
func BuildAdaptiveMeshPlan(fp PrintFootprint, grid int) (string, map[string]any) {
	area := areaFor(fp)
	cmd, points := meshPlan(area, grid)
	round := func(v float64) float64 { return math.Round(v*10) / 10 }
	return cmd, map[string]any{
		"adaptive":    fp.HasBounds,
		"mesh_min":    []float64{round(area.MinX), round(area.MinY)},
		"mesh_max":    []float64{round(area.MaxX), round(area.MaxY)},
		"points":      points,
		"probe_count": strings.Split(reProbeCount.FindString(cmd), ","),
		"algorithm":   cmd[strings.LastIndex(cmd, "=")+1:],
		"command":     cmd,
		"filename":    fp.Filename,
	}
}

// BuildGridMeshGcode builds a full-bed BED_MESH_CALIBRATE command for 5x5, 6x6, 7x7, 8x8, or 9x9.
// Ghidra RE of Anycubic gklib BedMeshCalibrate.Update_config (0x4cdfd8) revealed a pointer bug:
// Init_mesh_config allocates self.radius = new(float64)(0.0) (non-nil!), so Update_config checks
// `self.radius == nil` (false!) and skips PROBE_COUNT, entering the `else` branch which reads
// `ROUND_PROBE_COUNT` and sets BOTH x_count and y_count, while Generate_points dereferences
// `*self.radius == 0.0` and builds the true rectangular N×N grid! Passing BOTH ROUND_PROBE_COUNT=N
// and PROBE_COUNT=N,N guarantees true 5x5/6x6/7x7/8x8/9x9 probing on stock gklib with zero restart.
func BuildGridMeshGcode(gridSize int) (string, string, int) {
	if gridSize < 5 {
		gridSize = 5
	}
	if gridSize > 9 {
		gridSize = 9
	}
	alg := "bicubic"
	if gridSize == 5 {
		alg = "lagrange"
	}
	cmd := fmt.Sprintf("BED_MESH_CALIBRATE ROUND_PROBE_COUNT=%d PROBE_COUNT=%d,%d ALGORITHM=%s", gridSize, gridSize, gridSize, alg)
	return cmd, alg, gridSize
}

// ApplyMeshGridToConfig updates [bed_mesh] probe_count and algorithm in printer.cfg safely.
func ApplyMeshGridToConfig(cfgPath string, gridSize int) error {
	_, alg, sz := BuildGridMeshGcode(gridSize)
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n")
	inMesh := false
	foundProbe := false
	foundAlg := false
	for i, raw := range lines {
		trim := strings.TrimSpace(raw)
		if strings.HasPrefix(trim, "[") {
			inMesh = strings.HasPrefix(strings.ToLower(trim), "[bed_mesh]")
			continue
		}
		if !inMesh || strings.HasPrefix(trim, "#") {
			continue
		}
		low := strings.ToLower(trim)
		if strings.HasPrefix(low, "probe_count") {
			lines[i] = fmt.Sprintf("probe_count: %d,%d", sz, sz)
			foundProbe = true
		} else if strings.HasPrefix(low, "algorithm") {
			lines[i] = fmt.Sprintf("algorithm: %s", alg)
			foundAlg = true
		}
	}
	if !foundProbe && !foundAlg {
		return nil
	}
	_ = os.WriteFile(cfgPath+".bak", b, 0644)
	return writeFileAtomic(cfgPath, []byte(strings.Join(lines, "\n")))
}

// GetLiveObjectsSnapshot combines live gklib exclude_object state with parsed G-code polygons.
func (s *OpenS1Server) GetLiveObjectsSnapshot(explicitFile string) map[string]any {
	st := s.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	eo, _ := st["exclude_object"].(map[string]any)

	activeFile := strings.TrimSpace(explicitFile)
	if activeFile == "" {
		activeFile = strings.TrimSpace(toString(ps["filename"]))
	}
	curObj := toString(eo["current_object"])
	excludedSet := map[string]bool{}
	if arr, ok := eo["excluded_objects"].([]any); ok {
		for _, v := range arr {
			if name := toString(v); name != "" {
				excludedSet[name] = true
			}
		}
	}

	var fp PrintFootprint
	if activeFile != "" {
		if full, clean, err := s.safeGcodePath(activeFile); err == nil {
			fp = ParseGcodeFootprintCached(full, clean)
		}
	}

	// Merge excluded & current flags onto parsed objects. On a copy: the list that was read is
	// kept for the next caller, and the web page and the touchscreen ask at the same time.
	fp.Objects = append([]PrintObject(nil), fp.Objects...)
	seenNames := map[string]bool{}
	for i := range fp.Objects {
		name := fp.Objects[i].Name
		seenNames[name] = true
		fp.Objects[i].Excluded = excludedSet[name]
		fp.Objects[i].Current = (curObj != "" && curObj == name)
	}
	// If gklib reported an active/excluded object not in parsed file, still surface it
	for name := range excludedSet {
		if !seenNames[name] {
			fp.Objects = append(fp.Objects, PrintObject{Name: name, Excluded: true})
		}
	}

	_, adaptivePlan := BuildAdaptiveMeshPlan(fp, s.settings.Get().MeshGridSize)

	return map[string]any{
		"filename":         fp.Filename,
		"print_state":      toString(ps["state"]),
		"current_object":   curObj,
		"excluded_count":   len(excludedSet),
		"objects":          fp.Objects,
		"has_bounds":       fp.HasBounds,
		"bounds":           map[string]float64{"min_x": fp.MinX, "max_x": fp.MaxX, "min_y": fp.MinY, "max_y": fp.MaxY},
		"bed_size":         []float64{bedSizeX, bedSizeY},
		"adaptive_plan":    adaptivePlan,
		"adaptive_enabled": s.settings.Get().AdaptiveMeshEnabled,
	}
}

func (s *OpenS1Server) registerObjectsAndMeshRoutes(mux *http.ServeMux) {
	// Persistent OpenS1 settings
	mux.HandleFunc("/opens1/settings", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.writeJSON(w, http.StatusOK, s.settings.Get())
			return
		}
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "GET or POST required")
			return
		}
		var patch map[string]any
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if fromOutside(r) { // who the printer talks to and what it installs is decided at home
			delete(patch, "update_mode")
			delete(patch, "failure_ai")
		}
		updated := s.settings.Update(func(cfg *OpenS1Settings) {
			if v, ok := patch["adaptive_mesh_enabled"].(bool); ok {
				cfg.AdaptiveMeshEnabled = v
			}
			for key, dst := range map[string]*bool{"auto_calibrate": &cfg.AutoCalibrate, "auto_level": &cfg.AutoLevel, "auto_flow": &cfg.AutoFlow, "auto_vibration": &cfg.AutoVibration, "clean_nozzle": &cfg.CleanNozzle, "quick_bed_check": &cfg.QuickBedCheck, "area_leveling": &cfg.AreaLeveling} {
				if v, ok := patch[key].(bool); ok {
					*dst = v
				}
			}
			if v, ok := patch["idle_heat_minutes"].(float64); ok {
				cfg.IdleHeatMinutes = int(clampF(v, 0, 240))
			}
			if v, ok := patch["light_on_print"].(bool); ok {
				cfg.LightOnPrint = v
			}
			for key, dst := range map[string]*int{"light_off_minutes": &cfg.LightOffMinutes, "screen_minutes": &cfg.ScreenMinutes, "screen_bright": &cfg.ScreenBright} {
				if v, ok := patch[key].(float64); ok {
					*dst = int(clampF(v, 0, 240)) // each is put in its range when it is saved
				}
			}
			for key, dst := range map[string]*string{"air_filter": &cfg.AirFilter, "screen_rest": &cfg.ScreenRest} {
				if v, ok := patch[key].(string); ok {
					*dst = v
				}
			}
			if v, ok := patch["print_auto_level"].(bool); ok {
				cfg.PrintAutoLevel = v
			}
			if v, ok := patch["finish_tune"].(bool); ok {
				cfg.FinishTune = v
			}
			if v, ok := patch["update_mode"].(string); ok {
				cfg.UpdateMode = updateMode(v)
			}
			if v, ok := patch["finish_tune_name"].(string); ok {
				if _, known := tuneByKey(v); known {
					cfg.FinishTuneName = v
				}
			}
			if v, ok := patch["print_flow_cal"].(bool); ok {
				cfg.PrintFlowCal = v
			}
			if v, ok := patch["print_vibration_cal"].(bool); ok {
				cfg.PrintVibrationCal = v
			}
			if v, ok := patch["mesh_grid_size"].(float64); ok {
				cfg.MeshGridSize = int(v)
			}
			if v, ok := patch["speed_mode"].(string); ok && v != "" {
				cfg.SpeedMode = v
			}
			if v, ok := patch["ace_auto_refill"].(bool); ok {
				cfg.AceAutoRefill = v
			}
			if v, ok := patch["ace_flush_multiplier"].(float64); ok {
				cfg.AceFlushMultiplier = v
			}
			if v, ok := patch["ace_clog_detect"].(bool); ok {
				cfg.AceClogDetect = v
			}
			if v, ok := patch["timelapse_enabled"].(bool); ok {
				cfg.TimelapseEnabled = v
			}
			if v, ok := patch["timelapse_mode"].(string); ok && (v == "smooth" || v == "park") {
				cfg.TimelapseMode = v
			}
			if v, ok := patch["timelapse_fps"].(float64); ok {
				cfg.TimelapseFPS = int(v)
			}
			if v, ok := patch["spaghetti_enabled"].(bool); ok {
				cfg.SpaghettiEnabled = v
			}
			if v, ok := patch["spaghetti_sensitivity"].(float64); ok {
				cfg.SpaghettiSensitivity = int(v)
			}
			if v, ok := patch["spaghetti_auto_pause"].(bool); ok {
				cfg.SpaghettiAutoPause = v
			}
			if v, ok := patch["first_layer_check"].(bool); ok {
				cfg.FirstLayerCheck = v
			}
			if v, ok := patch["failure_ai"].(string); ok {
				if server, err := notifyServer(v); err == nil {
					cfg.FailureAI = server
				}
			}
		})
		s.writeJSON(w, http.StatusOK, updated)
	})

	// Live Skip-Objects build plate map + Adaptive Mesh preview
	mux.HandleFunc("/opens1/objects", func(w http.ResponseWriter, r *http.Request) {
		fn := r.URL.Query().Get("filename")
		s.writeJSON(w, http.StatusOK, s.GetLiveObjectsSnapshot(fn))
	})

	// Exclude (skip) a failed object mid-print
	mux.HandleFunc("/opens1/objects/exclude", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Name  string `json:"name"`
			Reset bool   `json:"reset"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		var cmd string
		if body.Reset {
			cmd = "EXCLUDE_OBJECT RESET=1"
		} else {
			name := strings.TrimSpace(body.Name)
			if name == "" {
				s.writeError(w, http.StatusBadRequest, "object name required")
				return
			}
			cmd = fmt.Sprintf(`EXCLUDE_OBJECT NAME="%s"`, strings.ReplaceAll(name, `"`, ""))
		}
		log.Printf("[objects] running: %s", cmd)
		if err := s.klipper.RunGcode(cmd); err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "command": cmd})
	})

	// Run KAMP-style Adaptive Bed Mesh now (or 7x7 High-Res full bed mesh)
	mux.HandleFunc("/opens1/mesh/adaptive", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			Filename  string  `json:"filename"`
			MarginMM  float64 `json:"margin_mm"`
			HighRes   bool    `json:"high_res"`
			Save      bool    `json:"save"`
			HomeFirst bool    `json:"home_first"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !s.requireIdle(w) {
			return
		}

		var cmd string
		var plan map[string]any
		if body.HighRes {
			gridCmd, alg, norm := BuildGridMeshGcode(7)
			cmd = gridCmd // := here used to shadow cmd, so the button sent an empty command
			plan = map[string]any{
				"adaptive":    false,
				"high_res":    true,
				"probe_count": []int{norm, norm},
				"points":      norm * norm,
				"algorithm":   alg,
				"command":     cmd,
			}
		} else {
			fn := strings.TrimSpace(body.Filename)
			if fn == "" {
				st := s.klipper.GetStatusSnapshot()
				if ps, ok := st["print_stats"].(map[string]any); ok {
					fn = strings.TrimSpace(toString(ps["filename"]))
				}
			}
			if fn == "" {
				if files := s.listGcodeFiles(); len(files) > 0 {
					fn = files[0].Path
				}
			}
			var fp PrintFootprint
			if fn != "" {
				if full, clean, err := s.safeGcodePath(fn); err == nil {
					fp = ParseGcodeFootprintCached(full, clean)
				}
			}
			cmd, plan = BuildAdaptiveMeshPlan(fp, s.settings.Get().MeshGridSize)
		}

		log.Printf("[mesh] executing: %s", strings.ReplaceAll(cmd, "\n", " ; "))
		err := s.runTask("Bed leveling", "Measuring the bed", false, func() (string, error) {
			if err := s.levelNow(cmd, body.Save); err != nil { // always homes first
				return "", err
			}
			if body.HighRes {
				return "The whole bed is measured. " + s.bedVerdict(), nil
			}
			return "The area of the last file is measured. " + s.bedVerdict(), nil
		})
		if err != nil {
			s.writeError(w, http.StatusConflict, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true, "plan": plan, "script": cmd})
	})

	// Configure and/or run full-bed Bed Mesh Heightmap grid: 5x5, 6x6, 7x7, 8x8, or 9x9
	mux.HandleFunc("/opens1/mesh/grid", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			sz := s.settings.Get().MeshGridSize
			cmd, alg, norm := BuildGridMeshGcode(sz)
			s.writeJSON(w, http.StatusOK, map[string]any{
				"size":      norm,
				"points":    norm * norm,
				"algorithm": alg,
				"command":   cmd,
			})
			return
		}
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "GET or POST required")
			return
		}
		var body struct {
			Size      int  `json:"size"`
			RunNow    bool `json:"run_now"`
			HomeFirst bool `json:"home_first"`
			Save      bool `json:"save"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if body.RunNow && !s.requireIdle(w) {
			return
		}
		cmd, alg, norm := BuildGridMeshGcode(body.Size)
		s.settings.Update(func(cfg *OpenS1Settings) { cfg.MeshGridSize = norm })
		_ = ApplyMeshGridToConfig(s.printerCfg, norm)

		if body.RunNow {
			if err := s.startLeveling(norm); err != nil { // always homes first and saves
				s.writeError(w, http.StatusConflict, err.Error())
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "size": norm, "points": norm * norm, "algorithm": alg, "started": true,
			})
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "size": norm, "points": norm * norm, "algorithm": alg, "command": cmd,
			"message": fmt.Sprintf("Bed mesh grid set to %dx%d (%d pts, %s)", norm, norm, norm*norm, alg),
		})
	})
}
