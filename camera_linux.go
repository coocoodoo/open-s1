//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// On-Demand Pure-Go Linux V4L2 MJPEG camera streamer (Zero Agora cloud SDK!)
// Uses 0% CPU when no client is viewing /webcam/; spins up immediately on request
// and sleeps cleanly 10 seconds after the last viewer disconnects.

const (
	v4l2BufTypeVideoCapture = 1
	v4l2MemoryMmap          = 1
	v4l2FieldAny            = 0
	v4l2PixFmtMJPEG         = 0x47504a4d // 'M','J','P','G'
	v4l2CapVideoCapture     = 0x00000001
	v4l2CapStreaming        = 0x04000000

	vidiocQueryCap = 0x80685600
	vidiocSFmt     = 0xc0cc5605
	vidiocReqBufs  = 0xc0145608
	vidiocQueryBuf = 0xc0445609
	vidiocQBuf     = 0xc044560f
	vidiocDQBuf    = 0xc0445611
	vidiocStreamOn = 0x40045612
	vidiocStreamOf = 0x40045613
)

type v4l2Capability struct {
	Driver       [16]byte
	Card         [32]byte
	BusInfo      [32]byte
	Version      uint32
	Capabilities uint32
	DeviceCaps   uint32
	Reserved     [3]uint32
}

type v4l2PixFormat struct {
	Width        uint32
	Height       uint32
	PixelFormat  uint32
	Field        uint32
	BytesPerLine uint32
	SizeImage    uint32
	Colorspace   uint32
	Priv         uint32
	Flags        uint32
	YcbcrEnc     uint32
	Quantization uint32
	XferFunc     uint32
}

type v4l2Format struct {
	Type uint32
	Fmt  [200]byte
}

type v4l2RequestBuffers struct {
	Count    uint32
	Type     uint32
	Memory   uint32
	Reserved [2]uint32
}

type v4l2Buffer32 struct {
	Index     uint32
	Type      uint32
	BytesUsed uint32
	Flags     uint32
	Field     uint32
	TvSec     int32
	TvUsec    int32
	Timecode  [16]byte
	Sequence  uint32
	Memory    uint32
	Offset    uint32
	Length    uint32
	Reserved2 uint32
	Reserved  uint32
}

type CameraService struct {
	mu         sync.RWMutex
	device     string
	card       string
	active     bool
	lastErr    string
	frame      []byte
	frameSeq   uint64
	cond       *sync.Cond
	viewers    atomic.Int32
	lastDemand atomic.Int64
	wakeCh     chan struct{}
}

func NewCameraService() *CameraService {
	cs := &CameraService{
		lastErr: "On-demand standby (0% CPU until viewed)",
		wakeCh:  make(chan struct{}, 4),
	}
	cs.cond = sync.NewCond(&cs.mu)
	return cs
}

func (c *CameraService) demand() {
	c.lastDemand.Store(time.Now().UnixNano())
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

func (c *CameraService) hasDemand() bool {
	if c.viewers.Load() > 0 {
		return true
	}
	return time.Since(time.Unix(0, c.lastDemand.Load())) < cameraLinger
}

func (c *CameraService) Start(ctx context.Context) {
	// Probe device name once quickly so status reports hardware even while sleeping
	go func() {
		if dev, card, err := c.findMJPEGDevice(); err == nil {
			c.mu.Lock()
			c.device = dev
			c.card = card
			c.lastErr = ""
			c.mu.Unlock()
			log.Printf("[camera] ready on-demand at %s (%s) — 0%% idle CPU", dev, card)
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-c.wakeCh:
			case <-time.After(2 * time.Second):
			}
			if !c.hasDemand() {
				continue
			}
			if err := c.runCaptureLoop(ctx); err != nil {
				c.mu.Lock()
				c.active = false
				c.lastErr = err.Error()
				c.cond.Broadcast()
				c.mu.Unlock()
				time.Sleep(3 * time.Second)
			}
		}
	}()
}

