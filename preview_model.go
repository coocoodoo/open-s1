package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
)

// Toolpath model for the 3D print view. A G-code file is parsed once into layers of extrusion
// paths, simplified to 0.03 mm, and stored in a compact format the browser can hand straight to
// the GPU. See web/viewer3d.js for the reader.

const (
	ptSkip byte = iota // purge lines and other custom code: not part of the model
	ptOuterWall
	ptInnerWall
	ptOverhang
	ptSparseInfill
	ptSolidInfill
	ptTopSurface
	ptBottomSurface
	ptBridge
	ptSupport
	ptSupportInterface
	ptBrim
	ptGapInfill
	ptPrimeTower
	ptUntyped byte = 255 // the slicer has not named a feature yet
)

const (
	previewUnits      = 100.0 // stored coordinates are 1/100 mm
	previewTolerance  = 0.03  // mm
	previewMaxPoints  = 700_000
	previewHardPoints = 3_000_000 // stop collecting here: memory guard for huge files
)

type previewLayer struct {
	Z, Height float32
	Run       uint32 // first run of the layer
	Offset    uint32 // byte offset in the G-code file, for progress inside a layer
}

type previewRun struct {
	Start uint32 // first point; the run ends where the next one starts
	Layer uint32
	Width uint16 // 1/100 mm
	Type  byte
	Tool  byte
}

type PreviewModel struct {
	Layers     []previewLayer
	Runs       []previewRun
	Pts        []int16 // x, y pairs
	Colors     [][3]int
	Materials  []string
	FileSize   int64
	Simplified bool // infill left out to keep the model small
	Min, Max   [3]float64
}

func (m *PreviewModel) points() int { return len(m.Pts) / 2 }

func (m *PreviewModel) runEnd(i int) uint32 {
	if i+1 < len(m.Runs) {
		return m.Runs[i+1].Start
	}
	return uint32(m.points())
}

// Feature names of OrcaSlicer, Bambu Studio, PrusaSlicer and Cura.
var previewTypes = map[string]byte{
	"outer wall": ptOuterWall, "external perimeter": ptOuterWall, "wall-outer": ptOuterWall,
	"inner wall": ptInnerWall, "perimeter": ptInnerWall, "wall-inner": ptInnerWall,
	"overhang wall": ptOverhang, "overhang perimeter": ptOverhang,
	"sparse infill": ptSparseInfill, "internal infill": ptSparseInfill, "fill": ptSparseInfill,
	"internal solid infill": ptSolidInfill, "solid infill": ptSolidInfill,
	"top surface": ptTopSurface, "top solid infill": ptTopSurface, "ironing": ptTopSurface, "skin": ptTopSurface,
	"bottom surface": ptBottomSurface,
	"bridge":         ptBridge, "internal bridge": ptBridge, "bridge infill": ptBridge,
	"support": ptSupport, "support material": ptSupport, "support transition": ptSupport,
	"support interface": ptSupportInterface, "support material interface": ptSupportInterface, "support-interface": ptSupportInterface,
	"brim": ptBrim, "skirt": ptBrim, "skirt/brim": ptBrim,
	"gap infill": ptGapInfill, "gap fill": ptGapInfill,
	"prime tower": ptPrimeTower, "wipe tower": ptPrimeTower, "prime-tower": ptPrimeTower,
	"custom": ptSkip,
}

var pow10 = [...]float64{1, 1e-1, 1e-2, 1e-3, 1e-4, 1e-5, 1e-6, 1e-7, 1e-8, 1e-9}

// parseDecimal reads a plain decimal number; it is the hot path for files with millions of moves.
func parseDecimal(b []byte) (float64, int) {
	i, neg := 0, false
	if i < len(b) && (b[i] == '-' || b[i] == '+') {
		neg = b[i] == '-'
		i++
	}
	var mant uint64
	frac, digits, dot := 0, 0, false
	for ; i < len(b); i++ {
		c := b[i]
		if c == '.' && !dot {
			dot = true
			continue
		}
		if c < '0' || c > '9' {
			break
		}
		if digits < 17 && frac < 9 {
			mant = mant*10 + uint64(c-'0')
			digits++
			if dot {
				frac++
			}
		} else if !dot {
			return 0, 0 // absurdly long integer
		}
	}
	if digits == 0 {
		return 0, 0
	}
	v := float64(mant) * pow10[frac]
	if neg {
		v = -v
	}
	return v, i
}

type gcodeMove struct {
	x, y, z, e, i, j             float64
	hasX, hasY, hasZ, hasE, hasC bool
}

