//go:build linux

package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"syscall"
	"time"
	"unsafe"
)

// Linux evdev Capacitive Touchscreen Driver for Anycubic Kobra S1 (/dev/input/event0, fts_ts)
// Supports both Multi-Touch Type B (ABS_MT_POSITION_X/Y + TRACKING_ID) and Single-Touch (ABS_X/Y + BTN_TOUCH)
// Applies exact 180-degree rotation matching stock /etc/profile.

const (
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

// startTouchReader reads the touch panel for as long as the program runs. When the panel stops
// answering it is opened again: before 1.1.12 a failing read was repeated at once and for ever,
// which took the whole of the printer's one processor and left the screen standing.
func startTouchReader(ctx context.Context, screenW, screenH int, rotate180 bool, out chan<- TouchEvent) {
	go func() {
		missing := false
		for ctx.Err() == nil {
			f, dev, minX, maxX, minY, maxY := openTouchDevice(screenW, screenH)
			if f == nil {
				if !missing {
					log.Printf("[touch] no /dev/input/event* touchscreen found")
					missing = true
				}
				if !sleepOrDone(ctx, 5*time.Second) {
					return
				}
				continue
			}
			missing = false
			log.Printf("[touch] active on %s (raw X:%d..%d Y:%d..%d -> %dx%d rot180=%v)",
				dev, minX, maxX, minY, maxY, screenW, screenH, rotate180)
			readTouches(ctx, f, &touchDecoder{w: screenW, h: screenH, minX: minX, maxX: maxX, minY: minY, maxY: maxY, rotate180: rotate180}, out)
			if ctx.Err() != nil {
				return
			}
			log.Printf("[touch] %s stopped answering, it is opened again", dev)
			if !sleepOrDone(ctx, time.Second) {
				return
			}
		}
	}()
}

func sleepOrDone(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// readTouches returns when the panel has failed for a second, or when the program ends.
func readTouches(ctx context.Context, f *os.File, dec *touchDecoder, out chan<- TouchEvent) {
	stop := make(chan struct{})
	defer close(stop)
	go func() { // a read that waits for a finger is only ended by closing the panel
		select {
		case <-ctx.Done():
		case <-stop:
		}
		f.Close()
	}()
	var buf [16]byte // struct input_event on 32-bit ARM: sec, usec, type, code, value
	for fails := 0; fails < 10; {
		n, err := syscall.Read(int(f.Fd()), buf[:])
		if ctx.Err() != nil {
			return
		}
		if err == syscall.EINTR { // a signal came in between; nothing is wrong with the panel
			time.Sleep(time.Millisecond)
			continue
		}
		if err != nil || n < len(buf) {
			fails++
			time.Sleep(100 * time.Millisecond)
			continue
		}
		fails = 0
		ev, ok := dec.feed(binary.LittleEndian.Uint16(buf[8:10]), binary.LittleEndian.Uint16(buf[10:12]), int32(binary.LittleEndian.Uint32(buf[12:16])))
		if !ok {
			continue
		}
		select {
		case out <- ev:
		default: // the screen is behind; it must not hold up the panel
		}
	}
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
