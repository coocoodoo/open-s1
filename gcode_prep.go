package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// G-code preparation for the Kobra S1 engine (gklib).
//
// Facts below were read from gklib 2.7.3.7:
//   - Lines from a print file only run if they start with G, M or T, or with an entry of
//     [virtual_sdcard] white_lists. Everything else (PRINT_START, WIPE_NOZZLE, SET_FAN_SPEED...)
//     is dropped without any message.
//   - FilamentHub.check_ready rejects a file with error 10011901 "The device cannot parse the
//     file" when the ACE hub is active, the file has no T command, the loaded filament is
//     unknown and there is no "<print>.acm" slot mapping. The stock cloud daemon used to write
//     that mapping for every OrcaSlicer upload, so OpenS1 has to do it now.
//   - G9111 is the stock start sequence: heat, wipe, home, auto Z-offset, load bed mesh.

const gcodePreparedMarker = "; OPENS1_PREPARED"

// Fallback for [virtual_sdcard] white_lists when printer.cfg cannot be read.
var defaultSDWhitelist = []string{
	"SNAPSHOT", "SET_VELOCITY_LIMIT", "SET_PRESSURE_ADVANCE", "SAVE_GCODE_STATE",
	"RESTORE_GCODE_STATE", "TUNING_TOWER", "SHAPER_CALIBRATE", "EXCLUDE_OBJECT",
	"TEST_HUB", "CUT_FILAMENT",
}

type GcodeAnalysis struct {
	Slicer         string         `json:"slicer,omitempty"`
	NozzleDiameter float64        `json:"nozzle_diameter,omitempty"`
	FilamentTypes  []string       `json:"filament_types,omitempty"`
	FilamentColors [][3]int       `json:"filament_colors,omitempty"`
	Tools          []int          `json:"tools"`
	NativeStart    bool           `json:"native_start"`
	StartMacro     string         `json:"start_macro,omitempty"`
	EndMacro       string         `json:"end_macro,omitempty"`
	NozzleTemp     float64        `json:"nozzle_temp"`
	NozzleTemps    []float64      `json:"nozzle_temps,omitempty"` // per filament, from the slicer
	BedTemp        float64        `json:"bed_temp"`
	Ignored        map[string]int `json:"ignored,omitempty"`
	Prepared       bool           `json:"prepared"`
	FlowRatios     []float64      `json:"flow_ratios,omitempty"` // per filament, from the slicer
	SetsPressure   bool           `json:"sets_pressure"`         // the file sets its own pressure advance
	FlowTest       bool           `json:"flow_test,omitempty"`

	startLine     int  // 1-based line of the start macro
	endLine       int  // 1-based line of the end macro
	g9111Line     int  // 1-based line of G9111
	homeLine      int  // 1-based line of the first G28
	hotLine       int  // 1-based line of the first M109 that reaches extrusion temperature
	firstExtrude  int  // 1-based line of the first printing move
	absExtrusion  bool // extrusion mode in effect at the start macro
	firstTool     int  // the filament the file selects first, counted from 1; 0 when it selects none
	startNozzle   float64
	startBed      float64
	cfgNozzleTemp float64
	cfgBedTemp    float64
	cmdNozzleTemp float64
	cmdBedTemp    float64
}

var (
	reMacroParam = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*=\s*"?([^"\s]+)"?`)
	reHexColor   = regexp.MustCompile(`#?([0-9A-Fa-f]{6})`)
	reSParam     = regexp.MustCompile(`\bS([0-9]*\.?[0-9]+)`)

	startMacros = map[string]bool{"PRINT_START": true, "START_PRINT": true, "PRINT_BEGIN": true}
	endMacros   = map[string]bool{"PRINT_END": true, "END_PRINT": true}

	nozzleParamKeys = []string{"EXTRUDER", "EXTRUDER_TEMP", "EXTRUDERTEMP", "HOTEND", "HOTEND_TEMP", "NOZZLE", "NOZZLE_TEMP", "TOOL_TEMP"}
	bedParamKeys    = []string{"BED", "BED_TEMP", "BEDTEMP"}
)

