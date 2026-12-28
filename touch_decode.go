package main

// Turns what the kernel reports about the touch panel into "finger down" and "finger up". It is
// apart from the reader, which only exists on the printer, so that it can be tested.

const (
	evSyn = 0x00
	evKey = 0x01
	evAbs = 0x03

	btnTouch = 0x14a

	absX         = 0x00
	absY         = 0x01
	absMtSlot    = 0x2f
	absMtPosX    = 0x35
	absMtPosY    = 0x36
	absMtTrackID = 0x39
)

type touchDecoder struct {
	w, h                   int
	minX, maxX, minY, maxY int32
	rotate180              bool

	rawX, rawY    int32
	slot          int32
	touching, was bool
}

func (d *touchDecoder) scale(raw, lo, hi int32, limit int) int {
	if hi <= lo {
		return int(min(max(raw, 0), int32(limit-1)))
	}
	v := int64(raw-lo) * int64(limit-1) / int64(hi-lo)
	return int(min(max(v, 0), int64(limit-1)))
}

// feed takes one event. It returns a touch when the finger went down or up.
func (d *touchDecoder) feed(typ, code uint16, value int32) (TouchEvent, bool) {
	switch typ {
	case evAbs:
		switch code {
		case absMtSlot:
			d.slot = value
		case absX:
			d.rawX = value
		case absY:
			d.rawY = value
		// Only the first finger counts. A second one that lifted used to end the touch of the
		// first, at the place of the second.
		case absMtPosX:
			if d.slot == 0 {
				d.rawX = value
			}
		case absMtPosY:
			if d.slot == 0 {
				d.rawY = value
			}
		case absMtTrackID:
			if d.slot == 0 {
				d.touching = value >= 0
			}
		}
	case evKey:
		if code == btnTouch {
			d.touching = value != 0
		}
	case evSyn:
		if d.touching == d.was {
			return TouchEvent{}, false
		}
		d.was = d.touching
		x, y := d.scale(d.rawX, d.minX, d.maxX, d.w), d.scale(d.rawY, d.minY, d.maxY, d.h)
		if d.rotate180 {
			x, y = d.w-1-x, d.h-1-y
		}
		return TouchEvent{X: x, Y: y, Down: d.touching}, true
	}
	return TouchEvent{}, false
}