func ioctl(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

func (c *CameraService) findMJPEGDevice() (string, string, error) {
	candidates := []string{"/dev/video10", "/dev/video0", "/dev/video1", "/dev/video2", "/dev/video11"}
	seen := map[string]bool{}
	for _, dev := range candidates {
		if seen[dev] {
			continue
		}
		seen[dev] = true
		f, err := os.OpenFile(dev, os.O_RDWR, 0)
		if err != nil {
			continue
		}
		var cap v4l2Capability
		err = ioctl(f.Fd(), vidiocQueryCap, unsafe.Pointer(&cap))
		if err == nil && (cap.Capabilities&v4l2CapVideoCapture) != 0 && (cap.Capabilities&v4l2CapStreaming) != 0 {
			var fmtReq v4l2Format
			fmtReq.Type = v4l2BufTypeVideoCapture
			pix := v4l2PixFormat{Width: 1280, Height: 720, PixelFormat: v4l2PixFmtMJPEG, Field: v4l2FieldAny}
			var buf bytes.Buffer
			_ = binary.Write(&buf, binary.LittleEndian, pix)
			copy(fmtReq.Fmt[:], buf.Bytes())
			if err := ioctl(f.Fd(), vidiocSFmt, unsafe.Pointer(&fmtReq)); err == nil {
				gotFmt := binary.LittleEndian.Uint32(fmtReq.Fmt[8:12])
				if gotFmt == v4l2PixFmtMJPEG {
					card := string(bytes.TrimRight(cap.Card[:], "\x00"))
					f.Close()
					return dev, card, nil
				}
			}
		}
		f.Close()
	}
	return "", "", fmt.Errorf("no local V4L2 MJPEG camera detected")
}

func (c *CameraService) runCaptureLoop(ctx context.Context) error {
	dev := c.device
	card := c.card
	if dev == "" {
		var err error
		dev, card, err = c.findMJPEGDevice()
		if err != nil {
			return err
		}
	}
	// Opened so that asking for a picture does not wait: a camera that stops sending would hold
	// this loop for ever, with the device open and everyone who watches waiting.
	fdInt, err := syscall.Open(dev, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fdInt)
	fd := uintptr(fdInt)

	var fmtReq v4l2Format
	fmtReq.Type = v4l2BufTypeVideoCapture
	pix := v4l2PixFormat{Width: 1280, Height: 720, PixelFormat: v4l2PixFmtMJPEG, Field: v4l2FieldAny}
	var fb bytes.Buffer
	_ = binary.Write(&fb, binary.LittleEndian, pix)
	copy(fmtReq.Fmt[:], fb.Bytes())
	if err := ioctl(fd, vidiocSFmt, unsafe.Pointer(&fmtReq)); err != nil {
		return fmt.Errorf("VIDIOC_S_FMT failed: %w", err)
	}

	req := v4l2RequestBuffers{Count: 3, Type: v4l2BufTypeVideoCapture, Memory: v4l2MemoryMmap}
	if err := ioctl(fd, vidiocReqBufs, unsafe.Pointer(&req)); err != nil || req.Count == 0 {
		return fmt.Errorf("VIDIOC_REQBUFS failed: %v", err)
	}

	buffers := make([][]byte, req.Count)
	defer func() {
		bufType := uint32(v4l2BufTypeVideoCapture)
		_ = ioctl(fd, vidiocStreamOf, unsafe.Pointer(&bufType))
		for _, b := range buffers {
			if b != nil {
				_ = syscall.Munmap(b)
			}
		}
		c.mu.Lock()
		c.active = false
		c.cond.Broadcast()
		c.mu.Unlock()
		log.Printf("[camera] idle standby (0 viewers)")
	}()

	for i := uint32(0); i < req.Count; i++ {
		vb := v4l2Buffer32{Index: i, Type: v4l2BufTypeVideoCapture, Memory: v4l2MemoryMmap}
		if err := ioctl(fd, vidiocQueryBuf, unsafe.Pointer(&vb)); err != nil {
			return err
		}
		mem, err := syscall.Mmap(int(fd), int64(vb.Offset), int(vb.Length), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			return err
		}
		buffers[i] = mem
		if err := ioctl(fd, vidiocQBuf, unsafe.Pointer(&vb)); err != nil {
			return err
		}
	}

	bufType := uint32(v4l2BufTypeVideoCapture)
	if err := ioctl(fd, vidiocStreamOn, unsafe.Pointer(&bufType)); err != nil {
		return err
	}

	c.mu.Lock()
	c.device = dev
	c.card = card
	c.active = true
	c.lastErr = ""
	c.mu.Unlock()
	log.Printf("[camera] streaming started on %s", dev)

	woke := time.Now()
	lastFrame := woke
	for c.hasDemand() {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		vb := v4l2Buffer32{Type: v4l2BufTypeVideoCapture, Memory: v4l2MemoryMmap}
		if err := ioctl(fd, vidiocDQBuf, unsafe.Pointer(&vb)); err != nil {
			if err == syscall.EAGAIN || err == syscall.EINTR {
				if time.Since(lastFrame) > cameraStall {
					return fmt.Errorf("the camera stopped sending pictures")
				}
				time.Sleep(15 * time.Millisecond)
				continue
			}
			return err
		}
		lastFrame = time.Now()
		// The first pictures after waking are too bright and soft (see cameraSettle): they are
		// taken from the camera, so that it goes on, but nobody gets them.
		if cameraSettled(woke, lastFrame) && int(vb.Index) < len(buffers) && vb.BytesUsed > 128 && int(vb.BytesUsed) <= len(buffers[vb.Index]) {
			jpg := make([]byte, vb.BytesUsed)
			copy(jpg, buffers[vb.Index][:vb.BytesUsed])
			c.mu.Lock()
			c.frame = jpg
			c.frameSeq++
			c.cond.Broadcast()
			c.mu.Unlock()
		}
		if err := ioctl(fd, vidiocQBuf, unsafe.Pointer(&vb)); err != nil {
			return err
		}
		time.Sleep(100 * time.Millisecond) // ~10 FPS gentle on RV1106 CPU
	}
	return nil
}

func (c *CameraService) Status() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return map[string]any{
		"active":    c.active || c.device != "",
		"streaming": c.active,
		"device":    c.device,
		"card":      c.card,
		"error":     c.lastErr,
		"frames":    c.frameSeq,
		"viewers":   c.viewers.Load(),
		"cloud":     false,
		"protocol":  "Local V4L2 MJPEG (On-Demand, No Agora SDK)",
	}
}

