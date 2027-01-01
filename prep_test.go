package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeEngine enforces the same rules as gklib's FilamentHub.check_ready and SD worker.
type fakeEngine struct {
	hubError string // what TEST_HUB answers
	hangs    int    // how many more restarts end with an engine that only answers questions
	hung     bool
	silent   bool // it does not even answer questions then
	gone     bool // nobody listens until it is started anew
	kills    int
	shutdown bool // the boards want a reset after the program was ended
	conns    []net.Conn
	cut      bool // CUT_FILAMENT came before
	mu       sync.Mutex
	status   map[string]any
	gcodeDir string
	scripts  []string
	calls    []KlipperRequest
	record   map[string]any // what the engine saved before a power cut
	cfg      string         // printer.cfg, read when the engine starts

	// flow measurement, as in the engine: after a success M900 sets the measured value
	flowRuns []float64 // results of the next runs; 0 = failed
	dynamic  bool      // enable_dyna_PA: a success is not reported
	measured float64
	refuse   string              // a command that fails
	onScript func(script string) // called when a script comes in, with the engine locked
	shaper   string              // what SHAPER_CALIBRATE recommends, in Hz
	stuck    bool                // the ACE cannot move the filament
	assisted []bool              // for each flow measurement: did the ACE push the filament along?
	jobSlots []int               // slots loaded by calibration jobs
	mute     bool                // does not report the flow factor
	busy     chan struct{}       // until it is closed the engine is changing the filament: M900 waits

	maps           []float64 // height at the homing point in the next bed maps
	flush          float64   // filament_hub/get_config, when it is set
	homed          string
	touches        int
	pressed        bool // below the plate
	presses        int
	deaf           bool // touches, but does not say where
	offset         float64
	coolStep       float64 // degrees per look at the status; 0 = at once
	cooledInTheAir bool

	// The plate as the real printer has it, see bedLocked. nil: no map is kept and a touch tells nothing.
	bed     func(x, y float64) float64 // its height, 0 at the homing point
	x, y, z float64                    // where the engine thinks the head is
	blob    float64                    // mm of plastic under the nozzle: homing sets zero that much too high
	shift   float64                    // the engine's height minus the real one

	// Bed maps as the real printer keeps them, tried there on 2026-12-28, see bed_area.go.
	area    *meshArea // what the file of the running job says about its first layer
	kept    string    // the name of the map that was loaded last; it stays when the map is put aside
	noArea  bool      // this engine does not go by the file and always measures its whole grid
	ownEnds bool      // this engine drops a helper job of Open S1 right after it took it
	endCuts int       // jobs that ended with filament in the toolhead: the engine cuts it then

	restarts int
}

var reToolLine = regexp.MustCompile(`(?m)^T\d+`)

func (e *fakeEngine) startPrint(script string) string {
	name := strings.Trim(strings.TrimPrefix(script, "SDCARD_PRINT_FILE FILENAME="), `"`)
	full := filepath.Join(e.gcodeDir, name)
	b, err := os.ReadFile(full)
	if err != nil {
		return "Gcode file is not exist"
	}
	if _, active := aceSlots(e.status); active && !reToolLine.Match(b) {
		if _, err := os.Stat(acmPath(full)); err != nil {
			return "The device cannot parse the file"
		}
	}
	// The engine reads what the file says about its first layer, and nothing else tells it an area.
	found := map[string][2]float64{}
	for _, m := range reFileArea.FindAllStringSubmatch(string(b), -1) {
		x, _ := strconv.ParseFloat(m[2], 64)
		y, _ := strconv.ParseFloat(m[3], 64)
		found[m[1]] = [2]float64{x, y}
	}
	if e.area = nil; len(found) == 4 {
		lo, hi := found["first_layer_print_min"], found["first_layer_print_max"]
		e.area = &meshArea{lo[0], lo[1], hi[0], hi[1]}
	}
	return ""
}

var reFileArea = regexp.MustCompile(`(?m)^; (print_bed_min|print_bed_max|first_layer_print_min|first_layer_print_max) = ([-\d.]+),([-\d.]+)$`)

// profileLocked is a bed map the engine has saved under a name.
func (e *fakeEngine) profileLocked(name string) map[string]any {
	bm, _ := e.status["bed_mesh"].(map[string]any)
	profs, _ := bm["profiles"].(map[string]any)
	p, _ := profs[name].(map[string]any)
	return p
}

// jobEndLocked is what the engine does when a job ends, cancelled or not: heaters and motors off,
// and the map of the whole bed is loaded again.
func (e *fakeEngine) jobEndLocked() {
	e.area = nil
	e.setLocked("extruder", "target", 0.0)
	e.setLocked("heater_bed", "target", 0.0)
	if e.bed != nil {
		e.homed = ""
		e.setLocked("toolhead", "homed_axes", "")
		if e.profileLocked("default") != nil {
			e.bedLocked("BED_MESH_PROFILE LOAD=default")
		}
	}
}

