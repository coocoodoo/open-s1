package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
)

// Software renderer for the finished part. It runs once per file and stores, for every pixel,
// how bright it is, which filament it uses and which layer it belongs to. The touchscreen can
// then show the part in the real spool colour and fill it in as layers finish, using nothing
// but table lookups.

const (
	previewImageSize = 360
	previewSuper     = 2 // supersampling
)

type previewImage struct {
	W, H  int
	Lum   []byte   // brightness, 0-255
	Alpha []byte   // coverage, 0-255
	Tool  []byte   // filament index
	Layer []uint16 // 1-based layer that prints this pixel
}

type rasterSample struct {
	depth float32
	layer uint16
	lum   byte
	tool  byte
}

type previewCamera struct {
	cy, sy, cp, sp   float64
	scale, offX, off float64
}

func newPreviewCamera(m *PreviewModel, size float64) previewCamera {
	const yaw, pitch = -38 * math.Pi / 180, 30 * math.Pi / 180
	c := previewCamera{cy: math.Cos(yaw), sy: math.Sin(yaw), cp: math.Cos(pitch), sp: math.Sin(pitch), scale: 1}
	minU, maxU, minV, maxV := math.Inf(1), math.Inf(-1), math.Inf(1), math.Inf(-1)
	for i, r := range m.Runs {
		z := float64(m.Layers[r.Layer].Z)
		for p := r.Start; p < m.runEnd(i); p++ {
			u, v, _ := c.project(float64(m.Pts[p*2])/previewUnits, float64(m.Pts[p*2+1])/previewUnits, z)
			minU, maxU = math.Min(minU, u), math.Max(maxU, u)
			minV, maxV = math.Min(minV, v), math.Max(maxV, v)
		}
	}
	span := math.Max(math.Max(maxU-minU, maxV-minV), 1)
	c.scale = size * 0.92 / span
	c.offX = size/2 - (minU+maxU)/2*c.scale
	c.off = size/2 - (minV+maxV)/2*c.scale
	return c
}

// project returns screen x, screen y (down) and depth (larger is farther away).
func (c previewCamera) project(x, y, z float64) (u, v, d float64) {
	xr := c.cy*x - c.sy*y
	yr := c.sy*x + c.cy*y
	return xr*c.scale + c.offX, -(z*c.cp+yr*c.sp)*c.scale + c.off, yr*c.cp - z*c.sp
}

func shade(nx, ny, nz float64) byte {
	// Key light from the upper front left, soft fill from the right.
	key := math.Max(0, nx*-0.40+ny*-0.50+nz*0.77)
	fill := math.Max(0, nx*0.85+ny*-0.35+nz*0.39)
	return byte(math.Min(255, 255*(0.30+0.62*key+0.16*fill)))
}

type rasterizer struct {
	size    int
	samples []rasterSample
}

type rasterVertex struct{ x, y, d float32 }

// quad draws a convex quadrilateral given in order around its edge.
func (r *rasterizer) quad(v [4]rasterVertex, lum, tool byte, layer uint16) {
	r.triangle(v[0], v[1], v[2], lum, tool, layer)
	r.triangle(v[0], v[2], v[3], lum, tool, layer)
}