// loadSDWhitelist reads [virtual_sdcard] white_lists from printer.cfg.
func loadSDWhitelist(cfgPath string) []string {
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return defaultSDWhitelist
	}
	var out []string
	inSection, inList := false, false
	for _, raw := range strings.Split(string(b), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			inSection = strings.HasPrefix(strings.ToLower(line), "[virtual_sdcard]")
			inList = false
			continue
		}
		if !inSection {
			continue
		}
		indented := strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")
		if inList && indented {
			out = append(out, strings.ToUpper(strings.Trim(line, ", ")))
			continue
		}
		inList = strings.HasPrefix(strings.ToLower(line), "white_lists")
	}
	if len(out) == 0 {
		return defaultSDWhitelist
	}
	return out
}

func sdLineRuns(upper string, whitelist []string) bool {
	switch upper[0] {
	case 'G', 'M', 'T':
		return true
	}
	for _, w := range whitelist {
		if w != "" && strings.HasPrefix(upper, w) {
			return true
		}
	}
	return false
}

// parseToolCommand returns the index of a bare tool-select line such as "T0" or "T2 ; swap".
func parseToolCommand(line string) (int, bool) {
	if len(line) < 2 || line[0] != 'T' {
		return 0, false
	}
	if i := strings.IndexByte(line, ';'); i >= 0 {
		line = line[:i]
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil || n < 0 || n > 63 {
		return 0, false
	}
	return n, true
}

func firstFloat(s string) float64 {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, ",; "); i >= 0 {
		s = s[:i]
	}
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

// AnalyzeGcode reads the whole file once and records everything the S1 needs to know about it.
func AnalyzeGcode(path string, whitelist []string) (*GcodeAnalysis, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	a := &GcodeAnalysis{Ignored: map[string]int{}, absExtrusion: true}
	tools := map[int]bool{}
	abs := true
	n := 0

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 256*1024), 4*1024*1024)
	for sc.Scan() {
		n++
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		if raw[0] == ';' {
			a.readComment(string(raw))
			continue
		}
		// Fast path: plain moves are almost the whole file.
		if raw[0] == 'G' && len(raw) > 2 && (raw[1] == '1' || raw[1] == '0' || raw[1] == '2' || raw[1] == '3') && raw[2] == ' ' {
			if a.firstExtrude == 0 && raw[1] != '0' {
				if m := reMoveE.FindSubmatch(raw); m != nil && (reMoveX.Match(raw) || reMoveY.Match(raw)) {
					if e, _ := strconv.ParseFloat(string(m[1]), 64); e > 0 {
						a.firstExtrude = n
					}
				}
			}
			continue
		}

		line := string(raw)
		upper := strings.ToUpper(line)
		word := upper
		if i := strings.IndexAny(word, " \t;"); i >= 0 {
			word = word[:i]
		}
		if t, ok := parseToolCommand(upper); ok {
			tools[t] = true
			if a.firstTool == 0 {
				a.firstTool = t + 1
			}
			continue
		}
		switch word {
		case "SET_PRESSURE_ADVANCE", "M900":
			a.SetsPressure = true
		case "M82":
			abs = true
		case "M83":
			abs = false
		case "G28":
			if a.homeLine == 0 {
				a.homeLine = n
			}
		case "G9111":
			a.NativeStart = true
			if a.g9111Line == 0 {
				a.g9111Line = n
			}
			a.readTemps(upper, []string{"EXTRUDERTEMP"}, []string{"BEDTEMP"})
		case "M104", "M109":
			if m := reSParam.FindStringSubmatch(upper); m != nil {
				v, _ := strconv.ParseFloat(m[1], 64)
				if v >= 170 {
					if a.cmdNozzleTemp == 0 {
						a.cmdNozzleTemp = v
					}
					if word == "M109" && a.hotLine == 0 {
						a.hotLine = n
					}
				}
			}
		case "M140", "M190":
			if m := reSParam.FindStringSubmatch(upper); m != nil && a.cmdBedTemp == 0 {
				a.cmdBedTemp, _ = strconv.ParseFloat(m[1], 64)
			}
		}
		if sdLineRuns(upper, whitelist) {
			continue
		}
		if startMacros[word] && a.StartMacro == "" {
			a.StartMacro = line
			a.startLine = n
			a.absExtrusion = abs
			a.readTemps(upper, nozzleParamKeys, bedParamKeys)
			continue
		}
		if endMacros[word] {
			a.EndMacro = line
			a.endLine = n
			continue
		}
		if len(a.Ignored) < 40 || a.Ignored[word] > 0 {
			a.Ignored[word]++
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("could not read G-code: %w", err)
	}

	for t := range tools {
		a.Tools = append(a.Tools, t)
	}
	sort.Ints(a.Tools)
	if a.Tools == nil {
		a.Tools = []int{}
	}
	a.NozzleTemp = firstPositive(a.startNozzle, a.slicerTemp(a.startTool()), a.cfgNozzleTemp, a.cmdNozzleTemp)
	a.BedTemp = firstPositive(a.startBed, a.cfgBedTemp, a.cmdBedTemp)
	return a, nil
}

