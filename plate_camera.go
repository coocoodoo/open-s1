package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"sort"
)

// The plate as the camera sees it, turned into a map from above.
//
// The camera of the Kobra S1 sits in the front right corner, a hand's breadth above the plate, and
// never moves; the plate only goes down. So every place on the plate has its place in the picture.
// The numbers below were worked out from pictures of parts at known places; they fit to a pixel or
// two, at the first layer as well as with the plate 25 mm lower.
//
// What can be told apart is coloured plastic on the dark plate. White, grey and black look like the
// plate itself and the light it reflects, so for those these checks say that they cannot see it.

const (
	plateCells = 50  // each way
	plateCell  = 5.0 // mm

	camWidth, camHeight = 1280.0, 720.0

	plasticShare  = 0.20 // of the way from the plate's colour to the filament's
	plasticSignal = 25.0 // and at least this much of it, in steps of the picture
	colourTells   = 0.12 // how far from grey a filament has to be
	colourBright  = 90   // and how bright

	purgeEdge = 235.0 // mm; behind it are the purge line, the brush and the chute
)

type cameraModel struct {
	focal, bend float64    // of the lens
	turn        [9]float64 // from the plate's axes to the camera's
	shift       [3]float64
	x, y, above float64 // where it is: on the plate's axes, and mm above the nozzle's tip
}

var plateCamera = cameraModel{
	focal: 742.77, bend: -0.25996,
	turn:  [9]float64{0.567426, 0.823378, -0.008746, 0.189918, -0.141202, -0.971593, -0.801223, 0.549646, -0.236496},
	shift: [3]float64{-176.4258, -30.0811, 246.7305},
	x:     303.6, y: 5.4, above: 27.6,
}

// point gives the place in a picture of 1280 x 720 of something at x, y that is so many mm below
// the tip of the nozzle.
func (c *cameraModel) point(x, y, below float64) (u, v float64, ok bool) {
	z := -below
	t := &c.turn
	a := t[0]*x + t[1]*y + t[2]*z + c.shift[0]
	b := t[3]*x + t[4]*y + t[5]*z + c.shift[1]
	d := t[6]*x + t[7]*y + t[8]*z + c.shift[2]
	if d < 1 {
		return 0, 0, false
	}
	a, b = a/d, b/d
	r2 := a*a + b*b
	if r2 > 1.2 { // the lens is only known this far out
		return 0, 0, false
	}
	k := c.focal * (1 + c.bend*r2)
	u, v = camWidth/2+a*k, camHeight/2+b*k
	return u, v, u >= 0 && u < camWidth && v >= 0 && v < camHeight
}

type cellMap [plateCells * plateCells]bool

func (m *cellMap) count() (n int) {
	for _, on := range m {
		if on {
			n++
		}
	}
	return n
}

func (m *cellMap) at(x, y float64) bool {
	ix, iy := int(math.Floor(x/plateCell)), int(math.Floor(y/plateCell))
	return ix >= 0 && iy >= 0 && ix < plateCells && iy < plateCells && m[iy*plateCells+ix]
}

// wider is the map with a border of n cells.
func (m *cellMap) wider(n int) *cellMap {
	out := &cellMap{}
	for i, on := range m {
		if !on {
			continue
		}
		cx, cy := i%plateCells, i/plateCells
		for y := max(0, cy-n); y <= min(plateCells-1, cy+n); y++ {
			for x := max(0, cx-n); x <= min(plateCells-1, cx+n); x++ {
				out[y*plateCells+x] = true
			}
		}
	}
	return out
}

func (m *cellMap) box(x0, y0, x1, y1 float64) {
	for i := range m {
		cx, cy := (float64(i%plateCells)+0.5)*plateCell, (float64(i/plateCells)+0.5)*plateCell
		if cx > x0-plateCell/2 && cx < x1+plateCell/2 && cy > y0-plateCell/2 && cy < y1+plateCell/2 {
			m[i] = true
		}
	}
}

// plateLook is one picture as a map: the colour of each cell, where it can be seen.
type plateLook struct {
	seen  cellMap
	rgb   [plateCells * plateCells][3]float32
	plate [3]float64 // shares of red, green and blue of the plate itself
	light float64    // mean brightness of what was seen
	head  image.Rectangle
}

func lookAtPlate(jpg []byte, below float64) (*plateLook, error) {
	img, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		return nil, err
	}
	return plateFrom(img, below)
}