func (e *fakeEngine) serve(c net.Conn) {
	defer c.Close()
	e.mu.Lock()
	e.conns = append(e.conns, c)
	gone := e.gone
	e.mu.Unlock()
	if gone {
		return
	}
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadBytes(klipperETX)
		if err != nil {
			return
		}
		var req KlipperRequest
		if json.Unmarshal(bytes.TrimSuffix(line, []byte{klipperETX}), &req) != nil {
			continue
		}
		e.mu.Lock()
		e.calls = append(e.calls, req)
		var result any = map[string]any{}
		failure := ""
		switch req.Method {
		case "filament_hub/set_filament_info": // the engine keeps it and shows it from then on
			c, _ := req.Params["color"].(map[string]any)
			e.changeSlotLocked(int(toFloat(req.Params["index"])), map[string]any{"type": req.Params["type"], "color": []any{c["R"], c["G"], c["B"]}})
		case "info":
			if e.hung && e.silent {
				e.mu.Unlock()
				continue
			}
			result = map[string]any{"state": "ready"}
			if e.shutdown && e.kills > 0 {
				result = map[string]any{"state": "shutdown"}
			}
		case "objects/query":
			if ext, _ := e.status["extruder"].(map[string]any); e.coolStep > 0 && toFloat(ext["temperature"]) > toFloat(ext["target"]) {
				e.setLocked("extruder", "temperature", math.Max(toFloat(ext["temperature"])-e.coolStep, toFloat(ext["target"])))
				if !e.pressed && toFloat(ext["temperature"]) < 150 {
					e.cooledInTheAir = true
				}
			}
			result = map[string]any{"eventtime": 1.0, "status": e.status}
		case "gcode/firmware_restart":
			b, _ := os.ReadFile(e.cfg)
			e.dynamic = strings.Contains(strings.ToLower(string(b)), "enable_dyna_pa: true")
			e.measured = 0
			e.restarts++
			if e.kills > 0 {
				e.shutdown = false
			}
			e.restartLocked()
		case "filament_hub/get_config":
			if e.flush > 0 {
				result = map[string]any{"auto_refill": 1, "flush_multiplier": e.flush}
			}
		case "filament_hub/set_config":
			if v, ok := req.Params["flush_multiplier"]; ok {
				e.flush = toFloat(v)
			}
		case "print/query_resume_print":
			if e.hung {
				e.mu.Unlock()
				continue
			}
			if e.record == nil {
				failure = "Print record does not exist"
			} else {
				result = e.record
			}
		case "gcode/script":
			if e.hung {
				e.mu.Unlock()
				continue
			}
			script := req.Params["script"].(string)
			e.scripts = append(e.scripts, script)
			if e.onScript != nil {
				e.onScript(script)
			}
			if e.busy != nil && strings.Contains(script, "M900") {
				// As the real one: it goes on answering questions, and gets to this later.
				busy, id := e.busy, req.ID
				e.mu.Unlock()
				go func() {
					<-busy
					e.mu.Lock()
					for _, l := range strings.Split(script, "\n") {
						e.flowLocked(l)
					}
					e.mu.Unlock()
					b, _ := json.Marshal(map[string]any{"id": id, "result": map[string]any{}})
					_, _ = c.Write(append(b, klipperETX))
				}()
				continue
			}
			for _, l := range strings.Split(script, "\n") {
				if strings.HasSuffix(l, "_STEALTHCHOP") {
					failure = "Error on '" + l + "': missing STEPPER" // as in the user's printer log
				}
				if e.refuse != "" && l == e.refuse {
					failure = "filament is stuck"
					break
				}
				if failure = e.filamentLocked(l); failure != "" {
					break
				}
				e.flowLocked(l)
				if pct, ok := strings.CutPrefix(l, "M220 S"); ok {
					v, _ := strconv.ParseFloat(pct, 64)
					e.setLocked("gcode_move", "speed_factor", v/100)
				}
			}
			if strings.HasPrefix(script, "SDCARD_RESUME_PRINT") {
				e.record = nil
			}
			if strings.HasPrefix(script, "SDCARD_PRINT_FILE") && failure == "" {
				if failure = e.startPrint(script); failure == "" {
					e.runOwnJobLocked(script)
				}
			}
		}
		resp := map[string]any{"id": req.ID, "result": result}
		if failure != "" {
			resp = map[string]any{"id": req.ID, "error": map[string]any{"message": failure}}
		}
		b, _ := json.Marshal(resp)
		e.mu.Unlock()
		_, _ = c.Write(append(b, klipperETX))
	}
}

func (e *fakeEngine) flowLocked(line string) {
	if v, ok := strings.CutPrefix(line, "M900 K"); ok {
		k, _ := strconv.ParseFloat(v, 64)
		if e.measured > 0 {
			k = e.measured
		}
		e.setLocked("extruder", "pressure_advance", k)
	}
	if v, ok := strings.CutPrefix(line, "M221 S"); ok && !e.mute {
		f, _ := strconv.ParseFloat(v, 64)
		e.setLocked("gcode_move", "extrude_factor", f/100)
	}
	if strings.HasPrefix(line, "PA_AUTO_CALIBRATE") {
		ps, _ := e.status["print_stats"].(map[string]any)
		e.assisted = append(e.assisted, ps["state"] == "printing")
		e.measured = 0
		k := 0.0
		if len(e.flowRuns) > 0 {
			k, e.flowRuns = e.flowRuns[0], e.flowRuns[1:]
		}
		if k > 0 && !e.dynamic {
			e.measured = k
			e.setLocked("extruder", "pressure_advance", k)
		}
	}
}

