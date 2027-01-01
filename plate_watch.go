package main

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// What should be on the plate, against what the camera sees there (see plate_camera.go).

const (
	coveredPath  = 15.0 // mm of line in a cell of 5 x 5 mm before it counts as covered
	glare        = 200  // brightness from which a cell shows a lamp and not the plate
	watchSignal  = 15.0 // how much more plastic than ever before in this print
	watchLooks   = 3    // in a row
	watchLearned = 2    // looks at a cell before it can be told that something is new
	layerGood    = 0.40 // share of the first layer's cells that show plastic
	layerBad     = 0.25
	layerLeast   = 12 // cells that have to be seen for an answer
	besideMost   = 16 // cells with plastic beside the print; fewer can be a play of the light
)

// firstLayerCells reads the first layer of a print file: the cells that are covered with lines, and
// all that are touched. A file without marks for its layers gives nothing.
func firstLayerCells(path string) (covered, touched *cellMap, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	return readFirstLayer(f)
}

func readFirstLayer(in io.Reader) (covered, touched *cellMap, err error) {
	sc := bufio.NewScanner(io.LimitReader(in, 64<<20))
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	var length [plateCells * plateCells]float32
	var x, y, e float64
	absolute, absE := true, true
	marks, lines := 0, 0
	for sc.Scan() {
		line := sc.Text()
		if len(line) < 2 {
			continue
		}
		if line[0] == ';' {
			if strings.HasPrefix(line, ";LAYER_CHANGE") || strings.HasPrefix(line, "; CHANGE_LAYER") || strings.HasPrefix(line, ";LAYER:") {
				if marks++; marks == 2 {
					break
				}
			}
			continue
		}
		if i := strings.IndexByte(line, ';'); i >= 0 {
			line = line[:i]
		}
		words := strings.Fields(line)
		if len(words) == 0 {
			continue
		}
		switch strings.ToUpper(words[0]) {
		case "G90":
			absolute = true
		case "G91":
			absolute = false
		case "M82":
			absE = true
		case "M83":
			absE = false
		case "G92":
			for _, w := range words[1:] {
				if w[0] == 'E' || w[0] == 'e' {
					e, _ = strconv.ParseFloat(w[1:], 64)
				}
			}
		case "G0", "G1", "G2", "G3":
			nx, ny, push := x, y, 0.0
			for _, w := range words[1:] {
				v, err := strconv.ParseFloat(w[1:], 64)
				if err != nil {
					continue
				}
				switch w[0] {
				case 'X', 'x':
					nx = v
					if !absolute {
						nx += x
					}
				case 'Y', 'y':
					ny = v
					if !absolute {
						ny += y
					}
				case 'E', 'e':
					push = v
					if absE && absolute {
						push, e = v-e, v
					}
				}
			}
			if marks == 1 && push > 0 {
				d := math.Hypot(nx-x, ny-y)
				steps := int(d) + 1
				for k := 0; k < steps; k++ {
					t := (float64(k) + 0.5) / float64(steps)
					cx, cy := int(math.Floor((x+(nx-x)*t)/plateCell)), int(math.Floor((y+(ny-y)*t)/plateCell))
					if cx >= 0 && cy >= 0 && cx < plateCells && cy < plateCells {
						length[cy*plateCells+cx] += float32(d / float64(steps))
					}
				}
				lines++
			}
			x, y = nx, ny
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, err
	}
	if marks == 0 || lines == 0 {
		return nil, nil, fmt.Errorf("the file does not mark its layers")
	}
	covered, touched = &cellMap{}, &cellMap{}
	for i, mm := range length {
		covered[i], touched[i] = mm >= coveredPath, mm > 0
	}
	return covered, touched, nil
}

// signals gives, for each cell, how much of the filaments' colour it shows beyond the plate's own;
// NaN where nothing can be said.
func (l *plateLook) signals(colours [][3]int) *[plateCells * plateCells]float64 {
	out := &[plateCells * plateCells]float64{}
	for i := range out {
		out[i] = math.NaN()
		p := l.rgb[i]
		if l.seen[i] && p[0]+p[1]+p[2] < 3*glare {
			out[i] = 0
		}
	}
	for _, c := range colours {
		if !colourSeen(c) {
			continue
		}
		s := float64(c[0]+c[1]+c[2]) + 24
		var dir [3]float64
		long := 0.0
		for k := range dir {
			dir[k] = (float64(c[k])+8)/s - l.plate[k]
			long += dir[k] * dir[k]
		}
		if long < 1e-3 {
			continue
		}
		for i := range out {
			if math.IsNaN(out[i]) {
				continue
			}
			p := l.rgb[i]
			sum := float64(p[0]+p[1]+p[2]) + 1e-6
			dot := 0.0
			for k := range dir {
				dot += (float64(p[k])/sum - l.plate[k]) * dir[k]
			}
			if dot/long > plasticShare {
				out[i] = math.Max(out[i], sum*dot/math.Sqrt(long))
			}
		}
	}
	return out
}

// greenish: no lamp and no reflection in the printer is green. For blue, purple and red a single
// picture of an empty plate can have whole areas with a tint of it, so there only what changes
// during a print says something.
func greenish(c [3]int) bool {
	return float64(c[1]-max(c[0], c[2])) >= 0.15*float64(c[0]+c[1]+c[2])
}

func allColoursSeen(colours [][3]int) bool {
	for _, c := range colours {
		if !colourSeen(c) {
			return false
		}
	}
	return len(colours) > 0
}

// patches splits a map into its parts: cells that touch, also at a corner.
func (m *cellMap) patches() [][]int {
	left := *m
	var out [][]int
	for i := range left {
		if !left[i] {
			continue
		}
		left[i] = false
		patch := []int{i}
		for k := 0; k < len(patch); k++ {
			cx, cy := patch[k]%plateCells, patch[k]/plateCells
			for y := max(0, cy-1); y <= min(plateCells-1, cy+1); y++ {
				for x := max(0, cx-1); x <= min(plateCells-1, cx+1); x++ {
					if j := y*plateCells + x; left[j] {
						left[j] = false
						patch = append(patch, j)
					}
				}
			}
		}
		out = append(out, patch)
	}
	return out
}

// ---- the first layer ---------------------------------------------------------

type layerVerdict struct {
	Known  bool    `json:"known"` // there is an answer
	Good   bool    `json:"good"`
	Share  float64 `json:"share"` // of the cells that could be seen
	Seen   int     `json:"seen"`
	Cells  int     `json:"cells"`
	Beside int     `json:"beside"` // cells with plastic where nothing belongs
	Text   string  `json:"text"`
}

// judgeFirstLayer compares a picture, taken with the head out of the way, with the first layer.
func judgeFirstLayer(l *plateLook, covered, touched *cellMap, colours [][3]int) layerVerdict {
	v := layerVerdict{Cells: covered.count()}
	if !allColoursSeen(colours) {
		v.Text = "The camera cannot tell this colour from the plate."
		return v
	}
	sig := l.signals(colours)
	// How much of that colour the plate around the part seems to have by itself: a lamp or the red
	// of the head can tint it.
	near, far := covered.wider(9), touched.wider(2)
	var around []float64
	for i := range sig {
		if near[i] && !far[i] && !math.IsNaN(sig[i]) && float64(i/plateCells)*plateCell < purgeEdge {
			around = append(around, sig[i])
		}
	}
	if len(around) < 20 {
		v.Text = "The camera sees too little of the plate around the print."
		return v
	}
	sort.Float64s(around)
	least := math.Max(plasticSignal, around[len(around)*95/100]+8)
	found := 0
	for i, on := range covered {
		if on && !math.IsNaN(sig[i]) {
			v.Seen++
			if sig[i] > least {
				found++
			}
		}
	}
	if v.Seen < layerLeast || v.Seen*4 < v.Cells {
		v.Text = "The camera sees too little of the first layer."
		return v
	}
	v.Share = float64(found) / float64(v.Seen)
	bare := 0 // parts of the print of which nearly nothing is there
	for _, patch := range covered.patches() {
		seen, there := 0, 0
		for _, i := range patch {
			if !math.IsNaN(sig[i]) {
				seen++
				if sig[i] > least {
					there++
				}
			}
		}
		if seen >= layerLeast && float64(there) < 0.15*float64(seen) {
			bare++
		}
	}
	away, stray := touched.wider(3), &cellMap{}
	var rest []float64
	for i := range sig {
		if !away[i] && !math.IsNaN(sig[i]) && float64(i/plateCells)*plateCell < purgeEdge {
			rest = append(rest, sig[i])
		}
	}
	sort.Float64s(rest)
	most := plasticSignal + 5
	if len(rest) > 0 {
		most = math.Max(most, rest[len(rest)*85/100]+12)
	}
	for i := range sig {
		stray[i] = !away[i] && !math.IsNaN(sig[i]) && sig[i] > most && float64(i/plateCells)*plateCell < purgeEdge
	}
	for _, patch := range stray.patches() {
		if len(patch) >= 3 {
			v.Beside += len(patch)
		}
	}
	switch {
	case v.Share < layerBad:
		v.Known, v.Text = true, fmt.Sprintf("The camera finds plastic on only %.0f%% of the first layer. It may not stick, or nothing comes out of the nozzle.", v.Share*100)
	case bare > 0:
		v.Known, v.Text = true, "A part of the first layer is missing."
	case v.Beside >= besideMost && !slices.ContainsFunc(colours, func(c [3]int) bool { return !greenish(c) }):
		v.Known, v.Text = true, "There is plastic beside the print, where nothing should be."
	case v.Share < layerGood:
		v.Text = "The camera is not sure about the first layer."
	default:
		v.Known, v.Good, v.Text = true, true, "The first layer is where it should be."
	}
	return v
}

// ---- during the print ---------------------------------------------------------

// plateWatch looks for plastic that turns up where the print has none: strands on the plate, or a
// part that was dragged away.
type plateWatch struct {
	allowed *cellMap
	colours [][3]int
	base    [plateCells * plateCells]float64
	looks   [plateCells * plateCells]int
	streak  [plateCells * plateCells]int
	over    int // looks in a row with too much of it
}

// failed says whether what step found is a failure: too much of it, twice in a row.
func (w *plateWatch) failed(n, need int) bool {
	if n < need {
		w.over = 0
		return false
	}
	w.over++
	return w.over >= 2
}

func newPlateWatch(touched *cellMap, objects []PrintObject, colours [][3]int) *plateWatch {
	w := &plateWatch{allowed: touched.wider(2), colours: colours}
	for _, o := range objects {
		if o.MaxX > o.MinX && o.MaxY > o.MinY {
			w.allowed.box(o.MinX-10, o.MinY-10, o.MaxX+10, o.MaxY+10)
		}
	}
	if len(objects) == 0 { // a part may lean out over its first layer
		x0, y0, x1, y1 := 1e9, 1e9, -1e9, -1e9
		for i, on := range touched {
			if on {
				cx, cy := float64(i%plateCells)*plateCell, float64(i/plateCells)*plateCell
				x0, y0, x1, y1 = math.Min(x0, cx), math.Min(y0, cy), math.Max(x1, cx+plateCell), math.Max(y1, cy+plateCell)
			}
		}
		if x1 > x0 {
			w.allowed.box(x0-15, y0-15, x1+15, y1+15)
		}
	}
	return w
}

// step takes one look and says how many cells hold plastic, for some time already, that belongs
// nowhere. A single cell does not count.
func (w *plateWatch) step(l *plateLook, below float64) int {
	hidden := behind(w.allowed, below)
	sig := l.signals(w.colours)
	lasting := &cellMap{}
	var all []float64
	for i := range sig {
		if hidden[i] || w.allowed[i] || float64(i/plateCells)*plateCell >= purgeEdge {
			sig[i] = math.NaN()
		}
		if !math.IsNaN(sig[i]) {
			all = append(all, sig[i])
		}
	}
	if len(all) < 200 {
		return 0
	}
	// The camera changes its colours by itself, and then the whole plate has a tint of purple.
	sort.Float64s(all)
	least := math.Max(plasticSignal, all[len(all)*85/100]+12)
	for i := range sig {
		if math.IsNaN(sig[i]) {
			continue // keeps its streak: the head passes by
		}
		if w.looks[i] >= watchLearned && sig[i] > least && sig[i] > w.base[i]+watchSignal {
			w.streak[i]++
			lasting[i] = w.streak[i] >= watchLooks
			continue
		}
		w.streak[i] = 0
		w.base[i] = math.Max(w.base[i], sig[i])
		w.looks[i]++
	}
	n := 0
	for _, patch := range lasting.patches() {
		if len(patch) >= 2 {
			n += len(patch)
		}
	}
	return n
}

// watchNeeds is how many cells are a failure, from the sensitivity in the settings (10 to 100).
func watchNeeds(sensitivity int) int {
	return max(3, int(math.Round(14-0.1*float64(sensitivity))))
}
