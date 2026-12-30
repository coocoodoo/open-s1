package main

import (
	"strings"
	"time"
	"unicode/utf8"
)

// A keyboard for the touchscreen, to type a Wi-Fi password or a name. It has every sign of an
// ordinary keyboard, because a password may have any of them.

// touchText is a line that is being typed.
type touchText struct {
	text    string
	max     int
	secret  bool // shown as dots
	show    bool // until somebody wants to see it
	shift   bool // the next letter only
	caps    bool // all of them
	symbols bool
	typedAt time.Time
}

const (
	keysY     = 148
	keyW      = 63
	keyH      = 59
	keyGap    = 6
	keyRows   = 5
	lastShown = 1500 * time.Millisecond // the letter just typed can be read for this long
)

var (
	keyLetters = [4]string{"1234567890", "qwertyuiop", "asdfghjkl", "zxcvbnm"}
	keySigns   = [4]string{"1234567890", "!@#$%^&*()", "-_=+[]{}\\|", ";:'\",.?/"}
	keyMoreL   = "-_.@" // next to the space bar
	keyMoreS   = "<>~`"
)

func (k *touchText) add(s string) {
	if len(k.text)+len(s) > k.max {
		return
	}
	k.text += s
	k.typedAt = time.Now()
	k.shift = false
}

func (k *touchText) letter(r rune) {
	s := string(r)
	if k.shift || k.caps {
		s = strings.ToUpper(s)
	}
	k.add(s)
}

func (k *touchText) back() {
	_, n := utf8.DecodeLastRuneInString(k.text)
	k.text = k.text[:len(k.text)-n]
	k.typedAt = time.Time{}
}

// pressShift: once for one capital letter, twice for all of them, and once more to end it.
func (k *touchText) pressShift() {
	switch {
	case k.caps:
		k.caps, k.shift = false, false
	case k.shift:
		k.caps, k.shift = true, false
	default:
		k.shift = true
	}
}

// visible is the line as it is drawn.
func (k *touchText) visible() string {
	if !k.secret || k.show || k.text == "" {
		return k.text
	}
	n := utf8.RuneCountInString(k.text)
	if time.Since(k.typedAt) < lastShown {
		_, size := utf8.DecodeLastRuneInString(k.text)
		return strings.Repeat("•", n-1) + k.text[len(k.text)-size:]
	}
	return strings.Repeat("•", n)
}

// textField draws the line, with "Show" for a secret one and "Clear". Of a line that is too long
// the end is shown: that is where it is being typed.
func (a *TouchApp) textField(y int, k *touchText, hint string) {
	c, th := a.canvas, CurrentTheme()
	const bw, h = 78, 48
	w := pageW - bw - 8
	if k.secret {
		w -= bw + 8
	}
	c.FillRoundRect(pageX, y, w, h, 10, th.Surface)
	c.StrokeRoundRect(pageX, y, w, h, 10, th.Accent)
	x := pageX + 16
	if k.text == "" {
		c.DrawTTF(x+8, y+h/2-10, FontMD, hint, th.Muted)
	} else {
		line := k.visible()
		tw, _ := c.MeasureTTF(FontTitle, line)
		for tw > w-40 {
			_, n := utf8.DecodeRuneInString(line)
			line = line[n:]
			tw, _ = c.MeasureTTF(FontTitle, line)
		}
		c.DrawTTF(x, y+h/2-12, FontTitle, line, th.Text)
		x += tw + 3
	}
	c.FillRect(x, y+11, 2, h-22, th.Accent)
	if k.secret {
		label := "Show"
		if k.show {
			label = "Hide"
		}
		a.btn(Rect{pageX + w + 8, y, bw, h}, "kb_show", "", label, btnPlain, func() { k.show = !k.show })
	}
	a.btn(Rect{pageR - bw, y, bw, h}, "kb_clear", "", "Clear", btnPlain, func() { k.text = "" })
}

// keyboard draws the keys below the line. done is the label of the key that ends it.
func (a *TouchApp) keyboard(k *touchText, done string, ready bool, enter func()) {
	rows, more := keyLetters, keyMoreL
	if k.symbols {
		rows, more = keySigns, keyMoreS
	}
	rowY := func(i int) int { return keysY + i*(keyH+keyGap) }
	key := func(x, y int, r rune) {
		label := string(r)
		letter := r >= 'a' && r <= 'z'
		if letter && (k.shift || k.caps) {
			label = strings.ToUpper(label)
		}
		id, r0, bg := "kb_"+string(r), Rect{x, y, keyW, keyH}, CurrentTheme().SurfaceAlt
		a.canvas.DrawBtnIcon(r0, "", label, bg, bg, CurrentTheme().Text, FontLG, a.pressedID == id)
		a.hit(r0, id, func() {
			if letter {
				k.letter(r) // asks for shift now, not when it was drawn
			} else {
				k.add(string(r))
			}
		})
	}
	const wide = 97
	for i, row := range rows {
		x := pageX + (pageW-len(row)*(keyW+keyGap)+keyGap)/2
		if i == 3 { // between shift and backspace, or left of backspace
			x = pageX + wide + keyGap + 2
			if k.symbols {
				x = pageX + 2
			}
		}
		for j, r := range row {
			key(x+j*(keyW+keyGap), rowY(i), r)
		}
	}
	if !k.symbols {
		kind, label := btnPlain, "Shift"
		if k.shift || k.caps {
			kind = btnOn
		}
		if k.caps {
			label = "CAPS"
		}
		a.btn(Rect{pageX + 2, rowY(3), wide, keyH}, "kb_shift", "", label, kind, k.pressShift)
	}
	a.btn(Rect{pageR - 2 - wide, rowY(3), wide, keyH}, "kb_back", "", "Delete", btnPlain, k.back)

	y, x := rowY(4), pageX+2
	other := "#+="
	if k.symbols {
		other = "abc"
	}
	a.btn(Rect{x, y, wide, keyH}, "kb_other", "", other, btnPlain, func() { k.symbols = !k.symbols })
	x += wide + keyGap
	for i, r := range more {
		if i == 2 { // the space bar sits between the two pairs
			a.btn(Rect{x, y, 120, keyH}, "kb_space", "", "space", btnPlain, func() { k.add(" ") })
			x += 120 + keyGap
		}
		key(x, y, r)
		x += keyW + keyGap
	}
	kind := btnPlain
	if ready {
		kind = btnPrimary
	}
	a.btn(Rect{x, y, pageR - 2 - x, keyH}, "kb_go", "", done, kind, enter)
}

// isKey says that a button is a key: what lies around it means the same after it was pressed.
func isKey(id string) bool { return strings.HasPrefix(id, "kb_") && id != "kb_go" }