// filamentLocked follows the rules of the real engine, read from its program: T works only inside a
// print, loading needs a hot nozzle and an empty toolhead, and ending a job with a heater target
// pulls the filament back.
func (e *fakeEngine) filamentLocked(line string) (failure string) {
	if e.bed != nil {
		if failure = e.bedLocked(line); failure != "" {
			return failure
		}
	}
	hub, _ := e.status["filament_hub"].(map[string]any)
	ext, _ := e.status["extruder"].(map[string]any)
	ps, _ := e.status["print_stats"].(map[string]any)
	set := func(current string, present int) {
		e.setLocked("filament_hub", "current_filament", current)
		e.setLocked("filament_hub", "filament_present", present)
	}
	var id, index int
	switch {
	case strings.HasPrefix(line, "M104 S"), strings.HasPrefix(line, "M109 S"):
		v, _ := strconv.ParseFloat(line[6:], 64)
		e.setLocked("extruder", "target", v)
		if now := toFloat(ext["temperature"]); e.coolStep > 0 && v < now {
			break // cools down with each look at it
		}
		e.setLocked("extruder", "temperature", math.Max(v, 25))
	case strings.HasPrefix(line, "M140 S"):
		v, _ := strconv.ParseFloat(line[6:], 64)
		e.setLocked("heater_bed", "target", v)
	case strings.HasPrefix(line, "FEED_FILAMENT"):
		_, _ = fmt.Sscanf(line, "FEED_FILAMENT ID=%d INDEX=%d", &id, &index)
		want := fmt.Sprintf("%d-%d", id, index)
		if toFloat(ext["temperature"]) <= 170 {
			return "extruder temperature is too low"
		}
		if truthy(hub["filament_present"]) && hub["current_filament"] != want {
			return "there is other filament in the toolhead"
		}
		if e.stuck {
			return "feed filament failed"
		}
		set(want, 1)
	case strings.HasPrefix(line, "UNWIND_"):
		if truthy(hub["filament_present"]) && toFloat(ext["temperature"]) <= 170 {
			return "extruder temperature is too low"
		}
		if e.stuck {
			e.setLocked("filament_hub", "current_filament", "")
			return ""
		}
		set("", 0)
	case strings.HasPrefix(line, "TEST_HUB"):
		_, _ = fmt.Sscanf(line[strings.Index(line, "ID="):], "ID=%d INDEX=%d", &id, &index)
		if e.hubError != "" {
			return e.hubError
		}
		if hub["current_filament"] != fmt.Sprintf("%d-%d", id, index) || !truthy(hub["filament_present"]) {
			return ""
		}
		if !e.cut || !strings.HasPrefix(line, "TEST_HUB ACTION=15") || toFloat(ext["temperature"]) <= 170 {
			return "the filament is held in the toolhead"
		}
		e.cut = false
		if !e.stuck {
			e.setLocked("filament_hub", "filament_present", 0)
		}
	case line == "CUT_FILAMENT":
		e.cut = true
	case line == "G9112": // wipes and cools down
		e.setLocked("extruder", "target", 140.0)
		e.setLocked("extruder", "temperature", 140.0)
	case strings.HasPrefix(line, "PROBE") && !strings.Contains(e.homed, "Z"):
		return "Must home before probe"
	case strings.HasPrefix(line, "SET_GCODE_OFFSET Z_ADJUST=-") && e.touches > 0:
		e.offset, _ = strconv.ParseFloat(strings.Fields(line[len("SET_GCODE_OFFSET Z_ADJUST="):])[0], 64)
		e.pressed = e.offset <= -0.15 // a touch alone cleans nothing, seen on 2026-12-27
		e.presses++
	case strings.HasPrefix(line, "SET_GCODE_OFFSET Z=") && e.touches > 0:
		e.offset, _ = strconv.ParseFloat(line[len("SET_GCODE_OFFSET Z="):], 64)
	case line == "WIPE_NOZZLE":
		e.cooledInTheAir, e.touches, e.pressed = false, 0, false // counts from here
	case strings.HasPrefix(line, "PROBE"):
		e.touches++ // stays where the sensor felt the plate, with hardly any force
	case line == "G28":
		e.homed = "XYZ"
	case strings.HasPrefix(line, "G1 ") && strings.Contains(line, "Z"):
		e.pressed = false
	case strings.HasPrefix(line, "BED_MESH_CALIBRATE") && len(e.maps) > 0 && e.bed == nil:
		e.setLocked("bed_mesh", "probed_matrix", []any{[]any{0.0, 0.0, 0.0}, []any{0.0, e.maps[0], 0.0}, []any{0.0, 0.0, 0.0}})
		e.setLocked("bed_mesh", "mesh_min", []any{5.0, 5.0})
		e.setLocked("bed_mesh", "mesh_max", []any{245.0, 245.0})
		e.maps = e.maps[1:]
	case line == "CANCEL_PRINT":
		if ps["state"] == "printing" || ps["state"] == "paused" || ps["state"] == "heating" {
			if truthy(hub["filament_present"]) {
				e.endCuts++
			}
			if toFloat(ext["target"]) > 0 {
				set("", 0)
			}
			e.setLocked("print_stats", "state", "cancelled")
			e.jobEndLocked()
		}
	}
	return ""
}

