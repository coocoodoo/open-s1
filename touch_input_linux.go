//go:build linux

package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"syscall"
	"unsafe"
)

// Linux evdev Capacitive Touchscreen Driver for Anycubic Kobra S1 (/dev/input/event0, fts_ts)
// Supports both Multi-Touch Type B (ABS_MT_POSITION_X/Y + TRACKING_ID) and Single-Touch (ABS_X/Y + BTN_TOUCH)
// Applies exact 180-degree rotation matching stock /etc/profile.

const (
	evSyn = 0x00
	evKey = 0x01
	evAbs = 0x03

	btnTouch = 0x14a

	absX         = 0x00
	absY         = 0x01
	absMtPosX    = 0x35
	absMtPosY    = 0x36
	absMtTrackID = 0x39

	// EVIOCGABS(abs) = _IOR('E', 0x40 + abs, struct input_absinfo[24 bytes])
	eviocGAbsBase = 0x80184540
)

type inputAbsInfo struct {
	Value      int32
	Minimum    int32
	Maximum    int32
	Fuzz       int32
	Flat       int32
	Resolution int32
}

// 32-bit ARM Linux struct input_event (16 bytes: tv_sec u32, tv_usec u32, type u16, code u16, value i32)
type inputEvent32 struct {
	Sec   uint32
	Usec  uint32
	Type  uint16
	Code  uint16
	Value int32
}

func openTouchDevice(screenW, screenH int) (*os.File, string, int32, int32, int32, int32) {
	candidates := []string{"/dev/input/event0", "/dev/input/event1", "/dev/input/event2", "/dev/input/event3"}
	for _, dev := range candidates {
		f, err := os.Open(dev)
		if err != nil {
			continue
		}
		var ax, ay, mx, my inputAbsInfo
		_ = ioctl(f.Fd(), uintptr(eviocGAbsBase+absX), unsafe.Pointer(&ax))
		_ = ioctl(f.Fd(), uintptr(eviocGAbsBase+absY), unsafe.Pointer(&ay))
		_ = ioctl(f.Fd(), uintptr(eviocGAbsBase+absMtPosX), unsafe.Pointer(&mx))
		_ = ioctl(f.Fd(), uintptr(eviocGAbsBase+absMtPosY), unsafe.Pointer(&my))

		minX, maxX := ax.Minimum, ax.Maximum
		minY, maxY := ay.Minimum, ay.Maximum
		if mx.Maximum > maxX {
			minX, maxX = mx.Minimum, mx.Maximum
		}
		if my.Maximum > maxY {
			minY, maxY = my.Minimum, my.Maximum
		}
		if maxX > 0 && maxY > 0 {
			return f, dev, minX, maxX, minY, maxY
		}
		// Fallback: event0 is the known Kobra S1 fts_ts device even if EVIOCGABS reports 0
		if dev == "/dev/input/event0" {
			return f, dev, 0, int32(screenW - 1), 0, int32(screenH - 1)
		}
		f.Close()
	}
	return nil, "", 0, int32(screenW - 1), 0, int32(screenH - 1)
}

func startTouchReader(ctx context.Context, screenW, screenH int, rotate180 bool, out chan<- TouchEvent) {
	go func() {
		f, dev, minX, maxX, minY, maxY := openTouchDevice(screenW, screenH)
		if f == nil {
			log.Printf("[touch] no /dev/input/event* touchscreen found")
			return
		}
		defer f.Close()
		log.Printf("[touch] active on %s (raw X:%d..%d Y:%d..%d -> %dx%d rot180=%v)",
			dev, minX, maxX, minY, maxY, screenW, screenH, rotate180)

		go func() {
			<-ctx.Done()
			f.Close()
		}()

		mapCoord := func(raw, lo, hi, limit int32) int {
			if hi <= lo {
				return int(raw)
			}
			v := (int64(raw-lo) * int64(limit-1)) / int64(hi-lo)
			if v < 0 {
				v = 0
			}
			if v >= int64(limit) {
				v = int64(limit - 1)
			}
			return int(v)
		}

		var rawX, rawY int32
		var touching, prevTouching bool
		var buf [16]byte

		for {
			n, err := syscall.Read(int(f.Fd()), buf[:])
			if err != nil || n < 16 {
				if ctx.Err() != nil {
					return
				}
				continue
			}
			ev := inputEvent32{
				Sec:   binary.LittleEndian.Uint32(buf[0:4]),
				Usec:  binary.LittleEndian.Uint32(buf[4:8]),
				Type:  binary.LittleEndian.Uint16(buf[8:10]),
				Code:  binary.LittleEndian.Uint16(buf[10:12]),
				Value: int32(binary.LittleEndian.Uint32(buf[12:16])),
			}

			switch ev.Type {
			case evAbs:
				switch ev.Code {
				case absX, absMtPosX:
					rawX = ev.Value
				case absY, absMtPosY:
					rawY = ev.Value
				case absMtTrackID:
					touching = ev.Value >= 0
				}
			case evKey:
				if ev.Code == btnTouch {
					touching = ev.Value != 0
				}
			case evSyn:
				if touching != prevTouching {
					sx := mapCoord(rawX, minX, maxX, int32(screenW))
					sy := mapCoord(rawY, minY, maxY, int32(screenH))
					if rotate180 {
						sx = screenW - 1 - sx
						sy = screenH - 1 - sy
					}
					select {
					case out <- TouchEvent{X: sx, Y: sy, Down: touching}:
					default:
					}
					prevTouching = touching
				}
			}
		}
	}()
}

// Helper for USB diagnostics
func describeTouchDevice() string {
	f, dev, minX, maxX, minY, maxY := openTouchDevice(800, 480)
	if f == nil {
		return "none"
	}
	f.Close()
	return fmt.Sprintf("%s (X:%d..%d Y:%d..%d)", dev, minX, maxX, minY, maxY)
}