// startTool is the filament a file begins with.
func (a *GcodeAnalysis) startTool() int {
	if a.firstTool > 0 {
		return a.firstTool - 1
	}
	if len(a.Tools) > 0 {
		return a.Tools[0]
	}
	return 0
}

// slicerTemp is the nozzle temperature the slicer set for a filament, 0 when the file does not say.
func (a *GcodeAnalysis) slicerTemp(tool int) float64 {
	if tool >= 0 && tool < len(a.NozzleTemps) {
		return a.NozzleTemps[tool]
	}
	return 0
}

// toolTemp is the nozzle temperature a filament of the file is printed at. For the filament the
// print begins with it is what the start of the print heats to; a file with PLA and PETG has
// another one for each.
func (a *GcodeAnalysis) toolTemp(tool int) float64 {
	if tool != a.startTool() {
		if v := a.slicerTemp(tool); v >= 170 && v <= 320 {
			return v
		}
	}
	return a.NozzleTemp
}

// hottestTemp is the highest nozzle temperature of the filaments in the file: whichever of them
// is left in the nozzle after the print, it melts at this.
func (a *GcodeAnalysis) hottestTemp() float64 {
	hot := a.NozzleTemp
	for _, t := range a.Tools {
		hot = max(hot, a.toolTemp(t))
	}
	return hot
}

func firstPositive(vals ...float64) float64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func (a *GcodeAnalysis) readTemps(upper string, nozzleKeys, bedKeys []string) {
	params := map[string]string{}
	for _, m := range reMacroParam.FindAllStringSubmatch(upper, -1) {
		params[m[1]] = m[2]
	}
	pick := func(keys []string) float64 {
		for _, k := range keys {
			if v, err := strconv.ParseFloat(params[k], 64); err == nil && v > 0 {
				return v
			}
		}
		return 0
	}
	if v := pick(nozzleKeys); v > 0 {
		a.startNozzle = v
	}
	if v := pick(bedKeys); v > 0 {
		a.startBed = v
	}
}

func (a *GcodeAnalysis) readComment(line string) {
	if strings.HasPrefix(line, gcodePreparedMarker) {
		a.Prepared = true
		return
	}
	if strings.HasPrefix(line, flowTestMarker) {
		a.FlowTest = true
		return
	}
	if strings.HasPrefix(line, "; generated by ") && a.Slicer == "" {
		a.Slicer = strings.TrimSpace(strings.TrimPrefix(line, "; generated by "))
		return
	}
	// Slicer settings are always "; key = value"; skip the many other comments cheaply.
	eq := strings.IndexByte(line, '=')
	if eq < 3 || len(line) > 8192 {
		return
	}
	key := strings.TrimSpace(line[1:eq])
	val := strings.TrimSpace(line[eq+1:])
	switch key {
	case "nozzle_diameter":
		a.NozzleDiameter = firstFloat(val)
	case "filament_type":
		a.FilamentTypes = nil
		for _, p := range strings.Split(val, ";") {
			a.FilamentTypes = append(a.FilamentTypes, strings.Trim(strings.TrimSpace(p), `"`))
		}
	case "filament_colour":
		a.FilamentColors = parseHexColors(val)
	case "filament_flow_ratio":
		a.FlowRatios = nil
		for _, p := range strings.Split(val, ",") {
			a.FlowRatios = append(a.FlowRatios, firstFloat(p))
		}
	case "nozzle_temperature_initial_layer", "first_layer_temperature":
		if v := firstFloat(val); v > 0 {
			a.cfgNozzleTemp = v
			a.NozzleTemps = nil
			for _, p := range strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == ';' }) {
				a.NozzleTemps = append(a.NozzleTemps, firstFloat(p))
			}
		}
	case "first_layer_bed_temperature", "bed_temperature_initial_layer_single":
		if v := firstFloat(val); v > 0 {
			a.cfgBedTemp = v
		}
	}
}