func parseGcodeMove(b []byte) (m gcodeMove) {
	for p := 0; p < len(b); {
		c := b[p]
		p++
		if c == ';' {
			break
		}
		if c < 'A' || c > 'Z' {
			continue
		}
		v, n := parseDecimal(b[p:])
		if n == 0 {
			continue
		}
		p += n
		switch c {
		case 'X':
			m.x, m.hasX = v, true
		case 'Y':
			m.y, m.hasY = v, true
		case 'Z':
			m.z, m.hasZ = v, true
		case 'E':
			m.e, m.hasE = v, true
		case 'I':
			m.i, m.hasC = v, true
		case 'J':
			m.j, m.hasC = v, true
		}
	}
	return m
}

type previewBuilder struct {
	m          *PreviewModel
	x, y, z, e float64
	absXYZ     bool
	absE       bool
	typ        byte
	tool       byte
	width      float64
	height     float64
	layer      int // current layer index, -1 before the first one
	newLayer   bool
	sawMarkers bool
	sawTypes   bool
	offset     int64
	runOpen    bool
	lastX      float64 // last stored point
	lastY      float64
	pending    [][2]float64 // points since then that still lie on a straight line
	full       bool
}

func (b *previewBuilder) store(x, y float64) {
	b.m.Pts = append(b.m.Pts, quantize(x), quantize(y))
	b.lastX, b.lastY = x, y
	b.pending = b.pending[:0]
}

func quantize(v float64) int16 {
	return int16(math.Round(math.Max(-327, math.Min(327, v)) * previewUnits))
}

func (b *previewBuilder) closeRun() {
	if b.runOpen && len(b.pending) > 0 {
		p := b.pending[len(b.pending)-1]
		b.store(p[0], p[1])
	}
	b.runOpen = false
}

// onChord reports whether every skipped point stays within tolerance of last -> (x, y).
func (b *previewBuilder) onChord(x, y float64) bool {
	dx, dy := x-b.lastX, y-b.lastY
	l2 := dx*dx + dy*dy
	if l2 < 1e-9 {
		return len(b.pending) == 0
	}
	for _, p := range b.pending {
		px, py := p[0]-b.lastX, p[1]-b.lastY
		cross := px*dy - py*dx
		if cross*cross > previewTolerance*previewTolerance*l2 {
			return false
		}
		if t := (px*dx + py*dy) / l2; t < 0 || t > 1 {
			return false // the path doubled back
		}
	}
	return true
}

func (b *previewBuilder) extrudeTo(x, y float64) {
	if b.typ == ptSkip || b.full {
		b.closeRun()
		return
	}
	if b.newLayer || b.layer < 0 {
		b.closeRun()
		h := b.height
		if h <= 0 {
			h = b.z
			if n := len(b.m.Layers); n > 0 && b.z > float64(b.m.Layers[n-1].Z) {
				h = b.z - float64(b.m.Layers[n-1].Z)
			}
			h = math.Max(0.04, math.Min(h, 1.2))
		}
		b.m.Layers = append(b.m.Layers, previewLayer{Z: float32(b.z), Height: float32(h), Run: uint32(len(b.m.Runs)), Offset: uint32(b.offset)})
		b.layer = len(b.m.Layers) - 1
		b.newLayer = false
	}
	if !b.runOpen {
		if b.m.points() >= previewHardPoints {
			b.full = true
			return
		}
		b.m.Runs = append(b.m.Runs, previewRun{Start: uint32(b.m.points()), Layer: uint32(b.layer), Width: uint16(b.width * previewUnits), Type: b.typ, Tool: b.tool})
		b.runOpen = true
		b.store(b.x, b.y)
	}
	if !b.onChord(x, y) || len(b.pending) >= 48 {
		if n := len(b.pending); n > 0 {
			p := b.pending[n-1]
			b.store(p[0], p[1])
		}
	}
	b.pending = append(b.pending, [2]float64{x, y})
}

func (b *previewBuilder) move(kind byte, mv gcodeMove) {
	nx, ny, nz := b.x, b.y, b.z
	if mv.hasX {
		nx = mv.x
		if !b.absXYZ {
			nx += b.x
		}
	}
	if mv.hasY {
		ny = mv.y
		if !b.absXYZ {
			ny += b.y
		}
	}
	if mv.hasZ {
		nz = mv.z
		if !b.absXYZ {
			nz += b.z
		}
	}
	de := 0.0
	if mv.hasE {
		de = mv.e
		if b.absE {
			de -= b.e
			b.e = mv.e
		}
	}
	moved := math.Abs(nx-b.x)+math.Abs(ny-b.y) > 0.001
	arc := (kind == '2' || kind == '3') && mv.hasC
	if de <= 0 || !(moved || arc) {
		b.closeRun()
		b.x, b.y, b.z = nx, ny, nz
		return
	}
	// Files without layer comments: a new height that is actually printed on starts a layer.
	if !b.sawMarkers && b.layer >= 0 && math.Abs(nz-float64(b.m.Layers[b.layer].Z)) > 0.02 {
		b.newLayer = true
	}
	b.z = nz
	if arc {
		b.arcTo(kind == '2', nx, ny, b.x+mv.i, b.y+mv.j)
	} else {
		b.extrudeTo(nx, ny)
	}
	b.x, b.y = nx, ny
}

