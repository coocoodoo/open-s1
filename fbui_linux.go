//go:build linux

package main

import (
	"context"
	"image"
	"log"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Puts the touchscreen interface (touch_app.go) on the framebuffer.

const (
	fbiogetVscreenInfo = 0x4600
	fbiogetFscreenInfo = 0x4602
	fbiopanDisplay     = 0x4606
	fbioblank          = 0x4611
)

type fbFixScreeninfo struct {
	ID           [16]byte
	SmemStart    uint32
	SmemLen      uint32
	Type         uint32
	TypeAux      uint32
	Visual       uint32
	Xpanstep     uint16
	Ypanstep     uint16
	Ywrapstep    uint16
	_            uint16
	LineLength   uint32
	MmioStart    uint32
	MmioLen      uint32
	Accel        uint32
	Capabilities uint16
	Reserved     [2]uint16
}

type fbBitfield struct {
	Offset   uint32
	Length   uint32
	MsbRight uint32
}

type fbVarScreeninfo struct {
	Xres         uint32
	Yres         uint32
	XresVirtual  uint32
	YresVirtual  uint32
	Xoffset      uint32
	Yoffset      uint32
	BitsPerPixel uint32
	Grayscale    uint32
	Red          fbBitfield
	Green        fbBitfield
	Blue         fbBitfield
	Transp       fbBitfield
	Nonstd       uint32
	Activate     uint32
	Height       uint32
	Width        uint32
	AccelFlags   uint32
	Pixclock     uint32
	LeftMargin   uint32
	RightMargin  uint32
	UpperMargin  uint32
	LowerMargin  uint32
	HsyncLen     uint32
	VsyncLen     uint32
	Sync         uint32
	Vmode        uint32
	Rotate       uint32
	Colorspace   uint32
	Reserved     [4]uint32
}

// fbScreen is the opened display.
type fbScreen struct {
	f                       *os.File
	mem                     []byte // nil when the memory cannot be mapped
	buf                     []byte
	w, h, bpp, px, rowBytes int
	mu                      sync.Mutex
}

func openScreen() *fbScreen {
	f, err := os.OpenFile("/dev/fb0", os.O_RDWR, 0)
	if err != nil {
		log.Printf("[fbui] /dev/fb0 unavailable (%v), skipping LCD Touch OS", err)
		return nil
	}
	var vi fbVarScreeninfo
	if err := ioctl(f.Fd(), fbiogetVscreenInfo, unsafe.Pointer(&vi)); err != nil {
		log.Printf("[fbui] FBIOGET_VSCREENINFO failed: %v", err)
		f.Close()
		return nil
	}
	var fi fbFixScreeninfo
	_ = ioctl(f.Fd(), fbiogetFscreenInfo, unsafe.Pointer(&fi))

	d := &fbScreen{f: f, w: int(vi.Xres), h: int(vi.Yres), bpp: int(vi.BitsPerPixel)}
	if d.w <= 0 || d.h <= 0 || (d.bpp != 16 && d.bpp != 24 && d.bpp != 32) {
		log.Printf("[fbui] unsupported fb format %dx%d@%dbpp", d.w, d.h, d.bpp)
		f.Close()
		return nil
	}
	d.px = d.bpp / 8
	d.rowBytes = max(int(fi.LineLength), d.w*d.px)
	d.buf = make([]byte, d.rowBytes*d.h)

	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), fbioblank, 0)
	if mem, err := syscall.Mmap(int(f.Fd()), 0, max(len(d.buf), int(fi.SmemLen)), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED); err == nil {
		d.mem = mem
	}
	return d
}

// Show puts rows y0 up to y1 on the display, which is mounted upside down.
func (d *fbScreen) Show(c *Canvas, y0, y1 int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	from, to := (d.h-y1)*d.rowBytes, (d.h-y0)*d.rowBytes
	c.rows(y0, y1).RenderRotated180(d.buf[from:to], d.rowBytes, d.px)
	if d.mem != nil {
		copy(d.mem[from:to], d.buf[from:to])
	} else {
		_, _ = d.f.WriteAt(d.buf[from:to], int64(from))
	}
}

// Shown reads back what the display holds.
func (d *fbScreen) Shown() *image.RGBA {
	d.mu.Lock()
	defer d.mu.Unlock()
	raw := d.mem
	if raw == nil {
		raw = make([]byte, len(d.buf))
		if _, err := d.f.ReadAt(raw, 0); err != nil {
			return nil
		}
	}
	return fromDisplay(raw, d.w, d.h, d.rowBytes, d.px)
}

var screen *fbScreen

// StartBootSplash opens the display and shows the logo. It runs before anything else, so that
// the logo appears as early as possible.
func StartBootSplash(ctx context.Context) *BootSplash {
	if screen = openScreen(); screen == nil {
		return nil
	}
	setBacklight(100) // it may have ended while the screen was resting
	readDisplay = screen.Shown
	return startSplash(ctx, screen.w, screen.h, screen)
}

func StartFramebufferUI(ctx context.Context, s *OpenS1Server, splash *BootSplash) {
	if screen == nil || splash == nil {
		return
	}
	splash.srv.Store(s)
	go func() {
		w, h := screen.w, screen.h
		app := NewTouchApp(s, w, h)

		go func() {
			t := time.NewTicker(3 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					app.refreshHost()
				}
			}
		}()

		app.refreshFiles()
		log.Printf("[fbui] OpenS1 v%s on /dev/fb0 (%dx%d, %d bpp, theme %s)", OpenS1Version, w, h, screen.bpp, GetThemeMode())

		touchCh := make(chan TouchEvent, 64)
		startTouchReader(ctx, w, h, true, touchCh)

		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return
			case <-splash.done:
				waiting = false
			case ev := <-touchCh: // a tap skips the logo
				if ev.Down {
					splash.Skip()
				}
			}
		}
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		s.touch.Store(app)
		go app.watch(ctx, time.Second)
		app.loop(ctx, screen, touchCh, ticker.C)
	}()
}