func parseHexColors(val string) [][3]int {
	var out [][3]int
	for _, p := range strings.Split(val, ";") {
		m := reHexColor.FindStringSubmatch(p)
		if m == nil {
			out = append(out, [3]int{255, 255, 255})
			continue
		}
		v, _ := strconv.ParseUint(m[1], 16, 32)
		out = append(out, [3]int{int(v >> 16 & 255), int(v >> 8 & 255), int(v & 255)})
	}
	return out
}

// Purge line taken from Anycubic's own Kobra S1 profile (same for the 0.4 and 0.6 mm nozzle),
// printed slower because the generic profiles do not lower the acceleration first.
var nativePurgeLine = []string{
	"G90",
	"M83",
	"G1 Z0.50 F900",
	"G1 X89.365 Y255 F18000",
	"G1 Z0.25 F900",
	"G1 E1.4 F2400",
	"G1 X158.835 Y255 E3.72454 F1800",
	"G1 X158.835 Y255.45 E0.0252",
	"G1 X89.365 Y255.45 E3.72454",
	"G1 X89.365 Y255.02 E0.02305",
	"G1 Z0.5 F600",
	"G92 E0",
}

// The heaters go off before the head moves away: on a part that reaches the top of the printer
// the lift is refused, the engine stops there, and whatever came after it was never done.
var nativeEndSequence = []string{
	"G92 E0",
	"M83",
	"G1 E-2 F3000",
	"M140 S0",
	"M104 S0",
	"G91",
	"G1 Z2 F900",
	"G90",
	"G1 X44 F12000",
	"G1 Y270",
	"M106 P1 S0",
	"M106 P2 S0",
	"M106 P3 S0",
	"M84",
}

// PrepareGcode rewrites a file in place (via a temp file) when the engine could not print it
// as sliced. It returns a short description of each change; no changes means no write.
func PrepareGcode(path string, a *GcodeAnalysis, needTool bool) ([]string, error) {
	needTool = needTool && len(a.Tools) == 0
	replace := map[int][]string{}
	insertAfter := map[int][]string{}
	var notes []string

	if a.StartMacro != "" && !a.NativeStart {
		if a.NozzleTemp < 170 || a.NozzleTemp > 320 {
			return nil, fmt.Errorf("cannot start: the file calls %q but no usable nozzle temperature was found in it", a.StartMacro)
		}
		if a.BedTemp < 0 || a.BedTemp > 120 {
			return nil, fmt.Errorf("cannot start: bed temperature %.0f is outside 0-120", a.BedTemp)
		}
		block := []string{
			gcodePreparedMarker + " start: replaces " + a.StartMacro,
			fmt.Sprintf("G9111 bedTemp=%.0f extruderTemp=%.0f", a.BedTemp, a.NozzleTemp),
			"M117",
		}
		if needTool {
			block = append(block, "T0")
			needTool = false
			notes = append(notes, "added the missing T0 spool selection")
		}
		block = append(block, nativePurgeLine...)
		if a.absExtrusion {
			block = append(block, "M82")
		}
		replace[a.startLine] = block
		notes = append(notes, "replaced the "+strings.Fields(a.StartMacro)[0]+" macro with the Kobra S1 start sequence")
	}
	if needTool {
		// Select the spool once the nozzle is hot and homed, before anything is printed.
		anchor := a.g9111Line
		if anchor == 0 && a.homeLine > 0 && a.hotLine > 0 {
			anchor = max(a.homeLine, a.hotLine)
		}
		if anchor > 0 && (a.firstExtrude == 0 || anchor < a.firstExtrude) {
			insertAfter[anchor] = []string{gcodePreparedMarker + " spool selection", "T0"}
			notes = append(notes, "added the missing T0 spool selection")
		}
	}
	if a.EndMacro != "" {
		replace[a.endLine] = append([]string{gcodePreparedMarker + " end: replaces " + a.EndMacro}, nativeEndSequence...)
		notes = append(notes, "replaced the "+strings.Fields(a.EndMacro)[0]+" macro with the Kobra S1 end sequence")
	}
	if len(notes) == 0 {
		return nil, nil
	}
	return notes, rewriteGcodeLines(path, replace, insertAfter)
}