// bedLocked is the plate as the real printer has it, tried there on 2026-12-27: a touch stops where
// the plate really is and tells the height of the head, but it cannot go deeper than 4 mm below
// what the engine takes for zero. SET_KINEMATIC_POSITION only claims a height. The engine keeps
// the map it measured and loads it again when asked.
func (e *fakeEngine) bedLocked(line string) (failure string) {
	head := func(z float64) {
		e.z = z
		e.setLocked("toolhead", "position", []any{e.x, e.y, z, 0.0})
	}
	grid := func(k int) float64 { return 5 + 40*float64(k) }
	switch {
	case strings.HasPrefix(line, "G1 "):
		for _, f := range strings.Fields(line)[1:] {
			v, _ := strconv.ParseFloat(f[1:], 64)
			switch f[0] {
			case 'X':
				e.x = v
			case 'Y':
				e.y = v
			case 'Z':
				e.z = v
			}
		}
		head(e.z)
	case line == "G28", line == "G28 Z":
		e.shift = -e.blob // zero is where the plastic under the nozzle touched the plate
		e.x, e.y = 125, 125
		head(10)
		e.setLocked("toolhead", "homed_axes", "xyz")
	case line == "WIPE_NOZZLE":
		e.blob = 0
	case strings.HasPrefix(line, "SET_KINEMATIC_POSITION Z="):
		v, _ := strconv.ParseFloat(line[len("SET_KINEMATIC_POSITION Z="):], 64)
		e.shift += v - e.z
		head(v)
	case strings.HasPrefix(line, "PROBE") && strings.Contains(e.homed, "Z"):
		plate := e.bed(e.x, e.y) + e.shift
		if plate < -4 {
			head(-4)
			return "No trigger on probe after full movement"
		}
		if e.deaf {
			e.z = plate
			return ""
		}
		head(plate)
	case strings.HasPrefix(line, "BED_MESH_CALIBRATE"):
		off := 0.0 // plastic on the nozzle while it measured
		if len(e.maps) > 0 {
			off, e.maps = e.maps[0], e.maps[1:]
		}
		// The whole grid under the name "default", whatever area the command names. Only when a job
		// runs whose file says where its first layer lies, and the command asks for it, the engine
		// measures that box, with the spacing of its grid, as "adaptive". As read from its program:
		// nothing is added around the box, it is cut to the grid of the whole bed, and a box that
		// is smaller than 100 mm both ways is widened to that around its middle.
		name, x0, y0, x1, y1, nx, ny := "default", grid(0), grid(0), grid(6), grid(6), 7, 7
		ps, _ := e.status["print_stats"].(map[string]any)
		if a := e.area; a != nil && !e.noArea && strings.Contains(line, "ADAPTIVE=1") && (ps["state"] == "printing" || ps["state"] == "heating") {
			name = "adaptive"
			x0, y0, x1, y1 = math.Max(a.MinX, x0), math.Max(a.MinY, y0), math.Min(a.MaxX, x1), math.Min(a.MaxY, y1)
			if x1-x0 < 100 && y1-y0 < 100 {
				x0, x1 = (x0+x1)/2-50, (x0+x1)/2+50
				y0, y1 = (y0+y1)/2-50, (y0+y1)/2+50
			}
			count := func(span float64) int { return max(int(math.Ceil(7*span/240-1e-9)), 3) }
			if nx, ny = count(x1-x0), count(y1-y0); max(nx, ny) > 6 && min(nx, ny) < 4 {
				nx, ny = max(nx, 4), max(ny, 4)
			}
		}
		var rows []any
		for j := 0; j < ny; j++ {
			var row []any
			for i := 0; i < nx; i++ {
				x, y := x0+(x1-x0)*float64(i)/float64(nx-1), y0+(y1-y0)*float64(j)/float64(ny-1)
				row = append(row, math.Round((e.bed(x, y)+off)*1e6)/1e6)
			}
			rows = append(rows, row)
		}
		profs := map[string]any{}
		if bm, _ := e.status["bed_mesh"].(map[string]any); bm != nil {
			old, _ := bm["profiles"].(map[string]any)
			for k, v := range old {
				profs[k] = v
			}
		}
		profs[name] = map[string]any{"points": rows,
			"mesh_params": map[string]any{"min_x": x0, "max_x": x1, "min_y": y0, "max_y": y1, "x_count": float64(nx), "y_count": float64(ny)}}
		e.setLocked("bed_mesh", "profiles", profs)
		return e.bedLocked("BED_MESH_PROFILE LOAD=" + name)
	case line == "BED_MESH_CLEAR": // the engine still knows which one it was
		e.setLocked("bed_mesh", "probed_matrix", []any{})
		e.setLocked("bed_mesh", "profile_name", "")
	case strings.HasPrefix(line, "BED_MESH_PROFILE LOAD="):
		name := strings.TrimPrefix(line, "BED_MESH_PROFILE LOAD=")
		p := e.profileLocked(name)
		if p == nil {
			return "Unknown profile [" + name + "]"
		}
		par, _ := p["mesh_params"].(map[string]any)
		e.setLocked("bed_mesh", "probed_matrix", p["points"])
		e.setLocked("bed_mesh", "mesh_min", []any{par["min_x"], par["min_y"]})
		e.setLocked("bed_mesh", "mesh_max", []any{par["max_x"], par["max_y"]})
		e.setLocked("bed_mesh", "profile_name", name)
		e.kept = name
	}
	return ""
}

// runOwnJobLocked plays the small calibration file up to where it waits. Other files stay on
// standby, as the tests for prints expect.
func (e *fakeEngine) runOwnJobLocked(script string) {
	if !strings.Contains(script, ownJobFile) {
		// A print begins with G9111: it puts the bed map aside and loads the one of that name again.
		if name := nonEmpty(e.kept, "default"); e.bed != nil && e.profileLocked(name) != nil {
			e.bedLocked("BED_MESH_PROFILE LOAD=" + name)
		}
		return
	}
	b, _ := os.ReadFile(filepath.Join(e.gcodeDir, ownJobFile))
	acm, _ := os.ReadFile(acmPath(filepath.Join(e.gcodeDir, ownJobFile)))
	var doc acmFile
	_ = json.Unmarshal(acm, &doc)
	e.setLocked("print_stats", "filename", ownJobFile)
	if e.stuck || len(doc.Mapping) != 1 {
		e.setLocked("print_stats", "state", "paused")
		return
	}
	e.setLocked("print_stats", "state", "printing")
	if waits := strings.Index(string(b), "G4 "); waits >= 0 && !strings.Contains(string(b[:waits]), "\nT0\n") {
		e.setLocked("print_stats", "state", "heating") // what the engine calls a job that loads nothing
	}
	ext, _ := e.status["extruder"].(map[string]any)
	hot := toFloat(ext["temperature"]) > 170
	pos := 0
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "M109 S") { // M104 only starts heating
			hot = true
		}
		if l == "T0" && !hot { // seen on the printer on 2026-12-27
			e.setLocked("print_stats", "state", "paused")
			return
		}
		if l == "T0" {
			slot := doc.Mapping[0].AmsIndex
			e.jobSlots = append(e.jobSlots, slot)
			e.setLocked("filament_hub", "current_filament", fmt.Sprintf("%d-%d", slot/4, slot%4))
			e.setLocked("filament_hub", "filament_present", 1)
		}
		if strings.HasPrefix(l, "G4 ") {
			if e.setLocked("virtual_sdcard", "file_position", float64(pos)); e.ownEnds {
				e.setLocked("print_stats", "state", "cancelled")
				e.jobEndLocked()
			}
			return
		}
		if !strings.HasPrefix(l, "BED_MESH_CALIBRATE") { // the engine leaves that out of a file
			e.filamentLocked(l)
			e.flowLocked(l)
		}
		pos += len(l) + 1
	}
}

func (e *fakeEngine) restartLocked() {
	if e.hung = e.hangs > 0; e.hung {
		e.hangs--
	}
}

// kill is what ending the program does: the watchdog starts it anew.
func (e *fakeEngine) kill() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.kills++
	e.gone = false
	e.restartLocked()
	for _, c := range e.conns {
		c.Close()
	}
	e.conns = nil
	return nil
}

// setSlotLocked changes what a slot of the ACE does; the caller holds the lock.
func (e *fakeEngine) setSlotLocked(slot int, status string) {
	e.changeSlotLocked(slot, map[string]any{"status": status})
}

