package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Measuring the bed with a clean nozzle. The nozzle is the probe: a bit of plastic on it moves the
// zero point, and then the whole bed map is too low or too high. On 2026-12-27 a map came out
// 0.2 to 0.4 mm too low that way and the first layer was squashed. So before each measurement:
//
//	prepare home, heat the bed, then the nozzle: everything slow comes first
//	wipe    hot, over the brush at the back
//	press   at once, before anything can hang down again: a fast move to the back of the plate,
//	        where no print can reach, down until the force sensor feels the plate, and 0.2 mm further
//	cool    pressed on the plate, with a few slow strokes left and right every 10 seconds that rub
//	        the tip clean, until the plastic is solid; then lift
//	measure home again, then the bed
//	check   the map has to be zero where the printer homes; if it is far off, do it once more
//
// What is left of that error is the same everywhere on the map, so every print takes it out. The
// start sequence of the print sets the height once more, with the nozzle still clean: see
// setWipeTemp.

const (
	nozzleProbe = 140.0 // for homing and measuring: residue is soft, but nothing runs out
	nozzleSolid = 110.0 // plastic no longer sticks to the plate or pulls a thread
	pressDepth  = 0.20  // mm; the sensor reacts after 0.06 mm, which is too light to clean anything
	pressReach  = 3.0   // mm; with this as the height, a touch can go 7 mm further down
	homeX       = 125.0 // where the printer homes Z
	homeY       = 125.0
	zeroWorst   = 0.15 // mm; after cleaning it was 0.06, with a dirty nozzle 0.19
	fixWorst    = 0.30 // more than this is not corrected
)

var (
	nozzleCoolTimeout = 4 * time.Minute
	strokePause       = 10 * time.Second
)

// strokes rubs the nozzle on the plate, 6 mm to each side and slowly. The moves name no height, so the
// nozzle stays as far down as it is.
func strokes(x float64) string {
	left, right := fmt.Sprintf("G1 X%.0f F480", x-6), fmt.Sprintf("G1 X%.0f F480", x+6)
	return strings.Join([]string{left, right, left, right, fmt.Sprintf("G1 X%.0f F480", x)}, "\n")
}

// residueTemp is what the plastic in the nozzle was printed at. next counts when that is not known.
func (s *OpenS1Server) residueTemp(next float64) float64 {
	last := 0.0
	s.cal.read(func(d *calData) { last = d.NozzleTemp })
	return firstPositive(last, firstPositive(next, 250)) // 250: it may be ABS
}

func (s *OpenS1Server) noteNozzleTemp(temp float64) {
	if temp >= 170 {
		s.cal.update(func(d *calData) { d.NozzleTemp = temp })
	}
}

// nozzleUntil waits for the nozzle without blocking the engine.
func (s *OpenS1Server) nozzleUntil(stage string, timeout time.Duration, reached func(now float64) bool) error {
	for deadline := time.Now().Add(timeout); ; time.Sleep(prepPollInterval) {
		ext, _ := s.poll()["extruder"].(map[string]any)
		now := toFloat(ext["temperature"])
		if err := s.prep.calStage(fmt.Sprintf("%s, now %.0f°C", stage, now)); err != nil {
			return err
		}
		if reached(now) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("the nozzle did not reach the temperature for cleaning in time")
		}
	}
}

// pressSpot is at the back of the plate in the middle: behind the area for prints, which ends at Y250,
// and in front of the purge line at Y255, which shows that the plate is there. It moves a little each
// time, so that the plate does not wear in one place.
func pressSpot(turn int) (x, y float64) { return 111 + float64(turn%8)*4, 252 }

func headHeight(st map[string]any) float64 {
	head, _ := st["toolhead"].(map[string]any)
	if pos, _ := head["position"].([]any); len(pos) > 2 {
		return toFloat(pos[2])
	}
	return math.NaN()
}

