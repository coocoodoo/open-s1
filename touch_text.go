package main

import (
	"image"
	"image/draw"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/math/fixed"
)

// cachedFace remembers the picture of every letter. The font library draws a letter from its
// outline each time it is asked, which was a fifth of the work for one picture of the screen.
type cachedFace struct {
	font.Face
	metrics font.Metrics

	mu     sync.Mutex
	glyphs map[rune]*cachedGlyph
	advs   map[rune]cachedAdvance
	kerns  map[[2]rune]fixed.Int26_6
}

type cachedGlyph struct {
	dr      image.Rectangle // where the letter goes when the dot is at 0,0
	mask    *image.Alpha
	advance fixed.Int26_6
	ok      bool
}

type cachedAdvance struct {
	advance fixed.Int26_6
	ok      bool
}

func newCachedFace(f font.Face) font.Face {
	if f == nil {
		return nil
	}
	return &cachedFace{Face: f, metrics: f.Metrics(), glyphs: map[rune]*cachedGlyph{}, advs: map[rune]cachedAdvance{}, kerns: map[[2]rune]fixed.Int26_6{}}
}

func (f *cachedFace) Metrics() font.Metrics { return f.metrics }

func (f *cachedFace) Glyph(dot fixed.Point26_6, r rune) (image.Rectangle, image.Image, image.Point, fixed.Int26_6, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if dot.X&63 != 0 || dot.Y&63 != 0 { // between two pixels the picture is another one
		return f.Face.Glyph(dot, r)
	}
	g := f.glyphs[r]
	if g == nil {
		g = &cachedGlyph{}
		dr, mask, maskp, advance, ok := f.Face.Glyph(fixed.Point26_6{}, r)
		g.advance, g.ok = advance, ok && mask != nil
		if g.ok {
			// The library uses one buffer for all letters, so the picture is copied.
			g.dr = dr
			g.mask = image.NewAlpha(image.Rect(0, 0, dr.Dx(), dr.Dy()))
			draw.Draw(g.mask, g.mask.Bounds(), mask, maskp, draw.Src)
		}
		if len(f.glyphs) > 4096 {
			f.glyphs = map[rune]*cachedGlyph{}
		}
		f.glyphs[r] = g
	}
	if !g.ok {
		return image.Rectangle{}, nil, image.Point{}, g.advance, false
	}
	return g.dr.Add(image.Pt(dot.X.Floor(), dot.Y.Floor())), g.mask, image.Point{}, g.advance, true
}

func (f *cachedFace) GlyphAdvance(r rune) (fixed.Int26_6, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, seen := f.advs[r]
	if !seen {
		a.advance, a.ok = f.Face.GlyphAdvance(r)
		if len(f.advs) > 4096 {
			f.advs = map[rune]cachedAdvance{}
		}
		f.advs[r] = a
	}
	return a.advance, a.ok
}

func (f *cachedFace) Kern(r0, r1 rune) fixed.Int26_6 {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, seen := f.kerns[[2]rune{r0, r1}]
	if !seen {
		k = f.Face.Kern(r0, r1)
		if len(f.kerns) > 8192 {
			f.kerns = map[[2]rune]fixed.Int26_6{}
		}
		f.kerns[[2]rune{r0, r1}] = k
	}
	return k
}
