package main

import (
	"bytes"
	"embed"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"github.com/srwiley/oksvg"
	"github.com/srwiley/rasterx"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

//go:embed assets/fonts/*.ttf assets/icons/*.svg assets/art/*.svg
var uiAssetsFS embed.FS

type Color struct {
	R, G, B byte
}

func (c Color) RGBA() color.RGBA { return color.RGBA{R: c.R, G: c.G, B: c.B, A: 255} }

type Theme struct {
	Name         string // "dark" or "light"
	Bg           Color
	Topbar       Color
	Surface      Color
	SurfaceAlt   Color
	SurfaceHover Color
	Border       Color
	Divider      Color
	Text         Color
	Muted        Color
	PrimaryBg    Color
	PrimaryText  Color
	TabLine      Color
	Accent       Color
	AccentBg     Color
	Nozzle       Color
	NozzleBg     Color
	Bed          Color
	BedBg        Color
	Amber        Color
	AmberBg      Color
	Danger       Color
	DangerBg     Color
	DangerSolid  Color
	Purple       Color
	White        Color
	Ok           Color // healthy or connected; the accent would read as a warning
}

var ThemeDark = Theme{
	Name:         "dark",
	Bg:           Color{20, 20, 20},
	Topbar:       Color{38, 38, 38},
	Surface:      Color{38, 38, 38},
	SurfaceAlt:   Color{56, 56, 56},
	SurfaceHover: Color{72, 72, 72},
	Border:       Color{62, 62, 62},
	Divider:      Color{54, 54, 54},
	Text:         Color{240, 240, 240},
	Muted:        Color{160, 160, 160},
	PrimaryBg:    Color{255, 138, 31},
	PrimaryText:  Color{32, 16, 0},
	TabLine:      Color{255, 138, 31},
	Accent:       Color{255, 138, 31},
	AccentBg:     Color{70, 41, 15},
	Nozzle:       Color{255, 111, 97},
	NozzleBg:     Color{69, 35, 31},
	Bed:          Color{108, 182, 255},
	BedBg:        Color{30, 52, 72},
	Amber:        Color{255, 210, 74},
	AmberBg:      Color{69, 58, 23},
	Danger:       Color{255, 123, 114},
	DangerBg:     Color{69, 33, 31},
	DangerSolid:  Color{217, 58, 52},
	Purple:       Color{183, 156, 255},
	White:        Color{255, 255, 255},
	Ok:           Color{95, 208, 122},
}

var ThemeLight = Theme{
	Name:         "light",
	Bg:           Color{241, 242, 240},
	Topbar:       Color{255, 255, 255},
	Surface:      Color{255, 255, 255},
	SurfaceAlt:   Color{236, 238, 234},
	SurfaceHover: Color{222, 226, 218},
	Border:       Color{217, 221, 213},
	Divider:      Color{228, 231, 225},
	Text:         Color{27, 30, 24},
	Muted:        Color{102, 108, 97},
	PrimaryBg:    Color{255, 138, 31},
	PrimaryText:  Color{32, 16, 0},
	TabLine:      Color{184, 78, 0},
	Accent:       Color{184, 78, 0},
	AccentBg:     Color{255, 231, 207},
	Nozzle:       Color{201, 55, 44},
	NozzleBg:     Color{253, 229, 227},
	Bed:          Color{31, 111, 196},
	BedBg:        Color{220, 235, 250},
	Amber:        Color{134, 101, 0},
	AmberBg:      Color{251, 240, 200},
	Danger:       Color{203, 47, 41},
	DangerBg:     Color{253, 229, 227},
	DangerSolid:  Color{208, 49, 43},
	Purple:       Color{109, 69, 201},
	White:        Color{255, 255, 255},
	Ok:           Color{31, 138, 59},
}

// Persistent global Dark/Light theme state shared between Touch OS & Web UI
var (
	themeMu    sync.RWMutex
	activeMode = "dark"
	themeFile  = "/userdata/opens1/ui_theme.txt"
)

func InitTheme(baseDir string) {
	if baseDir != "" {
		themeFile = filepath.Join(baseDir, "ui_theme.txt")
	}
	if b, err := os.ReadFile(themeFile); err == nil {
		m := strings.TrimSpace(string(b))
		if m == "light" || m == "dark" {
			themeMu.Lock()
			activeMode = m
			themeMu.Unlock()
		}
	}
}

func GetThemeMode() string {
	themeMu.RLock()
	defer themeMu.RUnlock()
	return activeMode
}

func SetThemeMode(mode string) {
	if mode != "light" {
		mode = "dark"
	}
	themeMu.Lock()
	activeMode = mode
	file := themeFile
	themeMu.Unlock()
	// Written off the screen's own thread: this was the one save a tap still waited for.
	themeSaver.save(func() {
		_ = os.MkdirAll(filepath.Dir(file), 0755)
		_ = os.WriteFile(file, []byte(GetThemeMode()+"\n"), 0644)
	})
}

var themeSaver saver

func CurrentTheme() Theme {
	if GetThemeMode() == "light" {
		return ThemeLight
	}
	return ThemeDark
}

type Rect struct {
	X, Y, W, H int
}

func (r Rect) Contains(px, py int) bool {
	return px >= r.X && px < r.X+r.W && py >= r.Y && py < r.Y+r.H
}

type UIButton struct {
	Rect   Rect
	ID     string
	Action func()
}

type FontStyle int

const (
	FontXS FontStyle = iota
	FontSM
	FontSMBold
	FontMD
	FontMDBold
	FontLG
	FontXL
	FontTitle // page titles and card values, regular weight
	FontHuge  // print progress
)

type AssetEngine struct {
	faces    map[FontStyle]font.Face
	regular  *opentype.Font
	svgMu    sync.RWMutex
	svgCache map[string]*image.Alpha
}

var (
	globalAssetsOnce sync.Once
	globalAssets     *AssetEngine
)

func GetAssetEngine() *AssetEngine {
	globalAssetsOnce.Do(func() {
		ae := &AssetEngine{
			faces:    make(map[FontStyle]font.Face),
			svgCache: make(map[string]*image.Alpha),
		}
		ae.loadFonts()
		globalAssets = ae
	})
	return globalAssets
}

func (ae *AssetEngine) loadFonts() {
	regBytes, err1 := uiAssetsFS.ReadFile("assets/fonts/Sans-Regular.ttf")
	boldBytes, err2 := uiAssetsFS.ReadFile("assets/fonts/Sans-SemiBold.ttf")
	if err1 != nil || err2 != nil {
		return
	}
	regFont, err1 := opentype.Parse(regBytes)
	boldFont, err2 := opentype.Parse(boldBytes)
	if err1 != nil || err2 != nil {
		return
	}
	ae.regular = regFont
	mk := func(f *opentype.Font, sz float64) font.Face {
		face, _ := opentype.NewFace(f, &opentype.FaceOptions{
			Size:    sz,
			DPI:     72,
			Hinting: font.HintingFull,
		})
		return newCachedFace(face)
	}
	ae.faces[FontXS] = mk(regFont, 11.5)
	ae.faces[FontSM] = mk(regFont, 13.0)
	ae.faces[FontSMBold] = mk(boldFont, 13.0)
	ae.faces[FontMD] = mk(regFont, 14.5)
	ae.faces[FontMDBold] = mk(boldFont, 14.5)
	ae.faces[FontLG] = mk(boldFont, 18.0)
	ae.faces[FontXL] = mk(boldFont, 26.0)
	ae.faces[FontTitle] = mk(regFont, 19.0)
	ae.faces[FontHuge] = mk(boldFont, 52.0)
}

func (ae *AssetEngine) getSVGMask(name string, size int) *image.Alpha {
	key := fmt.Sprintf("%s@%d", name, size)
	ae.svgMu.RLock()
	if m, ok := ae.svgCache[key]; ok {
		ae.svgMu.RUnlock()
		return m
	}
	ae.svgMu.RUnlock()

	raw, err := uiAssetsFS.ReadFile("assets/icons/" + name + ".svg")
	if err != nil {
		return nil
	}
	icon, err := oksvg.ReadIconStream(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	icon.SetTarget(0, 0, float64(size), float64(size))
	rgba := image.NewRGBA(image.Rect(0, 0, size, size))
	scanner := rasterx.NewScannerGV(size, size, rgba, rgba.Bounds())
	dasher := rasterx.NewDasher(size, size, scanner)
	icon.Draw(dasher, 1.0)

	mask := image.NewAlpha(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			off := y*rgba.Stride + x*4
			// Use max of alpha and white-channel coverage
			a := rgba.Pix[off+3]
			mask.SetAlpha(x, y, color.Alpha{A: a})
		}
	}

	ae.svgMu.Lock()
	ae.svgCache[key] = mask
	ae.svgMu.Unlock()
	return mask
}

// drawSVGArt renders a coloured drawing from assets/art at the given height.
func drawSVGArt(name string, h int) *image.NRGBA {
	raw, err := uiAssetsFS.ReadFile("assets/art/" + name + ".svg")
	if err != nil {
		return nil
	}
	art, err := oksvg.ReadIconStream(bytes.NewReader(raw))
	if err != nil || art.ViewBox.H <= 0 {
		return nil
	}
	w := int(float64(h) * art.ViewBox.W / art.ViewBox.H)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	art.SetTarget(0, 0, float64(w), float64(h))
	art.Draw(rasterx.NewDasher(w, h, rasterx.NewScannerGV(w, h, img, img.Bounds())), 1)
	return toNRGBA(img)
}

type Canvas struct {
	W, H   int
	Img    *image.RGBA // Standard RGBA so opentype font.Drawer renders directly with AA!
	assets *AssetEngine
}

func NewCanvas(w, h int) *Canvas {
	return &Canvas{
		W:      w,
		H:      h,
		Img:    image.NewRGBA(image.Rect(0, 0, w, h)),
		assets: GetAssetEngine(),
	}
}

func packRGBA(col Color) uint32 {
	return uint32(col.R) | uint32(col.G)<<8 | uint32(col.B)<<16 | 0xFF000000
}

func (c *Canvas) Clear(col Color) {
	px := unsafe.Slice((*uint32)(unsafe.Pointer(&c.Img.Pix[0])), len(c.Img.Pix)/4)
	v := packRGBA(col)
	for i := range px {
		px[i] = v
	}
}

func (c *Canvas) BlendPixel(x, y int, col Color, alpha byte) {
	if x < 0 || y < 0 || x >= c.W || y >= c.H || alpha == 0 {
		return
	}
	off := y*c.Img.Stride + x*4
	if alpha == 255 {
		c.Img.Pix[off+0] = col.R
		c.Img.Pix[off+1] = col.G
		c.Img.Pix[off+2] = col.B
		c.Img.Pix[off+3] = 255
		return
	}
	a := int(alpha)
	ia := 255 - a
	c.Img.Pix[off+0] = byte((int(col.R)*a + int(c.Img.Pix[off+0])*ia + 127) / 255)
	c.Img.Pix[off+1] = byte((int(col.G)*a + int(c.Img.Pix[off+1])*ia + 127) / 255)
	c.Img.Pix[off+2] = byte((int(col.B)*a + int(c.Img.Pix[off+2])*ia + 127) / 255)
	c.Img.Pix[off+3] = 255
}

func (c *Canvas) FillRect(x, y, w, h int, col Color) {
	x0 := maxInt(0, x)
	y0 := maxInt(0, y)
	x1 := minInt(c.W, x+w)
	y1 := minInt(c.H, y+h)
	if x0 >= x1 || y0 >= y1 {
		return
	}
	px := unsafe.Slice((*uint32)(unsafe.Pointer(&c.Img.Pix[0])), len(c.Img.Pix)/4)
	v := packRGBA(col)
	stride := c.W
	for py := y0; py < y1; py++ {
		row := px[py*stride+x0 : py*stride+x1]
		for i := range row {
			row[i] = v
		}
	}
}

func (c *Canvas) FillRectAlpha(x, y, w, h int, col Color, alpha byte) {
	x0 := maxInt(0, x)
	y0 := maxInt(0, y)
	x1 := minInt(c.W, x+w)
	y1 := minInt(c.H, y+h)
	if alpha == 0 || x1 <= x0 || y1 <= y0 {
		return
	}
	if (x1-x0)*(y1-y0) < 1024 {
		for py := y0; py < y1; py++ {
			for px := x0; px < x1; px++ {
				c.BlendPixel(px, py, col, alpha)
			}
		}
		return
	}
	// A question or a message dims the whole screen, 384,000 pixels, with every picture, and a
	// message can stay for hours. One table for each colour replaces three divisions for each
	// pixel; the result is the same as from BlendPixel.
	a, ia := int(alpha), 255-int(alpha)
	var r, g, b [256]byte
	for v := 0; v < 256; v++ {
		r[v] = byte((int(col.R)*a + v*ia + 127) / 255)
		g[v] = byte((int(col.G)*a + v*ia + 127) / 255)
		b[v] = byte((int(col.B)*a + v*ia + 127) / 255)
	}
	for py := y0; py < y1; py++ {
		row := c.Img.Pix[py*c.Img.Stride+x0*4 : py*c.Img.Stride+x1*4]
		for i := 0; i+3 < len(row); i += 4 {
			row[i], row[i+1], row[i+2], row[i+3] = r[row[i]], g[row[i+1]], b[row[i+2]], 255
		}
	}
}

// Anti-aliased rounded rectangle fill (crisp Figma/Qt look!)
func (c *Canvas) FillRoundRect(x, y, w, h, r int, col Color) {
	if w <= 0 || h <= 0 {
		return
	}
	if r <= 0 {
		c.FillRect(x, y, w, h, col)
		return
	}
	if r*2 > w {
		r = w / 2
	}
	if r*2 > h {
		r = h / 2
	}
	c.FillRect(x+r, y, w-2*r, h, col)
	c.FillRect(x, y+r, r, h-2*r, col)
	c.FillRect(x+w-r, y+r, r, h-2*r, col)

	rf := float64(r)
	for dy := 0; dy < r; dy++ {
		for dx := 0; dx < r; dx++ {
			dist := math.Hypot(rf-0.5-float64(dx), rf-0.5-float64(dy))
			cov := rf - dist
			if cov <= 0 {
				continue
			}
			a := byte(255)
			if cov < 1.0 {
				a = byte(cov * 255)
			}
			c.BlendPixel(x+dx, y+dy, col, a)
			c.BlendPixel(x+w-1-dx, y+dy, col, a)
			c.BlendPixel(x+dx, y+h-1-dy, col, a)
			c.BlendPixel(x+w-1-dx, y+h-1-dy, col, a)
		}
	}
}

// Anti-aliased 1px rounded rectangle stroke
func (c *Canvas) StrokeRoundRect(x, y, w, h, r int, col Color) {
	if w <= 1 || h <= 1 {
		return
	}
	if r < 0 {
		r = 0
	}
	if r*2 > w {
		r = w / 2
	}
	if r*2 > h {
		r = h / 2
	}
	c.FillRect(x+r, y, w-2*r, 1, col)
	c.FillRect(x+r, y+h-1, w-2*r, 1, col)
	c.FillRect(x, y+r, 1, h-2*r, col)
	c.FillRect(x+w-1, y+r, 1, h-2*r, col)

	if r > 0 {
		rf := float64(r) - 0.5
		for dy := 0; dy < r; dy++ {
			for dx := 0; dx < r; dx++ {
				dist := math.Hypot(float64(r)-0.5-float64(dx), float64(r)-0.5-float64(dy))
				diff := math.Abs(dist - rf)
				if diff >= 1.0 {
					continue
				}
				a := byte((1.0 - diff) * 255)
				c.BlendPixel(x+dx, y+dy, col, a)
				c.BlendPixel(x+w-1-dx, y+dy, col, a)
				c.BlendPixel(x+dx, y+h-1-dy, col, a)
				c.BlendPixel(x+w-1-dx, y+h-1-dy, col, a)
			}
		}
	}
}

func (c *Canvas) FillCircle(cx, cy, r int, col Color) {
	rf := float64(r)
	for dy := -r - 1; dy <= r+1; dy++ {
		for dx := -r - 1; dx <= r+1; dx++ {
			dist := math.Hypot(float64(dx), float64(dy))
			cov := rf - dist + 0.5
			if cov <= 0 {
				continue
			}
			a := byte(255)
			if cov < 1.0 {
				a = byte(cov * 255)
			}
			c.BlendPixel(cx+dx, cy+dy, col, a)
		}
	}
}

// DrawSVG blits a cached anti-aliased SVG vector icon in any color at (x, y)
func (c *Canvas) DrawSVG(x, y, size int, name string, col Color) {
	mask := c.assets.getSVGMask(name, size)
	if mask == nil {
		return
	}
	for my := 0; my < size; my++ {
		row := my * mask.Stride
		for mx := 0; mx < size; mx++ {
			a := mask.Pix[row+mx]
			if a > 0 {
				c.BlendPixel(x+mx, y+my, col, a)
			}
		}
	}
}

func (c *Canvas) MeasureTTF(style FontStyle, text string) (int, int) {
	face := c.assets.faces[style]
	if face == nil {
		return len(text) * 8, 14
	}
	adv := font.MeasureString(face, text).Ceil()
	m := face.Metrics()
	h := (m.Ascent + m.Descent).Ceil()
	return adv, h
}

func (c *Canvas) DrawTTF(x, y int, style FontStyle, text string, col Color) {
	face := c.assets.faces[style]
	if face == nil {
		return
	}
	m := face.Metrics()
	d := &font.Drawer{
		Dst:  c.Img,
		Src:  image.NewUniform(col.RGBA()),
		Face: face,
		Dot:  fixed.P(x, y+m.Ascent.Round()),
	}
	d.DrawString(text)
}

func (c *Canvas) DrawTTFCentered(r Rect, style FontStyle, text string, col Color) {
	face := c.assets.faces[style]
	if face == nil {
		return
	}
	tw := font.MeasureString(face, text).Ceil()
	m := face.Metrics()
	tx := r.X + (r.W-tw)/2
	ty := r.Y + (r.H+m.CapHeight.Round())/2 // centre the capital letters
	d := &font.Drawer{
		Dst:  c.Img,
		Src:  image.NewUniform(col.RGBA()),
		Face: face,
		Dot:  fixed.P(tx, ty),
	}
	d.DrawString(text)
}

func (c *Canvas) DrawBtnIcon(r Rect, icon string, label string, bg, border, fg Color, style FontStyle, pressed bool) {
	if pressed {
		bg = Color{
			R: byte(minInt(255, int(bg.R)+22)),
			G: byte(minInt(255, int(bg.G)+22)),
			B: byte(minInt(255, int(bg.B)+22)),
		}
	}
	c.FillRoundRect(r.X, r.Y, r.W, r.H, 10, bg)
	if border != bg {
		c.StrokeRoundRect(r.X, r.Y, r.W, r.H, 10, border)
	}
	if icon == "" {
		c.DrawTTFCentered(r, style, label, fg)
		return
	}
	if label == "" {
		sz := 24
		c.DrawSVG(r.X+(r.W-sz)/2, r.Y+(r.H-sz)/2, sz, icon, fg)
		return
	}
	iconSz := 20
	gap := 8
	tw, _ := c.MeasureTTF(style, label)
	totalW := iconSz + gap + tw
	sx := r.X + (r.W-totalW)/2
	c.DrawSVG(sx, r.Y+(r.H-iconSz)/2, iconSz, icon, fg)
	c.DrawTTFCentered(Rect{sx + iconSz + gap, r.Y, tw, r.H}, style, label, fg)
}

func (c *Canvas) DrawProgressBar(x, y, w, h int, pct float64, trackCol, fillCol Color) {
	if pct < 0 {
		pct = 0
	}
	if pct > 1 {
		pct = 1
	}
	c.FillRoundRect(x, y, w, h, h/2, trackCol)
	fw := int(float64(w) * pct)
	if fw >= h {
		c.FillRoundRect(x, y, fw, h, h/2, fillCol)
	} else if fw > 0 {
		c.FillRect(x, y, fw, h, fillCol)
	}
}

// rows is a view of the rows y0 up to y1, without copying them.
func (c *Canvas) rows(y0, y1 int) *Canvas {
	return &Canvas{W: c.W, H: y1 - y0, Img: &image.RGBA{Pix: c.Img.Pix[y0*c.Img.Stride : y1*c.Img.Stride], Stride: c.Img.Stride, Rect: image.Rect(0, 0, c.W, y1-y0)}, assets: c.assets}
}

// RenderRotated180 converts internal RGBA -> BGRA32 (or 24/16bpp) rotated 180° in one fast pass
func (c *Canvas) RenderRotated180(dst []byte, stride, bytesPerPx int) {
	w, h := c.W, c.H
	src := c.Img.Pix
	if bytesPerPx == 4 && stride == w*4 && len(dst) >= w*h*4 {
		total := w * h
		s32 := unsafe.Slice((*uint32)(unsafe.Pointer(&src[0])), total)
		d32 := unsafe.Slice((*uint32)(unsafe.Pointer(&dst[0])), total)
		last := total - 1
		for i := 0; i < total; i++ {
			px := s32[i] // Little-endian RGBA: 0xAABBGGRR
			// Swap R and B -> BGRA: 0xAARRGGBB
			d32[last-i] = (px & 0xFF00FF00) | ((px & 0x000000FF) << 16) | ((px & 0x00FF0000) >> 16)
		}
		return
	}
	for y := 0; y < h; y++ {
		ry := h - 1 - y
		rowSrc := y * c.Img.Stride
		rowDst := ry * stride
		for x := 0; x < w; x++ {
			so := rowSrc + x*4
			do := rowDst + (w-1-x)*bytesPerPx
			r, g, b := src[so], src[so+1], src[so+2]
			switch bytesPerPx {
			case 4:
				dst[do+0], dst[do+1], dst[do+2], dst[do+3] = b, g, r, 0xFF
			case 3:
				dst[do+0], dst[do+1], dst[do+2] = b, g, r
			case 2:
				rgb565 := uint16(r>>3)<<11 | uint16(g>>2)<<5 | uint16(b>>3)
				dst[do+0] = byte(rgb565 & 0xFF)
				dst[do+1] = byte(rgb565 >> 8)
			}
		}
	}
}

// fromDisplay turns what the display holds back into a picture: the opposite of RenderRotated180.
// It is for checking from elsewhere that the display shows what was drawn.
func fromDisplay(raw []byte, w, h, stride, bytesPerPx int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	if len(raw) < (h-1)*stride+w*bytesPerPx {
		return img
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			so := (h-1-y)*stride + (w-1-x)*bytesPerPx
			do := y*img.Stride + x*4
			switch bytesPerPx {
			case 4, 3:
				img.Pix[do], img.Pix[do+1], img.Pix[do+2] = raw[so+2], raw[so+1], raw[so]
			case 2:
				v := uint16(raw[so]) | uint16(raw[so+1])<<8
				r, g, b := byte(v>>11)&0x1F, byte(v>>5)&0x3F, byte(v)&0x1F
				img.Pix[do], img.Pix[do+1], img.Pix[do+2] = r<<3|r>>2, g<<2|g>>4, b<<3|b>>2
			}
			img.Pix[do+3] = 0xFF
		}
	}
	return img
}

// drawable says that the font has this letter.
func drawable(r rune) bool {
	if r < 127 {
		return r >= 32
	}
	f := GetAssetEngine().regular
	if f == nil {
		return false
	}
	var buf sfnt.Buffer
	i, err := f.GlyphIndex(&buf, r)
	return err == nil && i != 0
}

// truncateText puts one "~" in the place of letters the font does not have. Up to 1.2.1 those were
// all letters with an accent, too.
func truncateText(s string, maxChars int) string {
	var clean []rune
	for _, r := range s {
		if drawable(r) {
			clean = append(clean, r)
		} else if len(clean) == 0 || clean[len(clean)-1] != '~' {
			clean = append(clean, '~')
		}
	}
	if len(clean) <= maxChars {
		return string(clean)
	}
	if maxChars <= 2 {
		return string(clean[:maxChars])
	}
	return string(clean[:maxChars-2]) + "…"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