// cleanNozzle wipes the nozzle hot, presses it on the plate and lets it cool down there. pressed is
// false when only the brush was used.
func (s *OpenS1Server) cleanNozzle(residue, bed float64) (pressed bool, err error) {
	hot := clampF(residue-45, 170, 230) // the same temperature as the printer's own start sequence
	run := func(script string) error {
		if err := s.klipper.RunGcode(script); err != nil {
			return errors.New(ExplainEngineError(err))
		}
		return nil
	}
	if err := s.prep.calStage("Cleaning the nozzle"); err != nil {
		return false, err
	}
	// Z3 is also the height between the points of a bed map.
	if err := run("BED_MESH_CLEAR\nG28\nG90\nG1 Z3 F900\nTO_THROW_POSITION"); err != nil {
		return false, err
	}
	if err := s.waitForBed(bed); err != nil {
		return false, err
	}
	if err := run(fmt.Sprintf("M104 S%.0f", hot)); err != nil {
		return false, err
	}
	if err := s.nozzleUntil("Cleaning the nozzle, heating it", nozzleHeatTimeout, func(now float64) bool { return now >= hot-3 }); err != nil {
		return false, err
	}
	if err := s.prep.calStage("Cleaning the nozzle, wiping and pressing it"); err != nil {
		return false, err
	}
	turn := 0
	s.cal.update(func(d *calData) { d.Presses++; turn = d.Presses })
	x, y := pressSpot(turn)
	solid := math.Max(nozzleSolid, bed+25) // next to a hot bed it does not get colder
	move, _ := s.klipper.GetStatusSnapshot()["gcode_move"].(map[string]any)
	offset := 0.0
	if o, _ := move["homing_origin"].([]any); len(o) > 2 {
		offset = toFloat(o[2])
	}
	// Whatever happens from here on, the nozzle must not stay on the plate, and the offset that
	// presses it down must not stay either. Nor a height that was only claimed, see below: the
	// next move by hand would start from it.
	further := ""
	defer func() {
		end := fmt.Sprintf("M106 S0\nG90\nG1 Z5 F300\nSET_GCODE_OFFSET Z=%.3f\nM104 S%.0f", offset, nozzleProbe)
		if further != "" {
			end += "\nG28 Z"
		}
		if lift := run(end); lift != nil && err == nil {
			err = lift
		}
	}()
	// One script, so that nothing comes between the brush and the plate. PROBE stops when the force
	// sensor feels the plate and leaves the nozzle there. G1 cannot go below zero from there, but
	// SET_GCODE_OFFSET can: the engine presses that way itself when it sets the height of a print.
	// Tried step by step on the real printer: a drop of plastic under the nozzle was gone.
	rubbed := time.Now()
	press := fmt.Sprintf("M106 S255\nM104 S%.0f\nSET_GCODE_OFFSET Z_ADJUST=-%.3f MOVE=1\n%s", solid, pressDepth, strokes(x))
	perr := s.klipper.RunGcode(fmt.Sprintf("WIPE_ENTER\nWIPE_NOZZLE\nWIPE_EXIT\nG90\nG1 X%.0f Y%.0f F30000\nPROBE SAMPLES=1\n", x, y) + press)
	if perr != nil && strings.Contains(strings.ToLower(perr.Error()), "no trigger") {
		// The printer homed with a thread of plastic under the nozzle, so its zero is too high and
		// the plate lies deeper than a move may go (position_min, 4 mm below zero). Seen on
		// 2026-12-27: the plate was found at -3.6 once and not at all another time; the bed was
		// then measured with a dirty nozzle, came out wrong and was measured again, 7 minutes
		// lost. The nozzle is over the right place and still hot, so say that it is higher than
		// it is and go on down (tried on the printer). The real height is set again by homing
		// as soon as the nozzle is lifted.
		log.Print("[calibrate] the plate is deeper than expected (plastic on the tip while homing?), going further down")
		further = ", after going further down"
		perr = s.klipper.RunGcode(fmt.Sprintf("SET_KINEMATIC_POSITION Z=%.0f\nPROBE SAMPLES=1\n", pressReach) + press)
	}
	if perr != nil {
		log.Printf("[calibrate] the nozzle was wiped but not pressed: %v", perr)
		return false, nil
	}
	log.Printf("[calibrate] nozzle pressed at X%.0f Y%.0f, Z %.3f%s", x, y, headHeight(s.poll()), further)
	err = s.nozzleUntil("Cleaning the nozzle, cooling it on the plate", nozzleCoolTimeout, func(now float64) bool {
		if now <= solid+3 {
			return true
		}
		if time.Since(rubbed) >= strokePause {
			rubbed = time.Now()
			if err := s.klipper.RunGcode(strokes(x)); err != nil {
				log.Printf("[calibrate] rubbing the nozzle: %v", err)
			}
		}
		return false
	})
	return err == nil, err
}