func plateFrom(img image.Image, below float64) (*plateLook, error) {
	b := img.Bounds()
	if b.Dx() < 320 || b.Dy() < 180 {
		return nil, fmt.Errorf("the picture is too small")
	}
	sx, sy := float64(b.Dx())/camWidth, float64(b.Dy())/camHeight
	pixel := func(u, v float64) (r, g, bl float64) {
		cr, cg, cb, _ := img.At(b.Min.X+int(u*sx), b.Min.Y+int(v*sy)).RGBA()
		return float64(cr >> 8), float64(cg >> 8), float64(cb >> 8)
	}
	if y, ok := img.(*image.YCbCr); ok { // as the camera's pictures are; this way it is much quicker
		pixel = func(u, v float64) (r, g, bl float64) {
			px, py := b.Min.X+int(u*sx), b.Min.Y+int(v*sy)
			k := y.COffset(px, py)
			cr, cg, cb := color.YCbCrToRGB(y.Y[y.YOffset(px, py)], y.Cb[k], y.Cr[k])
			return float64(cr), float64(cg), float64(cb)
		}
	}
	l := &plateLook{head: findHead(pixel)}
	var shares [3][]float64
	var sum float64
	n := 0
	for i := range l.seen {
		cx, cy := (float64(i%plateCells)+0.5)*plateCell, (float64(i/plateCells)+0.5)*plateCell
		var c [3]float64
		whole := true
		for k := 0; k < 9 && whole; k++ {
			u, v, ok := plateCamera.point(cx+float64(k%3-1)*1.6, cy+float64(k/3-1)*1.6, below)
			if whole = ok && !image.Pt(int(u), int(v)).In(l.head); !whole {
				break
			}
			r, g, bl := pixel(u, v)
			c[0], c[1], c[2] = c[0]+r/9, c[1]+g/9, c[2]+bl/9
		}
		if !whole {
			continue
		}
		l.seen[i] = true
		l.rgb[i] = [3]float32{float32(c[0]), float32(c[1]), float32(c[2])}
		s := c[0] + c[1] + c[2] + 1e-6
		for k := range shares {
			shares[k] = append(shares[k], c[k]/s)
		}
		sum += s / 3
		n++
	}
	if n < 200 {
		return nil, fmt.Errorf("the plate cannot be seen")
	}
	for k := range shares {
		sort.Float64s(shares[k])
		l.plate[k] = shares[k][n/2]
	}
	l.light = sum / float64(n)
	return l, nil
}

// findHead looks for the print head: its lower edge is a bright orange. Everything above that edge
// is the head, and to its right is its side, which is in the shadow. An empty rectangle: not there.
func findHead(pixel func(u, v float64) (r, g, b float64)) image.Rectangle {
	const step = 2
	const w, h = int(camWidth) / step, 330 / step
	var on [w * h]bool
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b := pixel(float64(x*step), float64(y*step))
			on[y*w+x] = r > 110 && g < 0.68*r && b < 0.5*r
		}
	}
	best, size := image.Rectangle{}, 25
	var stack []int
	for i := range on {
		if !on[i] {
			continue
		}
		on[i] = false
		stack = append(stack[:0], i)
		box, n := image.Rect(i%w, i/w, i%w+1, i/w+1), 0
		for len(stack) > 0 {
			p := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			n++
			x, y := p%w, p/w
			box = box.Union(image.Rect(x, y, x+1, y+1))
			for _, d := range [8][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}, {1, 1}, {1, -1}, {-1, 1}, {-1, -1}} {
				if nx, ny := x+d[0], y+d[1]; nx >= 0 && ny >= 0 && nx < w && ny < h && on[ny*w+nx] {
					on[ny*w+nx] = false
					stack = append(stack, ny*w+nx)
				}
			}
		}
		if n > size && box.Dx() >= 8 {
			best, size = box, n
		}
	}
	if best.Empty() {
		return best
	}
	left, right, bottom := best.Min.X*step, best.Max.X*step, best.Max.Y*step
	return image.Rect(left-20, 0, right+(right-left)*3/2+15, bottom+18)
}

// colourSeen says whether a filament can be told from the plate by its colour.
func colourSeen(c [3]int) bool {
	s := float64(c[0]+c[1]+c[2]) + 24
	far := 0.0
	for _, v := range c {
		d := (float64(v)+8)/s - 1.0/3
		far += d * d
	}
	return math.Sqrt(far) >= colourTells && max(c[0], c[1], c[2]) >= colourBright
}

// orangeLike: such a filament cannot be told from the print head.
func orangeLike(c [3]int) bool {
	r, g, b := float64(c[0]), float64(c[1]), float64(c[2])
	return r > 110 && g < 0.72*r && b < 0.5*r
}

// behind marks the cells of the plate that a part hides, or in front of which the camera sees the
// part: the plate is so many mm below the nozzle, and a part stands on it up to the nozzle.
func behind(part *cellMap, below float64) *cellMap {
	out := &cellMap{}
	c := &plateCamera
	reach := below / (c.above + below) // of the way to the camera; from there on the line of sight is above the part
	for i := range out {
		x, y := (float64(i%plateCells)+0.5)*plateCell, (float64(i/plateCells)+0.5)*plateCell
		dx, dy := c.x-x, c.y-y
		steps := int(math.Hypot(dx, dy)*reach/(plateCell/2)) + 1
		for k := 0; k <= steps; k++ {
			t := reach * float64(k) / float64(steps)
			if part.at(x+dx*t, y+dy*t) {
				out[i] = true
				break
			}
		}
	}
	return out
}
