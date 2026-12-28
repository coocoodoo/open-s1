package main

import (
	"image"
	"math"
	"strings"
	"sync"
)

// Shapes and pictures for the touchscreen pages.

type Pt struct{ X, Y float64 }

// FillPoly fills a polygon with smooth edges.
func (c *Canvas) FillPoly(pts []Pt, col Color, alpha byte) {
	if len(pts) < 3 {
		return
	}
	x0, x1, y0, y1 := math.Inf(1), math.Inf(-1), math.Inf(1), math.Inf(-1)
	for _, p := range pts {
		x0, x1 = math.Min(x0, p.X), math.Max(x1, p.X)
		y0, y1 = math.Min(y0, p.Y), math.Max(y1, p.Y)
	}
	left, right := maxInt(0, int(x0)), minInt(c.W-1, int(x1)+1)
	if left > right {
		return
	}
	const sub = 4
	cov := make([]float64, right-left+1)
	var xs []float64
	for y := maxInt(0, int(y0)); y <= minInt(c.H-1, int(y1)+1); y++ {
		for i := range cov {
			cov[i] = 0
		}
		for s := 0; s < sub; s++ {
			sy := float64(y) + (float64(s)+0.5)/sub
			xs = xs[:0]
			for i, p := range pts {
				q := pts[(i+1)%len(pts)]
				if (p.Y <= sy) != (q.Y <= sy) {
					xs = append(xs, p.X+(sy-p.Y)*(q.X-p.X)/(q.Y-p.Y))
				}
			}
			for i := 1; i < len(xs); i++ {
				for j := i; j > 0 && xs[j] < xs[j-1]; j-- {
					xs[j], xs[j-1] = xs[j-1], xs[j]
				}
			}
			for i := 0; i+1 < len(xs); i += 2 {
				a, b := math.Max(xs[i], float64(left)), math.Min(xs[i+1], float64(right+1))
				for x := int(a); float64(x) < b; x++ {
					cov[x-left] += (math.Min(b, float64(x+1)) - math.Max(a, float64(x))) / sub
				}
			}
		}
		for i, v := range cov {
			if v > 0 {
				c.BlendPixel(left+i, y, col, byte(math.Min(1, v)*float64(alpha)))
			}
		}
	}
}

func (c *Canvas) DrawLine(x0, y0, x1, y1, width float64, col Color, alpha byte) {
	l := math.Hypot(x1-x0, y1-y0)
	if l < 1e-6 {
		return
	}
	nx, ny := -(y1-y0)/l*width/2, (x1-x0)/l*width/2
	c.FillPoly([]Pt{{x0 + nx, y0 + ny}, {x1 + nx, y1 + ny}, {x1 - nx, y1 - ny}, {x0 - nx, y0 - ny}}, col, alpha)
}

func (c *Canvas) FillEllipse(cx, cy, rx, ry float64, col Color) {
	bx, by := math.Floor(cx), math.Floor(cy)
	m := ellipseShape(ellipseKey{rx, ry, cx - bx, cy - by})
	x0, y0 := int(bx)+m.x, int(by)+m.y
	for j := 0; j < m.h; j++ {
		for i, a := range m.pix[j*m.w : (j+1)*m.w] {
			if a > 0 {
				c.BlendPixel(x0+i, y0+j, col, a)
			}
		}
	}
}

// An ellipse is worked out once for its size and its place within a pixel. The spools on the
// filament page are made of 130 of them, and working those out for every picture took ten times
// as long as drawing any other page.
type ellipseKey struct{ rx, ry, fx, fy float64 }

type ellipseMask struct {
	x, y, w, h int // from the pixel that holds the centre
	pix        []byte
}

var ellipses = struct {
	sync.Mutex
	m map[ellipseKey]*ellipseMask
}{m: map[ellipseKey]*ellipseMask{}}

func ellipseShape(k ellipseKey) *ellipseMask {
	ellipses.Lock()
	defer ellipses.Unlock()
	if m := ellipses.m[k]; m != nil {
		return m
	}
	x0, x1 := int(math.Floor(k.fx-k.rx-1)), int(math.Floor(k.fx+k.rx+1))
	y0, y1 := int(math.Floor(k.fy-k.ry-1)), int(math.Floor(k.fy+k.ry+1))
	m := &ellipseMask{x: x0, y: y0, w: maxInt(0, x1-x0+1), h: maxInt(0, y1-y0+1)}
	if m.w > 2000 || m.h > 2000 { // nothing on this screen is that large
		m.w, m.h = 0, 0
	}
	m.pix = make([]byte, m.w*m.h)
	for j := 0; j < m.h; j++ {
		for i := 0; i < m.w; i++ {
			dx, dy := (float64(x0+i)+0.5-k.fx)/k.rx, (float64(y0+j)+0.5-k.fy)/k.ry
			d := math.Hypot(dx, dy)
			g := math.Hypot(dx/k.rx, dy/k.ry) // gradient, turns the distance into pixels
			if d < 1e-6 {
				m.pix[j*m.w+i] = 255
				continue
			}
			if cov := (1-d)*d/math.Max(g, 1e-9) + 0.5; cov > 0 {
				m.pix[j*m.w+i] = byte(math.Min(1, cov) * 255)
			}
		}
	}
	if len(ellipses.m) > 512 {
		ellipses.m = map[ellipseKey]*ellipseMask{}
	}
	ellipses.m[k] = m
	return m
}

func mix(a, b Color, t float64) Color {
	f := func(x, y byte) byte { return byte(float64(x) + (float64(y)-float64(x))*t) }
	return Color{f(a.R, b.R), f(a.G, b.G), f(a.B, b.B)}
}