// measureBed cleans the nozzle, measures the bed and makes sure that the result can be right. With
// fp, the print that follows, a saved map that still fits around the part is used again instead.
// With part, only the bed under that print is measured where the engine can do it, see bed_area.go.
func (s *OpenS1Server) measureBed(stage, cmd string, residue, bed float64, fp *PrintFootprint, part *bedArea) error {
	byArea := part != nil
	for try := 1; ; try++ {
		pressed := false
		if s.settings.Get().CleanNozzle || try > 1 {
			var err error
			if pressed, err = s.cleanNozzle(residue, bed); err != nil {
				return err
			}
		} else if err := s.waitForBed(bed); err != nil {
			return err
		}
		if try == 1 && fp != nil {
			kept, err := s.keepBedMap(*fp, bed)
			if err != nil {
				return err
			}
			if kept {
				s.prep.setClean(pressed)
				return nil
			}
		}
		var st map[string]any
		if byArea && s.whichEngine() == "open" {
			// The open engine takes the area from the command itself, which the stock engine
			// ignores. No helper job, and filament in the toolhead does not matter.
			byArea = false
			if s.settings.Get().AreaLeveling {
				stage += " under the part"
				log.Printf("[calibrate] measuring under the part, X%.0f Y%.0f to X%.0f Y%.0f, with the command itself (open engine)",
					part.MinX, part.MinY, part.MaxX, part.MaxY)
			} else {
				cmd, _ = meshPlan(meshArea{probeSafeLo, probeSafeLo, probeSafeHi, probeSafeHi}, s.settings.Get().MeshGridSize)
				log.Print("[calibrate] the whole bed is measured: measuring only under the part is switched off")
			}
		}
		if byArea {
			var err error
			if _, why := s.areaPlan(*part); why != "" {
				log.Printf("[calibrate] the whole bed is measured: %s", why)
				byArea = false
			} else if st, err = s.measureArea(*part, bed); errors.Is(err, errPrepCancelled) || errors.Is(err, errCalSkipped) {
				return err
			} else if err != nil {
				// Whatever the engine did instead: the whole bed, as before 1.1.16.
				s.prep.note("Measuring only under the part did not work, so the whole bed is measured (" + err.Error() + ")")
				st, byArea = nil, false
			}
		}
		if st == nil {
			if err := s.prep.calStage(stage); err != nil {
				return err
			}
			log.Printf("[calibrate] measuring: %s", cmd)
			if err := s.klipper.RunGcode("G28\n" + cmd); err != nil {
				// Stopped by the user (the open engine ends a measurement then): not a failure.
				if stopped := s.prep.calStage(stage); stopped != nil {
					return stopped
				}
				return fmt.Errorf("bed leveling failed: %s", ExplainEngineError(err))
			}
			st = s.poll()
		}
		s.noteMeasured(st)
		if pts := meshPoints(st); len(pts) > 0 {
			if lo, hi := meshRange(pts); hi-lo > meshWorst {
				return fmt.Errorf("the bed measurement is %.1f mm off, so it was not used. Check that the plate is seated and the nozzle is clean, then start again", hi-lo)
			}
		}
		off, known := meshAt(st, homeX, homeY)
		if !known {
			s.noteMap(st)
			s.prep.setClean(pressed)
			return nil
		}
		log.Printf("[calibrate] the bed map is %+.3f mm at the homing point", off)
		if math.Abs(off) <= zeroWorst {
			s.noteMap(st)
			s.prep.setClean(pressed)
			return nil
		}
		if try == 2 {
			return fmt.Errorf("the bed measurement came out %.2f mm too %s twice, so the first layer would fail. Look for plastic on the nozzle tip and for anything under the plate, then start again",
				math.Abs(off), map[bool]string{true: "low", false: "high"}[off < 0])
		}
		log.Print("[calibrate] that cannot be right, cleaning the nozzle and measuring again")
	}
}

