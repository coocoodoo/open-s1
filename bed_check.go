package main

import (
	"fmt"
	"hash/fnv"
	"log"
	"math"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The bed map of an earlier print is used again when a few touches show that it still fits.
//
// Measuring all points takes about five minutes before every print, and most of the time the result
// is the same as the last one. So after the nozzle is clean, the printer touches the plate only at
// the points of the saved map that lie around the part and under the purge line, and compares how
// high they are in relation to each other. Only that is compared: where zero is comes from homing,
// as before every print.
//
// Tried on the real printer on 2026-12-27: one touch takes 2.5 seconds and repeats to 0.005 mm. Nine
// points agreed with the saved map to 0.026 mm, although the bed had cooled from 105 to 50 C in
// between. The reading is the height of the head itself, so it is the same with and without a map
// in use.
//
// Measured there on 2026-12-28, in the engine's own log of every touch: two touches at one spot
// differ by 0.002 mm, 0.007 at most. Two whole maps, half an hour apart with the plate taken off in
// between, differed by up to 0.023 mm, most of it at one spot (X85 Y85) and as a slope from front
// to back. With a limit of 0.03 mm against the first point alone the check failed in all three
// prints it ran in, by 0.03 to 0.04 mm, and the whole bed was measured anyway. So every point is
// now compared with the middle of all of them, and 0.05 mm is allowed: twice what two fresh maps
// differ by, and far below what a crumb under the plate or another plate makes.
//
// The touches also say how far the plate under the part has moved against the homing point since
// the map was measured: the bed leans a little more or less from one hour to the next, 0.02 mm was
// seen. The first layer of the print takes that into account (see tickZTrim). For it the plate is
// touched at the homing point too, when no point of the check lies there. What the homing of the
// check itself is off by drops out, because every touch shares it; the print homes again anyway.
//
// Why this is worth it: mapFix goes by one point of the map, the one where the printer homes. In
// the check of 2026-12-28 that point was 0.017 mm off, while the seven other points touched agreed
// with the map to 0.001 mm in the middle. So the first layer was set 0.017 mm lower than the bed
// asked for. With the touches around the part that one point no longer decides.
//
// The whole bed is measured as before when one point is further off than checkWorst, when the bed
// has another temperature, when the saved map is not the one Open S1 measured itself, when the part
// is not known, or when the user switched the check off.

const (
	checkWorst   = 0.05 // mm that one point may differ from the middle of all, compared with the saved map
	checkStop    = 0.10 // mm; a point this far off ends the check there
	checkBedDiff = 7.0  // C; the outline of the bed changes with its temperature
	checkLift    = 3.0  // mm; also the height between the points when the engine measures
	checkMargin  = 10.0 // mm around the part, for its brim or skirt
)

// bedMapNote says which bed map Open S1 measured, and how warm the bed was.
type bedMapNote struct {
	Name string  `json:"name,omitempty"` // which of the engine's maps: the one of the whole bed when empty
	Sum  string  `json:"sum"`
	Bed  float64 `json:"bed"`
	At   int64   `json:"at"`
}

type bedNode struct{ X, Y, Z float64 } // Z: its height in the saved map

func meshSum(pts [][]float64) string {
	h := fnv.New64a()
	for _, r := range pts {
		for _, v := range r {
			fmt.Fprintf(h, "%.4f,", v)
		}
		_, _ = h.Write([]byte{'\n'})
	}
	return fmt.Sprintf("%d:%x", len(pts), h.Sum64())
}

// savedMap is a bed map the engine keeps under a name, whether it is in use now or not: the one of
// the whole bed (mapWhole, also for an empty name) or the one it measured under a part (mapArea).
func savedMap(st map[string]any, name string) (pts [][]float64, a meshArea, ok bool) {
	bm, _ := st["bed_mesh"].(map[string]any)
	profs, _ := bm["profiles"].(map[string]any)
	def, _ := profs[nonEmpty(name, mapWhole)].(map[string]any)
	raw, _ := def["points"].([]any)
	for _, r := range raw {
		cells, _ := r.([]any)
		row := make([]float64, 0, len(cells))
		for _, v := range cells {
			row = append(row, toFloat(v))
		}
		pts = append(pts, row)
	}
	p, _ := def["mesh_params"].(map[string]any)
	a = meshArea{toFloat(p["min_x"]), toFloat(p["min_y"]), toFloat(p["max_x"]), toFloat(p["max_y"])}
	if len(pts) < 3 || len(pts[0]) < 3 || a.MaxX <= a.MinX || a.MaxY <= a.MinY {
		return nil, a, false
	}
	for _, r := range pts {
		if len(r) != len(pts[0]) {
			return nil, a, false
		}
	}
	return pts, a, true
}

func bedNow(st map[string]any) float64 {
	bed, _ := st["heater_bed"].(map[string]any)
	return toFloat(bed["temperature"])
}

// noteMap remembers a bed map that was measured to the end and came out right: the one in use.
func (s *OpenS1Server) noteMap(st map[string]any) {
	name := nonEmpty(mapNamed(st), mapWhole)
	pts, _, ok := savedMap(st, name)
	s.cal.update(func(d *calData) {
		d.Map = nil
		if ok {
			d.Map = &bedMapNote{Sum: meshSum(pts), Bed: math.Round(bedNow(st)), At: time.Now().Unix()}
			if name != mapWhole {
				d.Map.Name = name
			}
		}
	})
	if ok {
		s.prep.setMap(name)
	}
}

// checkNodes lists the points of the saved map around the part and under the purge line. The one
// nearest to the homing point comes first: the others are compared with it.
func checkNodes(pts [][]float64, a meshArea, fp PrintFootprint) []bedNode {
	if !fp.HasBounds || fp.MaxX <= fp.MinX || fp.MaxY <= fp.MinY || len(pts) < 3 {
		return nil
	}
	nx, ny := len(pts[0]), len(pts)
	stepX, stepY := (a.MaxX-a.MinX)/float64(nx-1), (a.MaxY-a.MinY)/float64(ny-1)
	// around: the columns or rows that enclose lo..hi. The map says nothing about what lies outside.
	around := func(lo, hi, start, step float64, n int) (from, to int, ok bool) {
		if lo < start-1 || hi > start+step*float64(n-1)+1 {
			return 0, 0, false
		}
		from = min(max(int(math.Floor((lo-start)/step+1e-6)), 0), n-2)
		to = min(max(int(math.Ceil((hi-start)/step-1e-6)), from+1), n-1)
		return from, to, true
	}
	if _, _, ok := around(fp.MinX, fp.MaxX, a.MinX, stepX, nx); !ok {
		return nil
	}
	if _, _, ok := around(fp.MinY, fp.MaxY, a.MinY, stepY, ny); !ok {
		return nil
	}
	x0, x1, _ := around(math.Max(fp.MinX-checkMargin, a.MinX), math.Min(fp.MaxX+checkMargin, a.MaxX), a.MinX, stepX, nx)
	y0, y1, _ := around(math.Max(fp.MinY-checkMargin, a.MinY), math.Min(fp.MaxY+checkMargin, a.MaxY), a.MinY, stepY, ny)
	type cell struct{ i, j int }
	seen := map[cell]bool{}
	var cells []cell
	add := func(i, j int) {
		if c := (cell{i, j}); !seen[c] {
			seen[c] = true
			cells = append(cells, c)
		}
	}
	for j := y0; j <= y1; j++ {
		for i := x0; i <= x1; i++ {
			add(i, j)
		}
	}
	// The purge line is printed behind the map, with the height of its last row.
	if p0, p1, ok := around(purgeMinX, purgeMaxX, a.MinX, stepX, nx); ok && a.MaxY >= probeSafeHi-10 {
		for i := p0; i <= p1; i++ {
			add(i, ny-1)
		}
	}
	at := func(c cell) (x, y float64) { return a.MinX + float64(c.i)*stepX, a.MinY + float64(c.j)*stepY }
	// Row by row, there and back, so that the head travels little.
	sort.Slice(cells, func(p, q int) bool {
		if cells[p].j != cells[q].j {
			return cells[p].j < cells[q].j
		}
		if cells[p].j%2 == 1 {
			return cells[p].i > cells[q].i
		}
		return cells[p].i < cells[q].i
	})
	first, best := 0, math.Inf(1)
	for k, c := range cells {
		x, y := at(c)
		if d := math.Hypot(x-homeX, y-homeY); d < best {
			first, best = k, d
		}
	}
	nodes := make([]bedNode, 0, len(cells))
	for _, k := range append([]int{first}, without(len(cells), first)...) {
		x, y := at(cells[k])
		nodes = append(nodes, bedNode{x, y, pts[cells[k].j][cells[k].i]})
	}
	return nodes
}

// without counts from 0 to n-1 and leaves one number out.
func without(n, skip int) []int {
	out := make([]int, 0, n)
	for k := 0; k < n; k++ {
		if k != skip {
			out = append(out, k)
		}
	}
	return out
}

// bedCheckNodes decides whether the saved map can be checked instead of measured for this print.
// why says what speaks against it, for the log.
func (s *OpenS1Server) bedCheckNodes(fp PrintFootprint, bed float64) (nodes []bedNode, why string) {
	if !s.settings.Get().QuickBedCheck {
		return nil, ""
	}
	var note *bedMapNote
	s.cal.read(func(d *calData) {
		if d.Map != nil {
			c := *d.Map
			note = &c
		}
	})
	if note == nil {
		return nil, "no bed map of Open S1 is saved yet"
	}
	st := s.klipper.GetStatusSnapshot()
	pts, a, ok := savedMap(st, note.Name)
	if !ok || meshSum(pts) != note.Sum {
		return nil, "the saved bed map is not the one that was measured last"
	}
	if bed <= 0 {
		bed = bedNow(st)
	}
	if math.Abs(note.Bed-bed) > checkBedDiff {
		return nil, fmt.Sprintf("the saved bed map was measured at %.0f°C, and now the bed has %.0f°C", note.Bed, bed)
	}
	if nodes = checkNodes(pts, a, fp); len(nodes) == 0 {
		if fp.HasBounds && note.Name != "" {
			return nil, "the bed map of the last print does not reach this part"
		}
		return nil, "it is not known where the part lies on the saved bed map"
	}
	return nodes, ""
}

// checkedMap is the name of the engine's map that bedCheckNodes goes by.
func (s *OpenS1Server) checkedMap() string {
	name := mapWhole
	s.cal.read(func(d *calData) {
		if d.Map != nil && d.Map.Name != "" {
			name = d.Map.Name
		}
	})
	return name
}

// keepBedMap touches the plate around the part. kept means that the saved map still fits and is in
// use again; otherwise the whole bed has to be measured.
// headAt is where the engine says the head is.
func headAt(st map[string]any) (x, y, z float64, ok bool) {
	head, _ := st["toolhead"].(map[string]any)
	pos, _ := head["position"].([]any)
	if len(pos) < 3 {
		return 0, 0, 0, false
	}
	return toFloat(pos[0]), toFloat(pos[1]), toFloat(pos[2]), true
}

func (s *OpenS1Server) keepBedMap(fp PrintFootprint, bed float64) (kept bool, err error) {
	nodes, why := s.bedCheckNodes(fp, bed)
	if len(nodes) == 0 {
		if why != "" {
			log.Printf("[calibrate] the bed is measured: %s", why)
		}
		return false, nil
	}
	if err := s.prep.calStage(fmt.Sprintf("Checking the bed map at %d points", len(nodes))); err != nil {
		return false, err
	}
	engine := func(what string, err error) (bool, error) {
		log.Printf("[calibrate] the bed is measured: %s: %v", what, err)
		return false, nil
	}
	// The head was homed for cleaning. Only the height has to be set again, with the clean nozzle.
	home := "G28"
	head, _ := s.poll()["toolhead"].(map[string]any)
	if axes := strings.ToLower(toString(head["homed_axes"])); strings.Contains(axes, "x") && strings.Contains(axes, "y") {
		home = "G28 Z"
	}
	if err := s.klipper.RunGcode(home); err != nil {
		return engine("homing", err)
	}
	lift := fmt.Sprintf("G90\nG1 Z%.0f F900", checkLift)
	// A touch leaves the nozzle on the plate.
	defer func() {
		if lerr := s.klipper.RunGcode(lift); lerr != nil && err == nil {
			kept, err = false, fmt.Errorf("the nozzle could not be lifted from the plate: %s", ExplainEngineError(lerr))
		}
	}()
	// touch says how much higher the plate is at n than the saved map has it. Zero comes from
	// homing a moment ago, so all touches share what the map and that homing are off by.
	touch := func(n bedNode) (float64, error) {
		if err := s.klipper.RunGcode(fmt.Sprintf("%s\nG1 X%.1f Y%.1f F18000\nPROBE SAMPLES=1", lift, n.X, n.Y)); err != nil {
			return 0, err
		}
		// A reading that is not from this touch must never pass for one: the head has to be at the
		// point, and down on the plate.
		x, y, z, ok := headAt(s.poll())
		if !ok || math.Abs(x-n.X) > 1 || math.Abs(y-n.Y) > 1 || z > checkLift-1 {
			return 0, fmt.Errorf("no height was reported for X%.0f Y%.0f", n.X, n.Y)
		}
		return z - n.Z, nil
	}
	offs := make([]float64, 0, len(nodes))
	changed := func(d float64, where string) (bool, error) {
		log.Printf("[calibrate] the saved bed map is %+.3f mm off %s; each point against the map, in 0.001 mm: %s", d, where, thousandths(offs))
		s.prep.note(fmt.Sprintf("The bed has changed by %.2f mm since it was measured, so it is measured again", math.Abs(d)))
		return false, nil
	}
	at := func(n bedNode) string { return fmt.Sprintf("at X%.0f Y%.0f", n.X, n.Y) }

	// The height of a print comes from the homing point. The plate is touched there as well, to
	// tell how far the part's area has moved against it.
	name := s.checkedMap()
	ref, hasHome, homeOff := bedNode{X: homeX, Y: homeY}, false, 0.0
	if pts, a, ok := savedMap(s.klipper.GetStatusSnapshot(), name); ok {
		ref.Z, hasHome = heightIn(pts, a, homeX, homeY)
	}
	first := math.Hypot(nodes[0].X-homeX, nodes[0].Y-homeY) < 1 // the check begins there anyway
	if hasHome && !first {
		off, terr := touch(ref)
		if terr != nil {
			return engine("touching the plate", terr)
		}
		homeOff = off
	}
	for i, n := range nodes {
		if err := s.prep.calStage(fmt.Sprintf("Checking the bed map, point %d of %d", i+1, len(nodes))); err != nil {
			return false, err
		}
		off, terr := touch(n)
		if terr != nil {
			return engine("touching the plate", terr)
		}
		if i == 0 && first {
			homeOff = off
		}
		offs = append(offs, off)
		// Something big, such as a crumb under the plate: the other points need not be touched.
		if len(offs) >= 4 {
			if d, k := farthest(offs); math.Abs(d) > checkStop {
				return changed(d, at(nodes[k]))
			}
		}
	}
	mid := middle(offs)
	d, k := farthest(offs)
	if math.Abs(d) > checkWorst {
		return changed(d, at(nodes[k]))
	}
	if math.Abs(mid) > fixWorst {
		log.Printf("[calibrate] the bed is measured: the plate is %+.2f mm from where the saved map has it", mid)
		return false, nil
	}
	// rise is how far the plate under the part has come up against the homing point.
	rise := 0.0
	if hasHome {
		rise = mid - homeOff
	}
	if math.Abs(rise) > checkWorst {
		return changed(rise, "under the part, against the homing point")
	}
	if err := s.klipper.RunGcode(lift + "\nBED_MESH_PROFILE LOAD=" + name); err != nil {
		return engine("loading the saved bed map", err)
	}
	s.prep.setMap(name)
	log.Printf("[calibrate] bed check: the plate under the part is %+.3f mm higher against the homing point than in the saved map; each point against the map, in 0.001 mm: %s", rise, thousandths(offs))
	if hasHome {
		s.prep.setShift(rise)
	}
	s.prep.note(fmt.Sprintf("Bed map checked at %d points: it still fits, to %.2f mm", len(nodes), math.Max(math.Abs(d), math.Abs(rise))))
	return true, nil
}

// middle is the value in the middle of vals: half of them are lower. One point that is off, or the
// one the check happens to begin with, does not move it.
func middle(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	s := append([]float64(nil), vals...)
	sort.Float64s(s)
	if n := len(s); n%2 == 0 {
		return (s[n/2-1] + s[n/2]) / 2
	}
	return s[len(s)/2]
}

// farthest is how far the point that differs most is from the middle of all, and which one it is.
func farthest(vals []float64) (d float64, k int) {
	mid := middle(vals)
	for i, v := range vals {
		if math.Abs(v-mid) > math.Abs(d) {
			d, k = v-mid, i
		}
	}
	return d, k
}

func thousandths(vals []float64) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = fmt.Sprintf("%+.0f", v*1000)
	}
	return strings.Join(parts, " ")
}

// shiftAge is how long a check stays good for the first layer of its print.
const shiftAge = time.Hour

// setShift remembers how far the plate under the part has come up against the homing point since
// the saved map was measured, for the print being prepared.
func (p *printPrep) setShift(mm float64) {
	p.mu.Lock()
	p.shift, p.shiftFile, p.shiftAt = math.Round(mm*1000)/1000, baseName(p.file), time.Now()
	p.mu.Unlock()
}

// takeShift hands it to the print it was found for, once.
func (p *printPrep) takeShift(file string) (mm float64, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.shiftFile == "" || p.shiftFile != baseName(file) || time.Since(p.shiftAt) > shiftAge {
		return 0, false
	}
	mm, p.shiftFile = p.shift, ""
	return mm, true
}

func baseName(file string) string { return path.Base(filepath.ToSlash(file)) }
