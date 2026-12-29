package main

import (
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Measuring the bed only where a print needs it.
//
// The whole bed is 49 points and takes almost six minutes. A part in the middle of the plate needs
// about 12 of them: the ones under the part, under the purge line at the back and where the
// printer homes.
//
// The engine can do that, but it takes the area from one place only: the file of the job that is
// running. While it loads a file it reads the lines "; first_layer_print_min = X,Y" and
// "; first_layer_print_max = X,Y" (with "; print_bed_min" and "; print_bed_max" to check them
// against), and BED_MESH_CALIBRATE ADAPTIVE=1 then measures that box, with the spacing of its
// own grid. An area in the command itself, MESH_MIN and MESH_MAX, is ignored, and OrcaSlicer does
// not write those lines. So Open S1 starts a small job of its own whose file names the area,
// homes and then only waits, sends the command, and ends the job.
//
// The box, read from the engine's program (set_adaptive_mesh, NewBedMeshCalibrate) after 1.1.16
// had it wrong: the engine adds "adaptive_margin" around it, which is 0 unless printer.cfg says
// otherwise, and cuts it to the grid of the whole bed. Only when the box is smaller than
// "min_bedmesh_area_size" (100 mm) both ways, it is widened to that size around its middle. A box
// that is 100 mm or more one way stays as it is. 1.1.16 took the first trial below for "25 mm
// around the box" and made its box that much smaller: the engine measured X74..174 Y124..224
// for a print that needs X81..167 Y107..240, and the whole bed was measured after all.
//
// Tried on the printer on 2026-12-28:
//   - a file for X100..150 Y100..150 with the engine's own leveling before a print, which sends
//     that very command: 9 points in 48 seconds, from 75 to 175 both ways, where the whole bed
//     takes 49 points and 5:45. The values agreed with the map of the whole bed to 0.02 mm;
//   - with 1.1.16, the command sent by Open S1 while its helper job waits: 9 points in 55
//     seconds. The engine's own leveling sends it the same way;
//   - the command cannot stand in the file: the engine leaves it out there. G28 in the file runs;
//   - the engine keeps the result under the name "adaptive", next to "default", the map of the
//     whole bed, which stays as it was;
//   - when a job ends, the helper job too, it loads "default" again;
//   - "adaptive" can be loaded again afterwards, and a print start (G9111) puts the map aside
//     and then loads the one of the same name again: a print that began with "adaptive" loaded
//     ran on it. While the map is put aside the engine reports no name, but it has not forgotten
//     it. tickZTrim looks once more when the first layer begins.
//
// Read from the engine's program:
//   - when a job ends it cuts the filament if one is in the toolhead. So the helper job runs only
//     with an empty toolhead, which is how Open S1 leaves it after a print from the ACE;
//   - its own leveling before a print (level/auto_level) waits for the bed in a way that a stop
//     cannot interrupt, and heats the nozzle to 205 C after it was pressed clean. It is not used.
//
// The whole bed is measured as before when the part needs most of it, when the print comes from
// the spool holder, when filament is in the toolhead, when the user switched this off, when the
// user levels by hand, and whenever the engine does not do what is expected here.

const (
	mapWhole    = "default"                       // the engine's name for the map of the whole bed
	mapArea     = "adaptive"                      // and for the one it measures under a part
	areaSmall   = 100.0                           // mm: an area smaller than this both ways is widened by the engine
	areaWorth   = 2.0 / 3                         // of the points of the whole bed: with more, the whole bed is measured
	bedSize     = 250.0                           // mm, what the file says about the plate
	areaCommand = "BED_MESH_CALIBRATE ADAPTIVE=1" // exactly what the engine's own leveling sends
)

var areaJobStart = 3 * time.Minute // for the engine to take the file and home

// mapNamed is the name of the bed map that the engine loaded last. It keeps the name when the map
// is put aside, and a print start loads the map of that name again.
func mapNamed(st map[string]any) string {
	bm, _ := st["bed_mesh"].(map[string]any)
	return toString(bm["profile_name"])
}

// mapLoaded says whether a bed map is in use right now.
func mapLoaded(st map[string]any) bool {
	bm, _ := st["bed_mesh"].(map[string]any)
	raw, _ := bm["probed_matrix"].([]any)
	return len(raw) > 0
}

// bedArea is the part of the bed that a print needs, and the ACE slot it prints from.
type bedArea struct {
	meshArea
	Slot int // -1: the spool holder
}

// printSlot is the ACE slot of the first tool of a print, -1 when it prints from the spool holder.
func printSlot(spools map[int]jobSpool) int {
	slot, tool := -1, math.MaxInt
	for sl, sp := range spools {
		if sl >= 0 && sp.Tool < tool {
			slot, tool = sl, sp.Tool
		}
	}
	return slot
}

// wholeGrid is what the engine measures for the whole bed: the area, and the points along a side.
func wholeGrid(st map[string]any, points int) (meshArea, int) {
	a := meshArea{probeSafeLo, probeSafeLo, probeSafeHi, probeSafeHi}
	if pts, saved, ok := savedMap(st, mapWhole); ok && saved.covers(a) {
		return saved, max(len(pts), len(pts[0]))
	}
	return meshArea{5, 5, 245, 245}, min(max(points, 3), 9)
}

// areaPoints is how many points the engine touches for an area. It keeps the spacing of its grid
// for the whole bed, with at least three points along a side.
func areaPoints(a, whole meshArea, side int) (nx, ny int) {
	count := func(span, all float64) int {
		if all <= 0 {
			return side
		}
		return min(max(int(math.Ceil(float64(side)*span/all-1e-9)), 3), side)
	}
	nx, ny = count(a.MaxX-a.MinX, whole.MaxX-whole.MinX), count(a.MaxY-a.MinY, whole.MaxY-whole.MinY)
	if max(nx, ny) > 6 && min(nx, ny) < 4 { // the engine's rule: what fills in between many points needs four each way
		nx, ny = max(nx, 4), max(ny, 4)
	}
	return nx, ny
}

// engineArea is the box to name in the file so that the engine measures all of a. It takes the box
// as it is, cut to its grid for the whole bed, unless the box is small both ways: such a box it
// widens around its middle, which can reach past the plate at the edge. So a small one is widened
// here, inside the grid, and the engine has nothing left to change.
func engineArea(a, whole meshArea) meshArea {
	a = meshArea{math.Max(math.Floor(a.MinX), whole.MinX), math.Max(math.Floor(a.MinY), whole.MinY),
		math.Min(math.Ceil(a.MaxX), whole.MaxX), math.Min(math.Ceil(a.MaxY), whole.MaxY)}
	if a.MaxX-a.MinX >= areaSmall || a.MaxY-a.MinY >= areaSmall {
		return a
	}
	// Along the plate from front to back: the purge line is there, so that way is the longer one.
	a.MinY = math.Max(math.Min(a.MinY, a.MaxY-areaSmall), whole.MinY)
	a.MaxY = math.Min(math.Max(a.MaxY, a.MinY+areaSmall), whole.MaxY)
	return a
}

// areaPlan says whether the bed can be measured only under a print, and with how many points.
// why says what speaks against it, for the log.
func (s *OpenS1Server) areaPlan(part bedArea) (points int, why string) {
	st := s.klipper.GetStatusSnapshot()
	whole, side := wholeGrid(st, s.settings.Get().MeshGridSize)
	nx, ny := areaPoints(engineArea(part.meshArea, whole), whole, side)
	_, ace := aceSlots(st)
	present, known := inToolhead(st)
	switch {
	case !s.settings.Get().AreaLeveling:
		return 0, "measuring only under the part is switched off"
	case part.MaxX <= part.MinX || part.MaxY <= part.MinY:
		return 0, "it is not known where the part lies"
	case float64(nx*ny) > areaWorth*float64(side*side):
		return 0, "this print needs most of the bed"
	case !ace || part.Slot < 0:
		return 0, "the engine takes an area only for a print from the ACE"
	case !known || present:
		return 0, "filament is in the toolhead, and the engine would cut it when the helper job ends"
	}
	return nx * ny, ""
}

// areaJobGcode is the file of the helper job. It has the shape of the file that was tried on the
// printer: the head of a slicer the engine knows, the lines it reads, homing, and then only
// waiting. The tool change at the very end is never reached; the engine wants one in a file for
// the ACE.
func areaJobGcode(a meshArea, bed, nozzle float64, kind string) string {
	var b strings.Builder
	line := func(format string, v ...any) { fmt.Fprintf(&b, format+"\n", v...) }
	about := func() {
		line("; first_layer_bed_temperature = %.0f", bed)
		line("; bed_temperature = %.0f", bed)
		line("; first_layer_temperature = 220")
		line("; nozzle_temperature = 220")
		line("; nozzle_diameter = %g", nozzle)
		line("; filament_type = %s", nonEmpty(kind, "PLA"))
		line("; layer_height = 0.3")
		line("; total layers count = 1")
	}
	now := time.Now()
	line("; HEADER_BLOCK_START")
	line("; generated by OrcaSlicer 2.3.0 on %s at %s", now.Format("2006-01-02"), now.Format("15:04:05"))
	line("; in fact by Open S1 %s: the bed is measured under the part while this file waits", OpenS1Version)
	line("; HEADER_BLOCK_END")
	// The engine measures the box that stands here, see engineArea. Whole numbers.
	line("; print_bed_min = 0,0")
	line("; print_bed_max = %.0f,%.0f", bedSize, bedSize)
	line("; first_layer_print_min = %.0f,%.0f", a.MinX, a.MinY)
	line("; first_layer_print_max = %.0f,%.0f", a.MaxX, a.MaxY)
	about()
	// The plate has to be at zero where the printer homes, right before it is measured.
	line("G90\nM83\nG28")
	for i := 0; i < ownJobWait; i++ {
		line("G4 P1000")
	}
	line("M104 S0\nM140 S0\nT0")
	line("; CONFIG_BLOCK_START")
	about()
	line("; CONFIG_BLOCK_END")
	return b.String()
}

// measureArea has the engine measure the bed under a print, inside a helper job. Afterwards the
// new map is in use, and the engine starts the print with it. The nozzle is clean when this begins.
// When the engine measured its whole grid instead, that map is in use, as after measureBed.
func (s *OpenS1Server) measureArea(part bedArea, bed float64) (st map[string]any, err error) {
	if err := s.prep.calStage("Leveling the bed under the part"); err != nil {
		return nil, err
	}
	before := s.poll()
	slots, _ := aceSlots(before)
	ext, _ := before["extruder"].(map[string]any)
	hb, _ := before["heater_bed"].(map[string]any)
	kind := ""
	if sl, ok := findSlot(before, part.Slot); ok {
		kind = sl.Type
	}

	full := filepath.Join(s.gcodeDir, ownJobFile)
	defer func() { _ = os.Remove(full); _ = os.Remove(acmPath(full)) }()
	whole, _ := wholeGrid(before, s.settings.Get().MeshGridSize)
	box := engineArea(part.meshArea, whole)
	body := areaJobGcode(box, bed, toFloat(ext["Nozzle_diameter"]), kind)
	if err := writeFileAtomic(full, []byte(body)); err != nil {
		return nil, err
	}
	if err := WriteSlotMapping(full, &GcodeAnalysis{}, slots, map[int]int{0: part.Slot}); err != nil {
		return nil, err
	}
	for _, stage := range []string{"level/auto_level", "reson/resonance_detect", "flow/flow_cali"} {
		if _, err := s.klipper.Call(stage, map[string]any{"S": 0}, 3*time.Second); err != nil {
			log.Printf("[calibrate] %s: %v", stage, err)
		}
	}
	if err := s.klipper.RunGcode(fmt.Sprintf(`SDCARD_PRINT_FILE FILENAME="%s"`, ownJobFile)); err != nil {
		return nil, errors.New(ExplainEngineError(err))
	}
	ended := false
	end := func() {
		if ended {
			return
		}
		ended = true
		s.endOwnJob()
		// The engine switches the heaters off when a job ends. The bed has to stay as warm as it
		// was measured, and the nozzle as it was.
		var heat []string
		if t := toFloat(hb["target"]); t > 0 {
			heat = append(heat, fmt.Sprintf("M140 S%.0f", t))
		}
		if t := toFloat(ext["target"]); t > 0 {
			heat = append(heat, fmt.Sprintf("M104 S%.0f", t))
		}
		if len(heat) > 0 {
			if herr := s.klipper.RunGcode(strings.Join(heat, "\n")); herr != nil {
				log.Printf("[calibrate] the heaters were not switched on again: %v", herr)
			}
		}
	}
	defer end()
	if err := s.waitForAreaJob(strings.Index(body, "G4 P1000")); err != nil {
		return nil, err
	}

	log.Printf("[calibrate] measuring under the part, X%.0f Y%.0f to X%.0f Y%.0f: %s", box.MinX, box.MinY, box.MaxX, box.MaxY, areaCommand)
	began := time.Now()
	if err := s.klipper.RunGcode(areaCommand); err != nil {
		return nil, errors.New(ExplainEngineError(err))
	}
	st = s.poll()
	pts := meshPoints(st)
	got, ok := meshBounds(st)
	if !ok || !mapLoaded(st) || len(pts) == 0 {
		return nil, errors.New("the engine has no bed map after measuring")
	}
	if mapNamed(st) != mapArea {
		// It did not go by the file and measured its usual grid. That is a map of the whole bed,
		// as good as any, and the one the engine loads again by itself when the helper job ends.
		if !got.covers(meshArea{probeSafeLo, probeSafeLo, probeSafeHi, probeSafeHi}) {
			return nil, fmt.Errorf("the engine measured X%.0f Y%.0f to X%.0f Y%.0f under the name %q", got.MinX, got.MinY, got.MaxX, got.MaxY, mapNamed(st))
		}
		log.Printf("[calibrate] the engine did not go by the area and measured the whole bed")
		end()
		return s.poll(), nil
	}
	if !got.covers(part.meshArea) {
		return nil, fmt.Errorf("the engine measured X%.0f Y%.0f to X%.0f Y%.0f, which is not all this print needs", got.MinX, got.MinY, got.MaxX, got.MaxY)
	}
	sum := meshSum(pts)
	log.Printf("[calibrate] %d x %d points under the part took %.0f seconds", len(pts[0]), len(pts), time.Since(began).Seconds())

	// The end of the job brings the map of the whole bed back. The new one is loaded again, and
	// the print start keeps what is loaded.
	end()
	if err := s.klipper.RunGcode("BED_MESH_PROFILE LOAD=" + mapArea); err != nil {
		return nil, errors.New(ExplainEngineError(err))
	}
	st = s.poll()
	if mapNamed(st) != mapArea || !mapLoaded(st) || meshSum(meshPoints(st)) != sum {
		return nil, errors.New("the bed map that was measured under the part could not be put to use")
	}
	return st, nil
}

// waitForAreaJob waits until the engine runs the waiting part of the helper file. It has read the
// area and homed by then. The engine calls the state of such a job "heating", not "printing".
func (s *OpenS1Server) waitForAreaJob(waitsAt int) error {
	started := false
	for begin := time.Now(); time.Since(begin) < areaJobStart; time.Sleep(prepPollInterval) {
		if s.prep.isCancelled() {
			return errPrepCancelled
		}
		st := s.poll()
		sd, _ := st["virtual_sdcard"].(map[string]any)
		ps, _ := st["print_stats"].(map[string]any)
		switch state := s.activePrintState(); {
		case state == "" && (started || time.Since(begin) > 30*prepPollInterval):
			return errors.New("the helper job ended by itself")
		case strings.HasPrefix(state, "paus"):
			return errors.New("the engine paused the helper job")
		case state != "":
			started = true
			if !ownJob(toString(ps["filename"])) {
				return errors.New("another file is running")
			}
			if int(toFloat(sd["file_position"])) >= waitsAt {
				return nil
			}
		}
	}
	return errors.New("the engine did not home for the helper job in time")
}

// setMap remembers which of the engine's bed maps the print being prepared was measured or checked
// with.
func (p *printPrep) setMap(name string) {
	p.mu.Lock()
	p.mapName, p.mapFile, p.mapAt = name, baseName(p.file), time.Now()
	p.mu.Unlock()
}

// mapFor says which bed map a print was prepared with; empty when its bed was neither measured nor
// checked.
func (p *printPrep) mapFor(file string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.mapFile == "" || p.mapFile != baseName(file) || time.Since(p.mapAt) > shiftAge {
		return ""
	}
	return p.mapName
}

// mapForPrint makes the engine start a print with the right bed map: the one that was measured or
// checked for it, otherwise the saved one of the whole bed. A print start loads the map that the
// engine loaded last.
func (s *OpenS1Server) mapForPrint(file string) {
	st := s.poll()
	in, want := mapNamed(st), nonEmpty(s.prep.mapFor(file), mapWhole)
	if _, _, ok := savedMap(st, want); !ok && want != mapWhole {
		s.prep.note("The bed map measured for this print is gone, so the saved map of the whole bed is used")
		s.prep.setMap(mapWhole)
		want = mapWhole
	}
	// With no map in use the engine reports no name, but it still goes back to the one it had.
	if mapLoaded(st) && in == want {
		return
	}
	if _, _, ok := savedMap(st, want); !ok {
		return // the printer has none, and never had
	}
	if err := s.klipper.RunGcode("BED_MESH_PROFILE LOAD=" + want); err != nil {
		log.Printf("[print] the bed map %q could not be loaded: %v", want, err)
		return
	}
	log.Printf("[print] the bed map %q is in use for this print, it was %q", want, in)
	s.klipper.pollOnce() // what is checked next has to see it
}