func (r *rasterizer) triangle(a, b, c rasterVertex, lum, tool byte, layer uint16) {
	area := (b.x-a.x)*(c.y-a.y) - (b.y-a.y)*(c.x-a.x)
	if area < 0 {
		b, c = c, b
		area = -area
	}
	if area < 1e-6 {
		return
	}
	lim := float32(r.size - 1)
	y0 := int(max(0, min(a.y, b.y, c.y)))
	y1 := int(min(lim, max(a.y, b.y, c.y)+1))
	left, right := max(0, min(a.x, b.x, c.x)), min(lim, max(a.x, b.x, c.x)+1)
	if left > lim || right < 0 {
		return
	}
	// Edge functions w = ex*px + ey*py + e0, positive inside. Solving each for px gives the
	// filled span of a row directly; long thin faces would waste most of a bounding box.
	type edge struct{ x, y, k float32 }
	mk := func(p, q rasterVertex) edge {
		return edge{-(q.y - p.y), q.x - p.x, (q.y-p.y)*p.x - (q.x-p.x)*p.y}
	}
	e := [3]edge{mk(b, c), mk(c, a), mk(a, b)}
	inv := 1 / area
	dx := (e[0].x*a.d + e[1].x*b.d + e[2].x*c.d) * inv
	dy := (e[0].y*a.d + e[1].y*b.d + e[2].y*c.d) * inv
	dk := (e[0].k*a.d + e[1].k*b.d + e[2].k*c.d) * inv
	const slack = 0.02 // closes hairline gaps between neighbouring faces
	for y := y0; y <= y1; y++ {
		py := float32(y) + 0.5
		lo, hi := left+0.5, right+0.5
		empty := false
		for _, g := range e {
			rest := g.y*py + g.k + slack
			switch {
			case g.x > 1e-7:
				lo = max(lo, -rest/g.x)
			case g.x < -1e-7:
				hi = min(hi, -rest/g.x)
			case rest < 0:
				empty = true
			}
		}
		if empty || lo > hi {
			continue
		}
		x0, x1 := int(math.Ceil(float64(lo-0.5))), int(math.Floor(float64(hi-0.5)))
		x0, x1 = max(x0, 0), min(x1, r.size-1)
		if x0 > x1 {
			continue
		}
		row := r.samples[y*r.size+x0 : y*r.size+x1+1]
		d := dx*(float32(x0)+0.5) + dy*py + dk
		for i := range row {
			if s := &row[i]; s.layer == 0 || d <= s.depth {
				*s = rasterSample{depth: d, layer: layer, lum: lum, tool: tool}
			}
			d += dx
		}
	}
}

// RenderPreview draws the finished part.
func RenderPreview(m *PreviewModel) *previewImage {
	n := previewImageSize * previewSuper
	r := &rasterizer{size: n, samples: make([]rasterSample, n*n)}
	cam := newPreviewCamera(m, float64(n))

	hasTop := false
	for _, run := range m.Runs {
		hasTop = hasTop || run.Type == ptTopSurface
	}
	topLum := shade(0, 0, 1)
	vert := func(x, y, z float64) rasterVertex {
		u, v, d := cam.project(x, y, z)
		return rasterVertex{float32(u), float32(v), float32(d)}
	}
	for i, run := range m.Runs {
		switch run.Type {
		case ptSparseInfill, ptSolidInfill:
			if hasTop {
				continue // hidden inside the part
			}
		}
		// Inner walls and infill have an outer wall in front of them; only their tops can show.
		sideVisible := true
		switch run.Type {
		case ptInnerWall, ptSolidInfill, ptSparseInfill, ptGapInfill, ptTopSurface, ptBottomSurface:
			sideVisible = false
		}
		layer := m.Layers[run.Layer]
		z := float64(layer.Z)
		z0 := z - float64(layer.Height)
		id := uint16(min(int(run.Layer)+1, 65535))
		half := float64(run.Width) / previewUnits / 2
		for p := run.Start; p+1 < m.runEnd(i); p++ {
			ax, ay := float64(m.Pts[p*2])/previewUnits, float64(m.Pts[p*2+1])/previewUnits
			bx, by := float64(m.Pts[p*2+2])/previewUnits, float64(m.Pts[p*2+3])/previewUnits
			dx, dy := bx-ax, by-ay
			l := math.Hypot(dx, dy)
			if l < 1e-6 {
				continue
			}
			dx, dy = dx/l, dy/l
			nx, ny := -dy, dx
			// Extend the ends by half a line so corners and neighbouring lines join up.
			ax, ay, bx, by = ax-dx*half, ay-dy*half, bx+dx*half, by+dy*half
			r.quad([4]rasterVertex{
				vert(ax+nx*half, ay+ny*half, z), vert(bx+nx*half, by+ny*half, z),
				vert(bx-nx*half, by-ny*half, z), vert(ax-nx*half, ay-ny*half, z),
			}, topLum, run.Tool, id)
			if !sideVisible {
				continue
			}
			// Only the side that faces the camera can be seen. The view direction in the bed
			// plane is (sy, cy), so the visible normal points against it.
			if nx*cam.sy+ny*cam.cy > 0 {
				nx, ny = -nx, -ny
			}
			ex, ey := nx*half, ny*half
			r.quad([4]rasterVertex{
				vert(ax+ex, ay+ey, z), vert(bx+ex, by+ey, z), vert(bx+ex, by+ey, z0), vert(ax+ex, ay+ey, z0),
			}, shade(nx, ny, 0), run.Tool, id)
		}
	}
	return r.resolve()
}

