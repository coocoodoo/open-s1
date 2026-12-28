package main

import (
	"fmt"
	"hash/fnv"
	"log"
	"math"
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
// The whole bed is measured as before when one point is further off than checkWorst, when the bed
// has another temperature, when the saved map is not the one Open S1 measured itself, when the part
// is not known, or when the user switched the check off.

const (
	checkWorst   = 0.03 // mm between two points, compared with the saved map
	checkBedDiff = 7.0  // C; the outline of the bed changes with its temperature
	checkLift    = 3.0  // mm; also the height between the points when the engine measures
	checkMargin  = 10.0 // mm around the part, for its brim or skirt
)

// bedMapNote says which bed map Open S1 measured, and how warm the bed was.
type bedMapNote struct {
	Sum string  `json:"sum"`
	Bed float64 `json:"bed"`
	At  int64   `json:"at"`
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

// savedMap is the bed map the engine keeps and loads when a print starts, whether it is in use now
// or not.
func savedMap(st map[string]any) (pts [][]float64, a meshArea, ok bool) {
	bm, _ := st["bed_mesh"].(map[string]any)
	profs, _ := bm["profiles"].(map[string]any)
	def, _ := profs["default"].(map[string]any)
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

// noteMap remembers a bed map that was measured to the end and came out right.
func (s *OpenS1Server) noteMap(st map[string]any) {
	pts, _, ok := savedMap(st)
	s.cal.update(func(d *calData) {
		d.Map = nil
		if ok {
			d.Map = &bedMapNote{Sum: meshSum(pts), Bed: math.Round(bedNow(st)), At: time.Now().Unix()}
		}
	})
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
	pts, a, ok := savedMap(st)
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
		return nil, "it is not known where the part lies on the saved bed map"
	}
	return nodes, ""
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
			log.Printf("[calibrate] the whole bed is measured: %s", why)
		}
		return false, nil
	}
	if err := s.prep.calStage(fmt.Sprintf("Checking the bed map at %d points", len(nodes))); err != nil {
		return false, err
	}
	engine := func(what string, err error) (bool, error) {
		log.Printf("[calibrate] the whole bed is measured: %s: %v", what, err)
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
	ref, worst := 0.0, 0.0
	for i, n := range nodes {
		if err := s.prep.calStage(fmt.Sprintf("Checking the bed map, point %d of %d", i+1, len(nodes))); err != nil {
			return false, err
		}
		if err := s.klipper.RunGcode(fmt.Sprintf("%s\nG1 X%.1f Y%.1f F18000\nPROBE SAMPLES=1", lift, n.X, n.Y)); err != nil {
			return engine("touching the plate", err)
		}
		// A reading that is not from this touch must never pass for one: the head has to be at the
		// point, and down on the plate.
		x, y, z, ok := headAt(s.poll())
		if !ok || math.Abs(x-n.X) > 1 || math.Abs(y-n.Y) > 1 || z > checkLift-1 {
			return engine("touching the plate", fmt.Errorf("no height was reported for X%.0f Y%.0f", n.X, n.Y))
		}
		if i == 0 {
			ref = z - n.Z
			continue
		}
		d := z - n.Z - ref
		if worst = math.Max(worst, math.Abs(d)); math.Abs(d) > checkWorst {
			log.Printf("[calibrate] the saved bed map is %+.3f mm off at X%.0f Y%.0f", d, n.X, n.Y)
			s.prep.note(fmt.Sprintf("The bed has changed by %.2f mm since it was measured, so it is measured again", math.Abs(d)))
			return false, nil
		}
	}
	if err := s.klipper.RunGcode(lift + "\nBED_MESH_PROFILE LOAD=default"); err != nil {
		return engine("loading the saved bed map", err)
	}
	s.prep.note(fmt.Sprintf("Bed map checked at %d points: it still fits, to %.2f mm", len(nodes), worst))
	return true, nil
}