// mapFix is what a print has to add to its height because the bed map is not zero at the homing
// point. The printer homes right before it prints, so the plate is at zero there.
func mapFix(st map[string]any) float64 {
	return fixFor(meshAt(st, homeX, homeY))
}

// fixFor is mapFix for a height that was read from a bed map at the homing point.
func fixFor(off float64, ok bool) float64 {
	if !ok || math.Abs(off) > fixWorst {
		return 0
	}
	return -math.Round(off*1000) / 1000
}

// partialMap says that the bed map in use, or the saved one when none is, covers only a part of
// the bed: the one that was measured under a print.
func partialMap(st map[string]any) bool {
	a, ok := meshBounds(st)
	return ok && !a.covers(meshArea{probeSafeLo, probeSafeLo, probeSafeHi, probeSafeHi})
}

// noteMeasured remembers the part of the bed that the engine really measured. It can differ from
// what was asked for.
func (s *OpenS1Server) noteMeasured(st map[string]any) {
	pts := meshPoints(st)
	a, ok := meshBounds(st)
	if !ok || len(pts) == 0 {
		return
	}
	log.Printf("[calibrate] measured %d x %d points from X%.0f Y%.0f to X%.0f Y%.0f", len(pts[0]), len(pts), a.MinX, a.MinY, a.MaxX, a.MaxY)
	s.cal.update(func(d *calData) {
		if d.MeshArea = &a; a.covers(meshArea{probeSafeLo, probeSafeLo, probeSafeHi, probeSafeHi}) {
			d.MeshArea = nil
		}
	})
}

// meshBounds is the area of the bed map in use, or of the saved one.
func meshBounds(st map[string]any) (a meshArea, ok bool) {
	bm, _ := st["bed_mesh"].(map[string]any)
	if raw, _ := bm["probed_matrix"].([]any); len(raw) > 0 {
		lo, _ := bm["mesh_min"].([]any)
		hi, _ := bm["mesh_max"].([]any)
		if len(lo) == 2 && len(hi) == 2 {
			a = meshArea{toFloat(lo[0]), toFloat(lo[1]), toFloat(hi[0]), toFloat(hi[1])}
		}
	} else {
		profs, _ := bm["profiles"].(map[string]any)
		def, _ := profs["default"].(map[string]any)
		p, _ := def["mesh_params"].(map[string]any)
		a = meshArea{toFloat(p["min_x"]), toFloat(p["min_y"]), toFloat(p["max_x"]), toFloat(p["max_y"])}
	}
	return a, a.MaxX > a.MinX && a.MaxY > a.MinY
}

// meshAt reads the height at one place from the bed map.
func meshAt(st map[string]any, x, y float64) (z float64, ok bool) {
	a, ok := meshBounds(st)
	if !ok {
		return 0, false
	}
	return heightIn(meshPoints(st), a, x, y)
}

