package main

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
)

func parsePair(s string) (c [2]int, err error) {
	s = strings.Fields(s)[0]
	_, err = fmt.Sscanf(s, "%d,%d", &c[0], &c[1])
	return c, err
}

// checkFlowGcode follows the file move by move: everything stays on the plate, each pad gets
// its own amount of plastic, and only that differs.
func checkFlowGcode(t *testing.T, code string, test FlowTest) {
	t.Helper()
	var x, y, z float64
	perMM := make([]map[string]float64, len(test.Flows)) // pad -> feature -> plastic per mm
	area := make([]float64, len(test.Flows))
	for i := range perMM {
		perMM[i] = map[string]float64{}
	}
	h := math.Round(test.Nozzle*0.5*20) / 20
	feature := ""
	balance := 0.0
	for _, l := range strings.Split(code[strings.Index(code, "SET_VELOCITY_LIMIT"):], "\n") {
		if v, ok := strings.CutPrefix(l, ";TYPE:"); ok {
			feature = v
			continue
		}
		if l == nativeEndSequence[0] {
			break
		}
		if !strings.HasPrefix(l, "G1 ") {
			continue
		}
		nx, ny, e := x, y, 0.0
		for _, w := range strings.Fields(l)[1:] {
			v, err := strconv.ParseFloat(w[1:], 64)
			if err != nil {
				t.Fatalf("bad line %q", l)
			}
			switch w[0] {
			case 'X':
				nx = v
			case 'Y':
				ny = v
			case 'Z':
				z = v
			case 'E':
				e = v
			case 'F':
				if v < 600 || v > 18000 {
					t.Fatalf("speed %q", l)
				}
			}
		}
		length := math.Hypot(nx-x, ny-y)
		if length == 0 {
			balance += e
		}
		if e > 0 && length > 0 {
			if math.Abs(balance) > 1e-6 {
				t.Fatalf("printing with %.2f mm retracted: %q", balance, l)
			}
			pad := -1
			for i := range test.Flows {
				px, py := padOrigin(i)
				if math.Min(x, nx) >= px-0.01 && math.Max(x, nx) <= px+padSize+0.01 && math.Min(y, ny) >= py-7.01 && math.Max(y, ny) <= py+padSize+0.01 {
					pad = i
				}
			}
			if pad < 0 {
				t.Fatalf("%q prints outside the pads", l)
			}
			per := e / length
			if z > h*1.5 {
				if old, ok := perMM[pad][feature]; ok && math.Abs(old-per) > 0.002*per+2e-5/length {
					t.Fatalf("pad %d %s: %.5f and %.5f per mm", pad+1, feature, old, per)
				}
				perMM[pad][feature] = per
			}
			if feature == "Top surface" {
				area[pad] += e * filamentArea
			}
			if x < 10 || x > 240 || y < 10 || y > 240 || nx < 10 || nx > 240 || ny < 10 || ny > 240 {
				t.Fatalf("off the plate: %q", l)
			}
		}
		x, y = nx, ny
	}
	for i, flow := range test.Flows {
		for f, per := range perMM[i] {
			if want := perMM[3][f] / test.Flows[3] * flow; math.Abs(per-want) > 0.003*want {
				t.Errorf("pad %d %s: %.5f per mm, want %.5f", i+1, f, per, want)
			}
		}
		if len(perMM[i]) != 4 {
			t.Errorf("pad %d has only %v", i+1, perMM[i])
		}
	}
	// With the calculated amount the top layer must fill its space exactly.
	w := math.Round(test.Nozzle*1.1*100) / 100
	sp := w - h*(1-math.Pi/4)
	side := padSize - 2*(w/2+1.75*sp) + 0.75*sp // up to the inner edge of the walls, less the overlap
	if got := area[3] / test.Flows[3] / h; got < side*side*0.95 || got > side*side*1.05 {
		t.Errorf("the top layer has plastic for %.0f mm2, the space is %.0f mm2", got, side*side)
	}
}

func TestFlowTestGcodeForEveryNozzle(t *testing.T) {
	for _, nozzle := range []float64{0.25, 0.4, 0.6, 0.8} {
		for _, kind := range []string{"PLA", "PETG", "ABS"} {
			test := FlowTest{Type: kind, Nozzle: nozzle, Temp: 230, Flows: flowSteps(0, false)}
			checkFlowGcode(t, FlowTestGcode(test, 60), test)
		}
	}
}