func (b *previewBuilder) arcTo(clockwise bool, nx, ny, cx, cy float64) {
	r := math.Hypot(b.x-cx, b.y-cy)
	a0, a1 := math.Atan2(b.y-cy, b.x-cx), math.Atan2(ny-cy, nx-cx)
	sweep := a1 - a0
	if clockwise && sweep >= -1e-6 {
		sweep -= 2 * math.Pi
	} else if !clockwise && sweep <= 1e-6 {
		sweep += 2 * math.Pi
	}
	steps := int(math.Ceil(math.Abs(sweep) * math.Max(r, 0.1) / 0.6))
	steps = max(2, min(steps, 180))
	for i := 1; i < steps; i++ {
		a := a0 + sweep*float64(i)/float64(steps)
		x, y := cx+r*math.Cos(a), cy+r*math.Sin(a)
		b.extrudeTo(x, y)
		b.x, b.y = x, y
	}
	b.extrudeTo(nx, ny)
}

func commentValue(line []byte, keys ...string) ([]byte, bool) {
	for _, k := range keys {
		if len(line) >= len(k) && string(line[:len(k)]) == k {
			return bytes.TrimSpace(line[len(k):]), true
		}
	}
	return nil, false
}

func (b *previewBuilder) comment(line []byte, info *GcodeAnalysis) {
	if v, ok := commentValue(line, ";TYPE:", "; FEATURE:", ";FEATURE:"); ok {
		b.closeRun()
		b.sawTypes = true
		t, known := previewTypes[strings.ToLower(string(v))]
		if !known {
			t = ptInnerWall // a feature we do not know is still plastic
		}
		b.typ = t
		return
	}
	if _, ok := commentValue(line, ";LAYER_CHANGE", "; CHANGE_LAYER", ";LAYER:"); ok {
		b.closeRun()
		b.sawMarkers, b.newLayer = true, true
		return
	}
	if v, ok := commentValue(line, ";WIDTH:", "; LINE_WIDTH:"); ok {
		if w, n := parseDecimal(v); n > 0 && w > 0.05 && w < 5 {
			if math.Abs(w-b.width) > 0.03 {
				b.closeRun()
				b.width = w
			}
		}
		return
	}
	if v, ok := commentValue(line, ";HEIGHT:", "; LAYER_HEIGHT:"); ok {
		if h, n := parseDecimal(v); n > 0 && h > 0.02 && h < 3 {
			b.height = h
		}
		return
	}
	if bytes.IndexByte(line, '=') > 0 {
		info.readComment(string(line))
	}
}

// ParsePreview reads a G-code file into a PreviewModel.
func ParsePreview(path string) (*PreviewModel, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}

	m := &PreviewModel{FileSize: st.Size()}
	b := &previewBuilder{m: m, absXYZ: true, absE: true, typ: ptUntyped, width: 0.45, layer: -1}
	info := &GcodeAnalysis{}
	r := bufio.NewReaderSize(f, 256*1024)
	for {
		raw, rerr := r.ReadSlice('\n')
		if errors.Is(rerr, bufio.ErrBufferFull) {
			// Longer than any move: skip the rest of the line.
			n := len(raw)
			for errors.Is(rerr, bufio.ErrBufferFull) {
				raw, rerr = r.ReadSlice('\n')
				n += len(raw)
			}
			b.offset += int64(n)
			raw = nil
		}
		line := bytes.TrimSpace(raw)
		if len(line) > 1 {
			switch c := line[0]; {
			case c == ';':
				b.comment(line, info)
			case c == 'G' && (len(line) == 2 || line[2] == ' ') && line[1] <= '3' && line[1] >= '0':
				b.move(line[1], parseGcodeMove(line[2:]))
			case c == 'G':
				word, rest, _ := bytes.Cut(line, []byte(" "))
				switch string(word) {
				case "G90":
					b.absXYZ = true
				case "G91":
					b.absXYZ = false
				case "G92":
					mv := parseGcodeMove(rest)
					if mv.hasE {
						b.e = mv.e
					}
				}
			case c == 'M':
				word, _, _ := bytes.Cut(line, []byte(" "))
				switch string(word) {
				case "M82":
					b.absE = true
				case "M83":
					b.absE = false
				}
			case c == 'T':
				if t, ok := parseToolCommand(string(line)); ok {
					b.closeRun()
					b.tool = byte(t)
				}
			}
		}
		b.offset += int64(len(raw))
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	b.closeRun()
	if len(m.Runs) == 0 {
		return nil, fmt.Errorf("no printed paths found")
	}
	m.Colors, m.Materials = info.FilamentColors, info.FilamentTypes
	for i := range m.Runs {
		if m.Runs[i].Type == ptUntyped {
			if b.sawTypes {
				m.Runs[i].Type = ptSkip // start code before the first named feature
			} else {
				m.Runs[i].Type = ptOuterWall // slicer without feature names
			}
		}
	}
	m.Simplified = b.full
	m.reduce()
	m.measure()
	if len(m.Runs) == 0 {
		return nil, fmt.Errorf("no printed paths found")
	}
	return m, nil
}