func rewriteGcodeLines(path string, replace, insertAfter map[int][]string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".prepare_*.tmp")
	if err != nil {
		return fmt.Errorf("cannot prepare file: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op after the rename

	r := bufio.NewReaderSize(in, 256*1024)
	w := bufio.NewWriterSize(tmp, 256*1024)
	emit := func(lines []string) {
		for _, l := range lines {
			w.WriteString(l)
			w.WriteByte('\n')
		}
	}
	for n := 1; ; n++ {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			if block, ok := replace[n]; ok {
				emit(block)
			} else {
				w.Write(line)
				if extra, ok := insertAfter[n]; ok {
					if line[len(line)-1] != '\n' {
						w.WriteByte('\n')
					}
					emit(extra)
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			tmp.Close()
			return rerr
		}
	}
	// bufio.Writer keeps the first write error, so checking Flush covers a full disk.
	if err := w.Flush(); err != nil {
		tmp.Close()
		return fmt.Errorf("cannot prepare file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	in.Close()
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	_ = os.Chmod(path, 0644)
	_ = os.Chtimes(path, st.ModTime(), st.ModTime()) // keep the file list order
	return nil
}

// =============================================================================
// ACE slot mapping
// =============================================================================

type AceSlot struct {
	Index  int    `json:"index"` // hub*4 + slot
	Status string `json:"status"`
	Type   string `json:"type"`
	Color  [3]int `json:"color"`
	Loaded bool   `json:"loaded"`
}

func (s AceSlot) label() string {
	t := s.Type
	if t == "" {
		t = "unknown material"
	}
	return fmt.Sprintf("slot %d (%s)", s.Index+1, t)
}

// Statuses that mean "there is filament in this slot" (same list the stock daemon used).
var aceSlotHasFilament = map[string]bool{
	"ready": true, "feeding": true, "preloading": true, "preload": true,
	"assisting": true, "rollback": true, "rollback_assisting": true,
}

func truthy(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != "" && x != "0" && !strings.EqualFold(x, "false")
	}
	return toFloat(v) != 0
}

// parseCurrentFilament understands the engine's "hub-slot" string, for example "0-2".
func parseCurrentFilament(v any) int {
	if s := strings.TrimSpace(toString(v)); s != "" {
		hub, slot, ok := strings.Cut(s, "-")
		if !ok {
			if n, err := strconv.Atoi(s); err == nil && n >= 0 {
				return n
			}
			return -1
		}
		h, err1 := strconv.Atoi(hub)
		i, err2 := strconv.Atoi(slot)
		if err1 == nil && err2 == nil && h >= 0 && i >= 0 {
			return h*4 + i
		}
	}
	return -1
}

// aceSlots returns the hub's slots and whether prints are fed from it (not the external spool).
func aceSlots(status map[string]any) ([]AceSlot, bool) {
	fh, _ := status["filament_hub"].(map[string]any)
	hubs, _ := fh["filament_hubs"].([]any)
	if len(hubs) == 0 || truthy(fh["ext_spool"]) {
		return nil, false
	}
	current := parseCurrentFilament(fh["current_filament"])
	var out []AceSlot
	for hi, h := range hubs {
		hub, _ := h.(map[string]any)
		hubID := hi
		if v, ok := hub["id"]; ok {
			hubID = int(toFloat(v))
		}
		slots, _ := hub["slots"].([]any)
		for si, raw := range slots {
			m, _ := raw.(map[string]any)
			idx := si
			if v, ok := m["index"]; ok {
				idx = int(toFloat(v))
			}
			s := AceSlot{
				Index:  hubID*4 + idx,
				Status: strings.ToLower(toString(m["status"])),
				Type:   strings.TrimSpace(toString(m["type"])),
			}
			if c, ok := m["color"].([]any); ok && len(c) >= 3 {
				s.Color = [3]int{int(toFloat(c[0])), int(toFloat(c[1])), int(toFloat(c[2]))}
			}
			s.Loaded = s.Index == current
			out = append(out, s)
		}
	}
	return out, len(out) > 0
}

// baseMaterial maps "PLA+", "PLA Silk" and "PETG-CF" to the material they print like.
func baseMaterial(t string) string {
	t = strings.ToUpper(strings.TrimSpace(t))
	if i := strings.IndexAny(t, " +-_/"); i > 0 {
		t = t[:i]
	}
	if t == "?" || t == "UNKNOWN" {
		return ""
	}
	return t
}

// filler is what is mixed into a filament: "GF" for ABS-GF, nothing for PLA+. It wears out nozzles and
// prints differently.
func filler(t string) string {
	t = strings.ToUpper(t)
	for _, f := range []string{"GF", "CF", "WOOD", "METAL", "GLOW", "MARBLE"} {
		if strings.Contains(t, f) {
			return f
		}
	}
	return ""
}

func colorDistance(a, b [3]int) float64 {
	var sum float64
	for i := range a {
		d := float64(a[i] - b[i])
		sum += d * d
	}
	return math.Sqrt(sum)
}

// MapToolsToSlots chooses an ACE slot for each tool the file uses. Explicit choices win.
// It refuses to print a known material from a slot known to hold something else.
func MapToolsToSlots(a *GcodeAnalysis, slots []AceSlot, chosen map[int]int) (map[int]int, error) {
	tools := a.Tools
	if len(tools) == 0 {
		tools = []int{0}
	}
	bySlot := map[int]AceSlot{}
	var filled []AceSlot
	for _, s := range slots {
		bySlot[s.Index] = s
		if aceSlotHasFilament[s.Status] || s.Loaded {
			filled = append(filled, s)
		}
	}
	if len(filled) == 0 {
		return nil, fmt.Errorf("the ACE Pro is connected but every slot is empty: load a spool, or unplug the ACE to print from the external spool")
	}

	out := map[int]int{}
	used := map[int]bool{}
	for _, t := range tools {
		if idx, ok := chosen[t]; ok {
			s, exists := bySlot[idx]
			if !exists || !(aceSlotHasFilament[s.Status] || s.Loaded) {
				return nil, fmt.Errorf("ACE slot %d has no filament", idx+1)
			}
			out[t] = idx
			used[idx] = true
		}
	}
	for _, t := range tools {
		if _, done := out[t]; done {
			continue
		}
		want := ""
		if t < len(a.FilamentTypes) {
			want = baseMaterial(a.FilamentTypes[t])
		}
		best, bestCost := -1, math.Inf(1)
		for _, s := range filled {
			have := baseMaterial(s.Type)
			if want != "" && have != "" && want != have {
				continue
			}
			cost := 0.0
			switch {
			case want != have:
				cost += 190 // material not set on this slot
			case t < len(a.FilamentTypes) && filler(a.FilamentTypes[t]) != filler(s.Type):
				cost += 120 // ABS-GF for ABS: only when there is no ABS, whatever the color and what is loaded
			}
			if t < len(a.FilamentColors) && have != "" {
				cost += colorDistance(a.FilamentColors[t], s.Color) / 441 * 50
			}
			if s.Loaded && len(tools) == 1 {
				cost -= 60 // avoid a needless filament swap
			}
			if used[s.Index] {
				cost += 500
			}
			if cost < bestCost {
				best, bestCost = s.Index, cost
			}
		}
		if best < 0 {
			var have []string
			for _, s := range filled {
				have = append(have, s.label())
			}
			return nil, &SlotMismatchError{Material: want, Tool: t, Have: strings.Join(have, ", ")}
		}
		out[t] = best
		used[best] = true
	}
	return out, nil
}

// SlotMismatchError lets the UI offer a manual slot choice instead of a dead end.
type SlotMismatchError struct {
	Material string
	Tool     int
	Have     string
}

func (e *SlotMismatchError) Error() string {
	return fmt.Sprintf("this file needs %s but the ACE has %s: load %s, correct the slot's material, or choose a slot yourself", e.Material, e.Have, e.Material)
}

type acmItem struct {
	PaintIndex   int    `json:"paint_index"`
	PaintColor   []int  `json:"paint_color"`
	MaterialType string `json:"material_type"`
	AmsIndex     int    `json:"ams_index"`
	AmsColor     []int  `json:"ams_color"`
}

type acmFile struct {
	UseAMS  bool      `json:"use_ams"`
	Mapping []acmItem `json:"ams_box_mapping"`
}

func acmPath(gcodePath string) string {
	return strings.TrimSuffix(gcodePath, filepath.Ext(gcodePath)) + ".acm"
}

// WriteSlotMapping writes the "<print>.acm" sidecar that gklib's check_ready reads.
func WriteSlotMapping(gcodePath string, a *GcodeAnalysis, slots []AceSlot, mapping map[int]int) error {
	bySlot := map[int]AceSlot{}
	for _, s := range slots {
		bySlot[s.Index] = s
	}
	tools := make([]int, 0, len(mapping))
	for t := range mapping {
		tools = append(tools, t)
	}
	sort.Ints(tools)
	doc := acmFile{UseAMS: true}
	for _, t := range tools {
		slot := bySlot[mapping[t]]
		mat := slot.Type
		if t < len(a.FilamentTypes) && a.FilamentTypes[t] != "" {
			mat = a.FilamentTypes[t]
		}
		if mat == "" {
			mat = "PLA"
		}
		paint := slot.Color
		if t < len(a.FilamentColors) {
			paint = a.FilamentColors[t]
		}
		doc.Mapping = append(doc.Mapping, acmItem{
			PaintIndex:   t,
			PaintColor:   paint[:],
			MaterialType: mat,
			AmsIndex:     slot.Index,
			AmsColor:     append([]int(nil), slot.Color[:]...),
		})
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	// In one step and through to the flash memory: the engine reads it when the print starts,
	// and again when a print goes on after a power cut.
	return writeFileAtomic(acmPath(gcodePath), b)
}

// =============================================================================
// Engine error messages
// =============================================================================

var engineErrorHints = []struct{ match, hint string }{
	{"cannot parse the file", "The ACE Pro is active and the printer could not tell which spool to use. Load a spool or choose a slot, then start again."},
	{"does not contain the t command", "The file has no spool selection (T command). Start it from OpenS1 so the slot can be filled in."},
	{"nozzle size of the gcode file is inconsistent", "The file was sliced for a different nozzle size than the one set on the printer. Re-slice it, or change the nozzle size under Calibration."},
	{"nozzle diameter mismatch", "The file was sliced for a different nozzle size than the one set on the printer. Re-slice it, or change the nozzle size under Calibration."},
	{"exceeds the device move out of range", "Part of the model is outside the printable area. Re-slice with the Kobra S1 profile (250 x 250 x 250 mm)."},
	{"filament hub is empty", "Every ACE slot is empty. Load a spool first."},
	{"not enough filaments in filament hub", "The file uses more colours than there are loaded ACE slots."},
	{"sd busy", "Another print is still active."},
	{"must home", "The printer has to home first."},
	{"extruder must heat up first", "The nozzle is too cold to move filament. Heat it first."},
	{"filament is tangled", "The spool is tangled. Free the filament, then resume."},
	{"filament is stuck", "The filament is not moving. Check for a clog or a blocked tube, then resume."},
	{"filament is runout", "The spool ran out. Load a new one, then resume."},
}

// ExplainEngineError adds a plain-language hint to errors the engine words badly.
func ExplainEngineError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimPrefix(err.Error(), "klipper error: ")
	low := strings.ToLower(msg)
	for _, h := range engineErrorHints {
		if strings.Contains(low, h.match) {
			return h.hint + " (printer said: " + msg + ")"
		}
	}
	return msg
}