func (r *rasterizer) resolve() *previewImage {
	n := previewImageSize
	img := &previewImage{W: n, H: n, Lum: make([]byte, n*n), Alpha: make([]byte, n*n), Tool: make([]byte, n*n), Layer: make([]uint16, n*n)}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			var lum, hits int
			var near rasterSample
			for sy := 0; sy < previewSuper; sy++ {
				for sx := 0; sx < previewSuper; sx++ {
					s := r.samples[(y*previewSuper+sy)*r.size+x*previewSuper+sx]
					if s.layer == 0 {
						continue
					}
					if hits == 0 || s.depth < near.depth {
						near = s
					}
					lum += int(s.lum)
					hits++
				}
			}
			if hits == 0 {
				continue
			}
			o := y*n + x
			img.Lum[o] = byte(lum / hits)
			img.Alpha[o] = byte(255 * hits / (previewSuper * previewSuper))
			img.Tool[o] = near.tool
			img.Layer[o] = near.layer
		}
	}
	return img
}

const previewImageMagic = "OS1G"

func (p *previewImage) encode() []byte {
	var b bytes.Buffer
	b.WriteString(previewImageMagic)
	_ = binary.Write(&b, binary.LittleEndian, []uint16{uint16(p.W), uint16(p.H)})
	b.Write(p.Lum)
	b.Write(p.Alpha)
	b.Write(p.Tool)
	_ = binary.Write(&b, binary.LittleEndian, p.Layer)
	return b.Bytes()
}

func decodePreviewImage(b []byte) (*previewImage, error) {
	if len(b) < 8 || string(b[:4]) != previewImageMagic {
		return nil, fmt.Errorf("not a preview image")
	}
	w, h := int(binary.LittleEndian.Uint16(b[4:])), int(binary.LittleEndian.Uint16(b[6:]))
	n := w * h
	if n == 0 || len(b) != 8+n*5 {
		return nil, fmt.Errorf("damaged preview image")
	}
	p := &previewImage{W: w, H: h, Lum: b[8 : 8+n], Alpha: b[8+n : 8+2*n], Tool: b[8+2*n : 8+3*n], Layer: make([]uint16, n)}
	for i := range p.Layer {
		p.Layer[i] = binary.LittleEndian.Uint16(b[8+3*n+i*2:])
	}
	return p, nil
}

// brighten keeps black and very dark filaments readable on a dark screen.
func brighten(c [3]int) [3]int {
	top := max(c[0], c[1], c[2])
	if top >= 78 {
		return c
	}
	add := 78 - top
	return [3]int{c[0] + add, c[1] + add, c[2] + add}
}

// Paint colours the part. Pixels above doneLayer are drawn as a dim ghost; pass a negative
// layer to show the whole part finished.
func (p *previewImage) Paint(colors [][3]int, doneLayer int) *image.NRGBA {
	palette := [][3]int{{58, 200, 170}}
	if len(colors) > 0 {
		palette = palette[:0]
		for _, c := range colors {
			palette = append(palette, brighten(c))
		}
	}
	out := image.NewNRGBA(image.Rect(0, 0, p.W, p.H))
	for i, a := range p.Alpha {
		if a == 0 {
			continue
		}
		lum := int(p.Lum[i])
		c := palette[int(p.Tool[i])%len(palette)]
		if doneLayer >= 0 && int(p.Layer[i]) > doneLayer {
			c = [3]int{92, 94, 98}
			a = byte(int(a) * 105 / 255)
		}
		px := color.NRGBA{A: a}
		px.R = lightChannel(c[0], lum)
		px.G = lightChannel(c[1], lum)
		px.B = lightChannel(c[2], lum)
		out.SetNRGBA(i%p.W, i/p.W, px)
	}
	return out
}

func lightChannel(c, lum int) byte {
	return byte(min(255, c*lum/222+max(0, lum-200)/4))
}