// reduce drops start code, and hidden infill when the model would be too large to load quickly.
func (m *PreviewModel) reduce() {
	perType := map[byte]int{}
	for i, r := range m.Runs {
		perType[r.Type] += int(m.runEnd(i) - r.Start)
	}
	drop := map[byte]bool{ptSkip: true}
	total := m.points() - perType[ptSkip]
	for _, t := range []byte{ptSparseInfill, ptSolidInfill, ptGapInfill, ptInnerWall} {
		if total <= previewMaxPoints {
			break
		}
		if perType[t] > 0 {
			drop[t] = true
			total -= perType[t]
			m.Simplified = true
		}
	}
	// Still too large: keep every n-th layer and stretch it over the gap.
	keepEvery := uint32(1)
	if total > previewMaxPoints {
		keepEvery = uint32(math.Ceil(float64(total) / previewMaxPoints))
		m.Simplified = true
	}

	runs, pts := m.Runs[:0], m.Pts[:0]
	next := 0 // next layer whose Run index still has to be set
	for i := 0; i < len(m.Runs); i++ {
		r, end := m.Runs[i], m.runEnd(i)
		for next <= int(r.Layer) {
			m.Layers[next].Run = uint32(len(runs))
			next++
		}
		if drop[r.Type] || r.Layer%keepEvery != 0 || end-r.Start < 2 {
			continue
		}
		start := uint32(len(pts) / 2)
		pts = append(pts, m.Pts[r.Start*2:end*2]...)
		r.Start = start
		// runs and m.Runs share memory; writing here is safe because len(runs) <= i, but the
		// next iteration needs m.Runs[i+1] untouched, which holds for the same reason.
		runs = append(runs, r)
	}
	for ; next < len(m.Layers); next++ {
		m.Layers[next].Run = uint32(len(runs))
	}
	m.Runs, m.Pts = runs, pts
	if keepEvery > 1 {
		for i := range m.Layers {
			m.Layers[i].Height *= float32(keepEvery)
		}
	}
}

func (m *PreviewModel) measure() {
	m.Min = [3]float64{math.Inf(1), math.Inf(1), 0}
	m.Max = [3]float64{math.Inf(-1), math.Inf(-1), 0}
	for i := 0; i+1 < len(m.Pts); i += 2 {
		x, y := float64(m.Pts[i])/previewUnits, float64(m.Pts[i+1])/previewUnits
		m.Min[0], m.Max[0] = math.Min(m.Min[0], x), math.Max(m.Max[0], x)
		m.Min[1], m.Max[1] = math.Min(m.Min[1], y), math.Max(m.Max[1], y)
	}
	for _, l := range m.Layers {
		m.Max[2] = math.Max(m.Max[2], float64(l.Z))
	}
}

// WriteTo writes the "OS1M" format (little endian, every block 4-byte aligned):
//
//	"OS1M", u32 version, u32 header length, JSON header padded with spaces
//	layers: f32 z, f32 height, u32 first run, u32 file offset
//	runs:   u32 first point, u32 layer, u16 width, u8 type, u8 tool
//	points: i16 x, i16 y in 1/100 mm
func (m *PreviewModel) WriteTo(w io.Writer) (int64, error) {
	hdr, err := json.Marshal(map[string]any{
		"layers": len(m.Layers), "runs": len(m.Runs), "points": m.points(), "units": previewUnits,
		"min": m.Min, "max": m.Max, "colors": m.Colors, "materials": m.Materials,
		"file_size": m.FileSize, "simplified": m.Simplified,
	})
	if err != nil {
		return 0, err
	}
	for len(hdr)%4 != 0 {
		hdr = append(hdr, ' ')
	}
	bw := bufio.NewWriterSize(w, 64*1024)
	bw.WriteString("OS1M")
	for _, v := range []any{uint32(1), uint32(len(hdr)), hdr, m.Layers, m.Runs, m.Pts} {
		if err := binary.Write(bw, binary.LittleEndian, v); err != nil {
			return 0, err
		}
	}
	return 0, bw.Flush()
}