func (e *fakeEngine) changeSlotLocked(slot int, change map[string]any) {
	hub := e.status["filament_hub"].(map[string]any)["filament_hubs"].([]any)[0].(map[string]any)
	var list []any
	for i, raw := range hub["slots"].([]any) {
		m := map[string]any{}
		for k, v := range raw.(map[string]any) {
			m[k] = v
		}
		if i == slot {
			for k, v := range change {
				m[k] = v
			}
		}
		list = append(list, m)
	}
	e.setLocked("filament_hub", "filament_hubs", []any{map[string]any{"id": 0, "slots": list}})
}

// setLocked changes one status value; the caller holds the lock.
func (e *fakeEngine) setLocked(object, key string, v any) {
	next := map[string]any{}
	for k, o := range e.status {
		next[k] = o
	}
	obj := map[string]any{}
	if old, ok := next[object].(map[string]any); ok {
		for k, o := range old {
			obj[k] = o
		}
	}
	obj[key] = v
	next[object] = obj
	e.status = next
}

func (e *fakeEngine) sent() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.scripts, "\n---\n")
}

func (e *fakeEngine) lastParams(method string) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i := len(e.calls) - 1; i >= 0; i-- {
		if e.calls[i].Method == method {
			return e.calls[i].Params
		}
	}
	return nil
}

func aceStatus(current string, slots ...[2]string) map[string]any {
	var list []any
	for i, s := range slots {
		list = append(list, map[string]any{"index": i, "status": s[0], "type": s[1], "color": []any{255, 255, 255}})
	}
	return map[string]any{
		"print_stats":  map[string]any{"state": "standby"},
		"extruder":     map[string]any{"temperature": 25.0, "Nozzle_diameter": 0.6},
		"heater_bed":   map[string]any{"temperature": 60.0},
		"filament_hub": map[string]any{"ext_spool": 0, "current_filament": current, "filament_hubs": []any{map[string]any{"id": 0, "slots": list}}},
	}
}

func newTestServer(t *testing.T, status map[string]any) (*OpenS1Server, *fakeEngine, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	eng := &fakeEngine{status: status, gcodeDir: filepath.Join(dir, "gcodes")}
	if err := os.MkdirAll(eng.gcodeDir, 0755); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go eng.serve(c)
		}
	}()
	cfg := filepath.Join(dir, "printer.cfg")
	_ = os.WriteFile(cfg, []byte("[virtual_sdcard]\nwhite_lists:\n    SET_VELOCITY_LIMIT\n    EXCLUDE_OBJECT\n\n[flow_calibration]\npa_min_nozzled_comp:0.01  #note\n"), 0644)
	eng.cfg = cfg
	srv := &OpenS1Server{
		klipper: NewKlipperClient("tcp://" + ln.Addr().String()), camera: NewCameraService(), ota: NewOTAManager(dir),
		settings: NewSettingsStore(dir), metaCache: NewGcodeMetaCache(), gcodeDir: eng.gcodeDir, printerCfg: cfg, startedAt: time.Now(),
		notify: NewNotifier(dir),
	}
	srv.notices.onAdd = srv.notify.push
	srv.ws = NewWSHub(srv)
	srv.vision = NewVisionService(srv, dir)
	srv.hms = NewHMSService(srv, dir)
	srv.cal = NewCalMemory(dir)
	srv.slots = newSlotMemory(dir)
	srv.spools = newSpoolBook(dir)
	srv.pauses = newPausePlan(dir)
	srv.auth = newWebAuth(dir)
	srv.queue = newPrintList(dir)
	srv.lock = newScreenLock(dir)
	srv.outside = newOutsideDoor(srv, dir)
	srv.klipper.onScriptDone = srv.noteMesh
	srv.klipper.reconnect = 20 * time.Millisecond
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoCalibrate = false }) // see calibrate_test.go
	ctx, cancel := context.WithCancel(context.Background())
	srv.klipper.Start(ctx)
	mux := http.NewServeMux()
	srv.registerAllRoutes(mux)
	ts := httptest.NewServer(corsMiddleware(mux))
	t.Cleanup(func() { ts.Close(); cancel(); ln.Close() })
	waitFor(t, "engine status", func() bool { return len(srv.klipper.GetStatusSnapshot()) > 0 })
	return srv, eng, ts
}