// scaleImage resizes with area averaging, one direction at a time, which keeps edges smooth.
func scaleImage(src *image.NRGBA, w, h int) *image.NRGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	if sw == 0 || sh == 0 || w <= 0 || h <= 0 {
		return out
	}
	// Premultiplied channels, so transparent pixels do not bleed their colour.
	in := make([]float32, sw*sh*4)
	for y := 0; y < sh; y++ {
		for x := 0; x < sw; x++ {
			i, o := y*src.Stride+x*4, (y*sw+x)*4
			a := float32(src.Pix[i+3]) / 255
			in[o], in[o+1], in[o+2], in[o+3] = float32(src.Pix[i])*a, float32(src.Pix[i+1])*a, float32(src.Pix[i+2])*a, a*255
		}
	}
	mid := make([]float32, w*sh*4)
	for y := 0; y < sh; y++ {
		resample(in[y*sw*4:], 4, sw, mid[y*w*4:], 4, w)
	}
	fin := make([]float32, w*h*4)
	for x := 0; x < w; x++ {
		resample(mid[x*4:], w*4, sh, fin[x*4:], w*4, h)
	}
	for i := 0; i < w*h; i++ {
		a := fin[i*4+3]
		if a < 0.5 {
			continue
		}
		for k := 0; k < 3; k++ {
			out.Pix[i*4+k] = byte(min(255, fin[i*4+k]*255/a+0.5))
		}
		out.Pix[i*4+3] = byte(min(255, a+0.5))
	}
	return out
}

// resample averages n source pixels into m target pixels; the strides count array elements.
func resample(src []float32, sStep, n int, dst []float32, dStep, m int) {
	ratio := float32(n) / float32(m)
	width := max(ratio, 1) // when enlarging, blend neighbours instead of repeating pixels
	for i := 0; i < m; i++ {
		centre := (float32(i) + 0.5) * ratio
		lo, hi := max(0, centre-width/2), min(float32(n), centre+width/2)
		var sum [4]float32
		var total float32
		for p := int(lo); p < n && float32(p) < hi; p++ {
			part := min(hi, float32(p+1)) - max(lo, float32(p))
			total += part
			for k := range sum {
				sum[k] += src[p*sStep+k] * part
			}
		}
		for k := range sum {
			dst[i*dStep+k] = sum[k] / total
		}
	}
}

func (c *Canvas) DrawImage(x, y int, img *image.NRGBA) {
	b := img.Bounds()
	for sy := 0; sy < b.Dy(); sy++ {
		i := sy * img.Stride
		for sx := 0; sx < b.Dx(); sx++ {
			if a := img.Pix[i+3]; a > 0 {
				c.BlendPixel(x+sx, y+sy, Color{img.Pix[i], img.Pix[i+1], img.Pix[i+2]}, a)
			}
			i += 4
		}
	}
}

// Fit shortens text to a pixel width.
func (c *Canvas) Fit(style FontStyle, text string, width int) string {
	text = truncateText(text, 200)
	if w, _ := c.MeasureTTF(style, text); w <= width {
		return text
	}
	r := []rune(text)
	lo, hi := 0, len(r)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if w, _ := c.MeasureTTF(style, string(r[:mid])+"…"); w <= width {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return strings.TrimRight(string(r[:lo]), " ") + "…"
}

// Wrap breaks text into at most maxLines lines; the last one is shortened if needed.
func (c *Canvas) Wrap(style FontStyle, text string, width, maxLines int) []string {
	fits := func(s string) bool { w, _ := c.MeasureTTF(style, s); return w <= width }
	rest := []rune(truncateText(strings.TrimSpace(text), 400))
	var lines []string
	for len(rest) > 0 {
		if len(lines) == maxLines-1 || fits(string(rest)) {
			return append(lines, c.Fit(style, string(rest), width))
		}
		n := 1
		for n < len(rest) && fits(string(rest[:n+1])) {
			n++
		}
		cut := n
		for i := n; i > n/2; i-- { // prefer a natural break
			if strings.ContainsRune(" _-", rest[i-1]) {
				cut = i
				break
			}
		}
		lines = append(lines, strings.TrimSpace(string(rest[:cut])))
		rest = []rune(strings.TrimSpace(string(rest[cut:])))
	}
	return lines
}

func (c *Canvas) DrawTTFRight(xr, y int, style FontStyle, text string, col Color) {
	w, _ := c.MeasureTTF(style, text)
	c.DrawTTF(xr-w, y, style, text, col)
}

// DrawSpool draws a filament spool seen from the side; fill is nil for an empty holder.
func (c *Canvas) DrawSpool(cx, cy, size float64, fill *Color, th Theme, selected bool) {
	rx, ry, half := size*0.115, size*0.5, size*0.19
	back, front := mix(th.SurfaceHover, Color{0, 0, 0}, 0.25), mix(th.SurfaceHover, th.Text, 0.12)
	c.FillEllipse(cx-half, cy, rx, ry, back)
	body := mix(th.Bg, th.SurfaceAlt, 0.6)
	if fill != nil {
		body = *fill
	}
	ry2 := ry * 0.86
	steps := int(half * 2)
	for i := 0; i <= steps; i++ { // the wound filament, slightly shaded across its width
		t := float64(i) / float64(maxInt(1, steps))
		if i%2 == 0 || i == steps {
			c.FillEllipse(cx-half+t*half*2, cy, rx*0.9, ry2, mix(body, Color{0, 0, 0}, 0.22*math.Abs(t-0.45)))
		}
	}
	if selected {
		c.FillEllipse(cx+half, cy, rx+2.5, ry+2.5, th.Accent)
	}
	c.FillEllipse(cx+half, cy, rx, ry, front)
	c.FillEllipse(cx+half, cy, rx*0.34, ry*0.26, th.Bg)
}