// CaptureSnapshot wakes the on-demand V4L2 camera briefly and returns a fresh JPEG frame.
func (c *CameraService) CaptureSnapshot(timeout time.Duration) ([]byte, error) {
	if timeout <= 0 {
		timeout = snapshotWait
	}
	c.mu.RLock()
	startSeq := c.frameSeq
	c.mu.RUnlock()
	c.demand()

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c.mu.RLock()
		seq := c.frameSeq
		jpg := c.frame
		c.mu.RUnlock()
		if len(jpg) > 128 && seq > startSeq { // never an old picture: failure detection would trust it
			out := make([]byte, len(jpg))
			copy(out, jpg)
			return out, nil
		}
		time.Sleep(80 * time.Millisecond)
	}
	return nil, fmt.Errorf("camera snapshot timeout (no V4L2 frame)")
}

func (c *CameraService) HandleHTTP(w http.ResponseWriter, r *http.Request) {
	c.demand()
	action := r.URL.Query().Get("action")
	if action == "snapshot" {
		jpg, err := c.CaptureSnapshot(snapshotWait)
		if err == nil {
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			_, _ = w.Write(jpg)
			return
		}
		http.Error(w, "camera warming up, retry snapshot", http.StatusServiceUnavailable)
		return
	}

	c.viewers.Add(1)
	defer c.viewers.Add(-1)

	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=opens1frame")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	flusher, _ := w.(http.Flusher)

	// Wait up to 3s for on-demand capture to start
	startWait := time.Now().Add(3 * time.Second)
	for time.Now().Before(startWait) {
		c.mu.RLock()
		ready := c.active && len(c.frame) > 0
		c.mu.RUnlock()
		if ready {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}

	var lastSeq uint64
	for {
		select {
		case <-r.Context().Done():
			return
		default:
		}
		c.demand()
		c.mu.Lock()
		still := condWait(r.Context(), c.cond, func() bool { return c.frameSeq != lastSeq || !c.active })
		jpg := c.frame
		seq := c.frameSeq
		active := c.active
		c.mu.Unlock()

		if !still || !active || len(jpg) == 0 {
			return
		}
		lastSeq = seq
		if _, err := fmt.Fprintf(w, "--opens1frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(jpg)); err != nil {
			return
		}
		if _, err := w.Write(jpg); err != nil {
			return
		}
		if _, err := w.Write([]byte("\r\n")); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}