// waitTask waits until nothing runs in the background and returns the message about it.
func waitTask(t *testing.T, srv *OpenS1Server) Notice {
	t.Helper()
	waitFor(t, "the task to end", func() bool { return srv.prep.snapshot()["active"] != true })
	var n *Notice
	waitFor(t, "the message", func() bool { n = srv.notices.next(false); return n != nil })
	srv.notices.confirm(n.ID)
	return *n
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func post(t *testing.T, url, body string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// Same shape as the file from the bug report: Generic Klipper Printer profile, one colour.
const genericKlipperFile = `; HEADER_BLOCK_START
; generated by OrcaSlicer 2.5.4 on 2026-12-26
; total layer number: 2
; HEADER_BLOCK_END
M190 S65
M109 S220
PRINT_START EXTRUDER=220 BED=65
G90
G21
M83 ; use relative distances for extrusion
;LAYER_CHANGE
G1 X100 Y100 F12000
G1 X120 Y100 E1.5
SET_FAN_SPEED FAN=box_fan SPEED=0.5
G1 X120 Y120 E1.5
PRINT_END
; filament_type = PLA
; filament_colour = #FF0000
; nozzle_diameter = 0.6
; nozzle_temperature_initial_layer = 220
`

const reportedName = "Twisted-vase_0.2mm_PLA_Generic Klipper Printer_4h33m.gcode"

func writeGcode(t *testing.T, e *fakeEngine, name, content string) string {
	t.Helper()
	p := filepath.Join(e.gcodeDir, name)
	if err := os.WriteFile(p, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReportedPrintIsRejectedRawAndStartsAfterPreparation(t *testing.T) {
	srv, eng, _ := newTestServer(t, aceStatus("", [2]string{"ready", ""}, [2]string{"ready", ""}))
	path := writeGcode(t, eng, reportedName, genericKlipperFile)

	// Sent as sliced, the engine answers exactly what the user saw.
	err := srv.klipper.RunGcode(`SDCARD_PRINT_FILE FILENAME="` + reportedName + `"`)
	if err == nil || !strings.Contains(err.Error(), "cannot parse the file") {
		t.Fatalf("expected the reported rejection, got %v", err)
	}

	if err := srv.startPrintFile(reportedName); err != nil {
		t.Fatalf("print should start: %v", err)
	}
	b, _ := os.ReadFile(path)
	got := string(b)
	for _, want := range []string{"\nG9111 bedTemp=65 extruderTemp=220\n", "\nT0\n", "\n;84\n", "G1 X120 Y120 E1.5\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("prepared file is missing %q", want)
		}
	}
	if regexp.MustCompile(`(?m)^PRINT_(START|END)`).MatchString(got) {
		t.Error("macros the engine would skip are still in the file")
	}
	if strings.Index(got, "G9111") > strings.Index(got, "\nT0") || strings.Index(got, "\nT0") > strings.Index(got, "X158.835") {
		t.Error("order must be: heat and home, select spool, purge")
	}
	var acm acmFile
	ab, err := os.ReadFile(filepath.Join(eng.gcodeDir, "Twisted-vase_0.2mm_PLA_Generic Klipper Printer_4h33m.acm"))
	if err != nil || json.Unmarshal(ab, &acm) != nil || !acm.UseAMS || len(acm.Mapping) != 1 {
		t.Fatalf("bad slot mapping: %v %s", err, ab)
	}
	if ign := srv.prep.snapshot()["ignored"].([]string); len(ign) != 1 || ign[0] != "SET_FAN_SPEED" {
		t.Errorf("skipped commands should be reported, got %v", ign)
	}

	// Printing it again must not stack a second start sequence.
	if err := srv.startPrintFile(reportedName); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(again, b) {
		t.Error("preparing twice changed the file")
	}
}

func TestExtrusionModeIsRestoredAfterPurge(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{{"M82", "G92 E0\nM82\n"}, {"M83", "G92 E0\nG90\n"}} {
		p := filepath.Join(t.TempDir(), "a.gcode")
		_ = os.WriteFile(p, []byte(tc.mode+"\nPRINT_START EXTRUDER=210 BED=60\nG90\nG1 X1 Y1 E1\n"), 0644)
		a, err := AnalyzeGcode(p, defaultSDWhitelist)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := PrepareGcode(p, a, false); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(p); !strings.Contains(string(b), tc.want) {
			t.Errorf("%s: wrong extrusion mode after the purge line:\n%s", tc.mode, b)
		}
	}
}

func TestNativeAndExternalSpoolFilesAreLeftAlone(t *testing.T) {
	st := aceStatus("")
	st["filament_hub"] = map[string]any{"ext_spool": 1, "filament_hubs": []any{}}
	srv, eng, _ := newTestServer(t, st)
	native := "G9111 bedTemp=60 extruderTemp=220\nG1 X9 Y9 E1\n; nozzle_diameter = 0.6\n"
	p := writeGcode(t, eng, "native.gcode", native)
	if err := srv.startPrintFile("native.gcode"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != native {
		t.Errorf("file changed without need:\n%s", b)
	}
	if fileExists(acmPath(p)) {
		t.Error("no slot mapping expected for the external spool")
	}
}

func TestStartMacroWithoutTemperatureIsRefused(t *testing.T) {
	srv, eng, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "x.gcode", "PRINT_START\nG1 X1 Y1 E1\n")
	if err := srv.startPrintFile("x.gcode"); err == nil || !strings.Contains(err.Error(), "temperature") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") {
		t.Error("print was sent anyway")
	}
}

func TestSlotMapping(t *testing.T) {
	mk := func(i int, typ, status string, c [3]int, loaded bool) AceSlot {
		return AceSlot{Index: i, Type: typ, Status: status, Color: c, Loaded: loaded}
	}
	red, blue := [3]int{255, 0, 0}, [3]int{0, 0, 255}
	slots := []AceSlot{mk(0, "PETG", "ready", red, true), mk(1, "PLA", "ready", blue, false), mk(2, "PLA+", "ready", red, false), mk(3, "", "empty", red, false)}

	m, err := MapToolsToSlots(&GcodeAnalysis{Tools: []int{0, 1}, FilamentTypes: []string{"PLA", "PLA"}, FilamentColors: [][3]int{red, blue}}, slots, nil)
	if err != nil || m[0] != 2 || m[1] != 1 {
		t.Fatalf("colours should pick slots 3 and 2: %v %v", m, err)
	}
	var mismatch *SlotMismatchError
	abs := &GcodeAnalysis{FilamentTypes: []string{"ABS"}}
	if _, err := MapToolsToSlots(abs, slots, nil); !errors.As(err, &mismatch) {
		t.Fatalf("ABS must not be printed from a PLA or PETG slot: %v", err)
	}
	if m, err := MapToolsToSlots(abs, slots, map[int]int{0: 1}); err != nil || m[0] != 1 {
		t.Fatalf("a manual choice must win: %v %v", m, err)
	}
	if _, err := MapToolsToSlots(abs, slots, map[int]int{0: 3}); err == nil {
		t.Fatal("an empty slot must be refused")
	}
	if m, _ := MapToolsToSlots(&GcodeAnalysis{}, []AceSlot{mk(0, "", "ready", red, false), mk(1, "", "ready", red, true)}, nil); m[0] != 1 {
		t.Fatalf("the loaded spool should be preferred: %v", m)
	}
	for in, want := range map[string]int{"0-2": 2, "1-1": 5, "3": 3, "": -1, "-1": -1, "-1--1": -1} {
		if got := parseCurrentFilament(in); got != want {
			t.Errorf("parseCurrentFilament(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestNozzleMismatchAndNozzleSetting(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "n.gcode", "G9111 bedTemp=60 extruderTemp=220\nT0\n; nozzle_diameter = 0.4\n")
	if err := srv.startPrintFile("n.gcode"); err == nil || !strings.Contains(err.Error(), "0.4 mm nozzle but the printer is set to 0.6 mm") {
		t.Fatalf("got %v", err)
	}
	if code, m := post(t, ts.URL+"/opens1/nozzle", `{"diameter":0.6}`); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	waitTask(t, srv)
	if p := eng.lastParams("print/set_extru_diameter"); p["S"] != 0.6 || p["M"] != "standard" {
		t.Errorf("wrong engine parameters: %v", p)
	}
	if b, _ := os.ReadFile(srv.printerCfg); !strings.Contains(string(b), "pa_min_nozzled_comp:0.005  #note") {
		t.Errorf("printer.cfg not tuned for 0.6 mm:\n%s", b)
	}
	if code, _ := post(t, ts.URL+"/opens1/nozzle", `{"diameter":1.7}`); code != 400 {
		t.Errorf("a 1.7 mm nozzle was accepted")
	}
}

func TestEngineCallsUseTheParametersGklibReads(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"}))
	post(t, ts.URL+"/opens1/led", `{"on":true}`)
	if p := eng.lastParams("led/set_led"); p["S"] != 1.0 {
		t.Errorf("light: engine reads S, got %v", p)
	}
	post(t, ts.URL+"/opens1/ace/slot/info", `{"id":0,"index":1,"type":"petg","color":[1,2,3]}`)
	c, _ := eng.lastParams("filament_hub/set_filament_info")["color"].(map[string]any)
	if c["R"] != 1.0 || c["G"] != 2.0 || c["B"] != 3.0 {
		t.Errorf("slot colour: engine reads R/G/B keys, got %v", c)
	}
	srv.settings.Update(func(c *OpenS1Settings) { c.PrintAutoLevel, c.PrintFlowCal = true, true })
	writeGcode(t, eng, "f.gcode", "G9111 bedTemp=60 extruderTemp=220\nT0\n")
	if err := srv.startPrintFile("f.gcode"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "print start", func() bool { return srv.busyReason() == "" })
	for method, want := range map[string]float64{"level/auto_level": 1, "flow/flow_cali": 1, "reson/resonance_detect": 0} {
		if p := eng.lastParams(method); p["S"] != want {
			t.Errorf("%s = %v, want %v", method, p, want)
		}
	}
	// The 7x7 button used to send nothing because of a shadowed variable.
	if code, m := post(t, ts.URL+"/opens1/mesh/adaptive", `{"high_res":true,"home_first":true}`); code != 200 {
		t.Fatal(m)
	}
	waitFor(t, "the mesh command", func() bool { return strings.Contains(eng.sent(), "BED_MESH_CALIBRATE") })
	if !strings.Contains(eng.sent(), "G28\nBED_MESH_CALIBRATE ROUND_PROBE_COUNT=7") {
		t.Errorf("high-res mesh command missing:\n%s", eng.sent())
	}
	waitTask(t, srv)
}

func TestNothingDangerousRunsDuringAPrint(t *testing.T) {
	st := aceStatus("0-0", [2]string{"ready", "PLA"})
	st["print_stats"] = map[string]any{"state": "flow_cali", "filename": "p.gcode"} // engine sub-state, not "printing"
	srv, eng, ts := newTestServer(t, st)
	for path, body := range map[string]string{
		"/opens1/hms/fix":       `{"action":"level_7x7"}`,
		"/opens1/calibrate/run": `{"kind":"input_shaper"}`,
		"/opens1/mesh/adaptive": `{"high_res":true}`,
		"/opens1/mesh/grid":     `{"size":7,"run_now":true}`,
		"/opens1/ace/action":    `{"action":"cut"}`,
		"/opens1/ace/slot":      `{"action":"switch","index":1}`,
		"/opens1/nozzle":        `{"diameter":0.4}`,
		"/printer/gcode/script": `{"script":"g28"}`,
		"/printer/print/start":  `{"filename":"p.gcode"}`,
	} {
		if code, _ := post(t, ts.URL+path, body); code < 400 {
			t.Errorf("%s %s was allowed during a print (%d)", path, body, code)
		}
	}
	if s := eng.sent(); s != "" {
		t.Errorf("commands reached the engine:\n%s", s)
	}
	for _, ok := range []string{"M220 S80", "SET_GCODE_OFFSET Z_ADJUST=0.010 MOVE=1", "M104 S215", "PAUSE"} {
		if err := srv.RunUserGcode(ok); err != nil {
			t.Errorf("live tuning must work while printing: %v", err)
		}
	}
	for script, blocked := range map[string]bool{"G91\nG1 Z5\nG90": false, "T1": false, "G28 X Y": true, "SAVE_CONFIG": true, "M84": true} {
		if got := unsafeCommand(script, true) != ""; got != blocked {
			t.Errorf("paused: %q blocked=%v, want %v", script, got, blocked)
		}
	}
}

func TestAdaptiveMeshHeatsFirstRunsInBackgroundAndCancels(t *testing.T) {
	prepPollInterval = 5 * time.Millisecond
	st := aceStatus("0-0", [2]string{"ready", "PLA"})
	st["heater_bed"] = map[string]any{"temperature": 25.0}
	srv, eng, ts := newTestServer(t, st)
	srv.settings.Update(func(c *OpenS1Settings) { c.AdaptiveMeshEnabled = true })
	writeGcode(t, eng, "m.gcode", "G9111 bedTemp=60 extruderTemp=220\nT0\nG1 X100 Y100 E1\nG1 X140 Y140 E1\n")

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("print", "true")
	fw, _ := mw.CreateFormFile("file", "up.gcode")
	_, _ = io.WriteString(fw, "G9111 bedTemp=60 extruderTemp=220\nT0\nG1 X100 Y100 E1\n")
	mw.Close()
	begin := time.Now()
	resp, err := http.Post(ts.URL+"/server/files/upload", mw.FormDataContentType(), &body)
	if err != nil || resp.StatusCode != 201 || time.Since(begin) > 3*time.Second {
		t.Fatalf("upload must return while the bed heats: %v %v", err, time.Since(begin))
	}
	resp.Body.Close()
	waitFor(t, "bed heating", func() bool { return strings.Contains(eng.sent(), "M140 S60") })
	if strings.Contains(eng.sent(), "BED_MESH_CALIBRATE") {
		t.Fatal("probed a cold bed")
	}
	if code, _ := post(t, ts.URL+"/printer/print/cancel", ""); code != 200 {
		t.Fatal("cancel failed")
	}
	waitFor(t, "heaters off", func() bool { return strings.HasSuffix(eng.sent(), "M104 S0\nM140 S0") })
	waitFor(t, "idle", func() bool { return srv.busyReason() == "" })
	if strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") {
		t.Fatal("cancelled print started anyway")
	}

	eng.mu.Lock()
	eng.status["heater_bed"] = map[string]any{"temperature": 60.0}
	eng.mu.Unlock()
	if err := srv.startPrintFile("m.gcode"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "print start", func() bool { return strings.Contains(eng.sent(), "SDCARD_PRINT_FILE") })
	s := eng.sent()
	if strings.Index(s, "BED_MESH_CALIBRATE") > strings.Index(s, "SDCARD_PRINT_FILE") {
		t.Error("mesh must finish before the print starts")
	}
	waitFor(t, "idle", func() bool { return srv.busyReason() == "" }) // before the test's folder goes away
}

func TestWebsitesCannotControlThePrinter(t *testing.T) {
	_, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	do := func(method, path, origin string) int {
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(`{"script":"M104 S250"}`))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, bad := range []string{"https://evil.example", "null", "http://192.168.1.5.evil.example"} {
		if c := do("POST", "/printer/gcode/script", bad); c != 403 {
			t.Errorf("%s got %d", bad, c)
		}
		if c := do("GET", "/websocket", bad); c != 403 {
			t.Errorf("websocket from %s got %d", bad, c)
		}
	}
	if c := do("GET", "/printer/gcode/script?script=M104%20S250", ""); c != 405 {
		t.Errorf("GET must not run commands, got %d", c)
	}
	if s := eng.sent(); s != "" {
		t.Fatalf("a website reached the printer: %s", s)
	}
	for _, good := range []string{"", "http://192.168.1.50", "http://kobra.local", "http://localhost:3000"} {
		if c := do("POST", "/printer/gcode/script", good); c != 200 {
			t.Errorf("%q should be allowed, got %d", good, c)
		}
	}
}

func TestSpaghettiAlertRearmsForTheNextPrint(t *testing.T) {
	srv, _, _ := newTestServer(t, aceStatus(""))
	v := srv.vision
	set := func(state, file string) {
		srv.klipper.mergeStatus(map[string]any{"print_stats": map[string]any{"state": state, "filename": file}})
		v.step()
	}
	set("printing", "a.gcode")
	v.mu.Lock()
	v.alertActive, v.anomalyStreak, v.baselineSamples = true, 3, 5
	v.mu.Unlock()
	set("printing", "a.gcode")
	if v.GetSpaghettiStatus()["alert_active"] != true {
		t.Fatal("the alert must stay up during the same print")
	}
	set("complete", "a.gcode")
	set("printing", "a.gcode")
	if s := v.GetSpaghettiStatus(); s["alert_active"] != false || s["baseline_samples"] != 0 {
		t.Fatalf("the next print is not protected: %v", s)
	}
}

func TestPausedThenCancelledPrintIsCounted(t *testing.T) {
	srv, _, _ := newTestServer(t, aceStatus(""))
	for _, st := range []string{"printing", "paused", "cancelled", "standby"} {
		srv.klipper.mergeStatus(map[string]any{"print_stats": map[string]any{"state": st}})
		srv.hms.tick(5)
	}
	if srv.hms.stats.PrintsCanceled != 1 || srv.hms.stats.PrintsCompleted != 0 {
		t.Fatalf("got %+v", srv.hms.stats)
	}
}

func TestInterlockDoesNotTrustAStaleStatus(t *testing.T) {
	srv, eng, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	writeGcode(t, eng, "b.gcode", "G9111 bedTemp=60 extruderTemp=220\nT0\n")
	eng.mu.Lock()
	eng.status["print_stats"] = map[string]any{"state": "printing", "filename": "a.gcode"}
	eng.mu.Unlock()
	// No waiting for the next poll here: that is the point.
	if err := srv.RunUserGcode("G28"); err == nil {
		t.Error("homed right after a print started")
	}
	if err := srv.startPrintFile("b.gcode"); err == nil || !strings.Contains(err.Error(), "already active") {
		t.Errorf("second print accepted: %v", err)
	}
	if s := eng.sent(); s != "" {
		t.Errorf("reached the engine: %s", s)
	}
}

// Reported from the printer: every speed button ended in "CLOSE_STEALTHCHOP: missing STEPPER"
// after the speed had already changed, and the screens went on showing Standard.
func TestSpeedButtonsWorkAndShowTheRealSpeed(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	for mode, want := range speedModes {
		if code, out := post(t, ts.URL+"/opens1/speed", `{"mode":"`+mode+`"}`); code != 200 {
			t.Fatalf("%s: %v", mode, out)
		}
		if j := srv.jobStatus(); j.SpeedMode != mode || j.Speed != want {
			t.Fatalf("asked for %s, shown %s %d%%", mode, j.SpeedMode, j.Speed)
		}
	}
	// Changed from somewhere else, for example the console or OrcaSlicer.
	if err := srv.klipper.RunGcode("M220 S130"); err != nil {
		t.Fatal(err)
	}
	srv.klipper.pollOnce()
	if j := srv.jobStatus(); j.SpeedMode != "custom" || j.Speed != 130 {
		t.Fatalf("shown %s %d%%", j.SpeedMode, j.Speed)
	}
	// The next print must not inherit it.
	writeGcode(t, eng, "a.gcode", "G9111 bedTemp=60 extruderTemp=210\nT0\nG1 X10 Y10 E1\n")
	if err := srv.startPrintFile("a.gcode"); err != nil {
		t.Fatal(err)
	}
	sent := eng.sent()
	if reset, start := strings.LastIndex(sent, "M220 S100"), strings.Index(sent, "SDCARD_PRINT_FILE"); reset < 0 || reset > start || strings.LastIndex(sent, "M220 S130") > reset {
		t.Fatalf("the speed was not reset before the print:\n%s", sent)
	}
}