// heightIn reads the height at one place from the points of a bed map that covers a.
func heightIn(pts [][]float64, a meshArea, x, y float64) (z float64, ok bool) {
	if len(pts) < 2 || a.MaxX <= a.MinX || a.MaxY <= a.MinY || x < a.MinX || x > a.MaxX || y < a.MinY || y > a.MaxY {
		return 0, false
	}
	cell := func(v, lo, hi float64, n int) (int, float64) {
		p := (v - lo) / (hi - lo) * float64(n-1)
		i := min(int(p), n-2)
		return i, p - float64(i)
	}
	for _, r := range pts {
		if len(r) < 2 || len(r) != len(pts[0]) {
			return 0, false
		}
	}
	i, u := cell(x, a.MinX, a.MaxX, len(pts[0]))
	j, v := cell(y, a.MinY, a.MaxY, len(pts))
	low := pts[j][i]*(1-u) + pts[j][i+1]*u
	high := pts[j+1][i]*(1-u) + pts[j+1][i+1]*u
	return low*(1-v) + high*v, true
}

// =============================================================================
// Clean until the print starts
// =============================================================================

// setClean remembers that the nozzle has not been hot since it was pressed clean.
func (p *printPrep) setClean(on bool) {
	p.mu.Lock()
	p.clean = on
	p.mu.Unlock()
}

func (p *printPrep) isClean() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.clean
}

const usualWipeTemp = 205 // what the engine uses by itself

var reWipeTemp = regexp.MustCompile(`(?i) wipeTemp=(\d{3})\b`)

// setWipeTemp changes the wipe temperature in the start command of a print file. The engine sets the
// height of the print in that command. By itself it heats the nozzle to 205 C before that and only
// brushes it, so plastic can hang from a nozzle that was just pressed clean. With a clean nozzle it
// stays at 140 C. The number always has three digits: later prints change it in place.
func setWipeTemp(file string, temp int) (changed bool, err error) {
	f, err := os.OpenFile(file, os.O_RDWR, 0)
	if err != nil {
		return false, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	pos := int64(0)
	for {
		line, rerr := r.ReadString('\n')
		if cmd := strings.ToUpper(strings.TrimSpace(line)); strings.HasPrefix(cmd, "G9111 ") {
			code := line // without a comment at its end: what is written there never reaches the engine
			if i := strings.IndexByte(line, ';'); i >= 0 {
				code = line[:i]
			}
			if m := reWipeTemp.FindStringSubmatchIndex(code); m != nil {
				want := fmt.Sprintf("%03d", temp)
				if line[m[2]:m[3]] == want {
					return false, nil
				}
				_, err := f.WriteAt([]byte(want), pos+int64(m[2]))
				return err == nil, err
			}
			if temp == usualWipeTemp {
				return false, nil
			}
			return true, insertInFile(f, file, pos+int64(len(strings.TrimRight(code, " \t\r\n"))), fmt.Sprintf(" wipeTemp=%03d", temp))
		}
		pos += int64(len(line))
		if errors.Is(rerr, io.EOF) {
			return false, nil // the file starts in another way
		}
		if rerr != nil {
			return false, rerr
		}
	}
}

// insertInFile writes a copy with text at a position and puts it in place of the file.
func insertInFile(f *os.File, name string, at int64, text string) error {
	tmp := name + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = io.Copy(out, io.MultiReader(io.NewSectionReader(f, 0, at), strings.NewReader(text), io.NewSectionReader(f, at, size-at)))
	}
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	_ = f.Close() // Windows does not replace an open file
	if err == nil {
		err = os.Rename(tmp, name)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// keepNozzleClean tells the start command of the print whether the nozzle is clean already.
func (s *OpenS1Server) keepNozzleClean(rel string) {
	temp := usualWipeTemp
	if s.prep.isClean() {
		temp = nozzleProbe
	}
	old := s.preview.KeyFor(rel)
	changed, err := setWipeTemp(filepath.Join(s.gcodeDir, filepath.FromSlash(rel)), temp)
	if err != nil {
		log.Printf("[print] the wipe temperature was not changed: %v", err) // the print works without it
	}
	if changed {
		s.preview.Rekey(old, s.preview.KeyFor(rel))
	}
}
