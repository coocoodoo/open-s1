package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Pure-Go 100% Local Timelapse Recorder (RIFF MJPEG AVI — zero ffmpeg needed!)
// + 100% Local Computer-Vision Spaghetti / Failure Detection (zero cloud, zero subscription!)

type TimelapseEntry struct {
	Name     string  `json:"name"`
	Size     int64   `json:"size"`
	Modified float64 `json:"modified"`
	HasThumb bool    `json:"has_thumb"`
	URL      string  `json:"url"`
	ThumbURL string  `json:"thumb_url,omitempty"`
}

type aviFrameIndex struct {
	offset uint32
	size   uint32
}

// aviFile is the part of a file the video is written through.
type aviFile interface {
	io.Writer
	io.Seeker
	io.Closer
}

type mjpegAVIWriter struct {
	f         aviFile
	path      string
	width     uint32
	height    uint32
	fps       uint32
	moviStart int64
	frames    []aviFrameIndex
}

func newMJPEGAVIWriter(path string, width, height, fps int) (*mjpegAVIWriter, error) {
	if width <= 0 {
		width = 1280
	}
	if height <= 0 {
		height = 720
	}
	if fps <= 0 {
		fps = 24
	}
	_ = os.MkdirAll(filepath.Dir(path), 0755)
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	w := &mjpegAVIWriter{
		f:      f,
		path:   path,
		width:  uint32(width),
		height: uint32(height),
		fps:    uint32(fps),
	}
	// Reserve 224 bytes for RIFF/AVI headers (rewritten cleanly on Close with final frame counts!)
	hdr := make([]byte, 224)
	if _, err := f.Write(hdr); err != nil {
		f.Close()
		return nil, err
	}
	w.moviStart = 224
	return w, nil
}

func (w *mjpegAVIWriter) WriteFrame(jpg []byte) error {
	if w == nil || w.f == nil || len(jpg) == 0 {
		return nil
	}
	pos, err := w.f.Seek(0, 1)
	if err != nil {
		return err
	}
	// Offset inside movi chunk (relative to "movi" fourCC)
	relOff := uint32(pos - (w.moviStart - 4))
	var hdr [8]byte
	copy(hdr[0:4], "00dc")
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(jpg)))
	if _, err := w.f.Write(hdr[:]); err != nil {
		return err
	}
	if _, err := w.f.Write(jpg); err != nil {
		return err
	}
	if len(jpg)%2 != 0 {
		_, _ = w.f.Write([]byte{0})
	}
	w.frames = append(w.frames, aviFrameIndex{offset: relOff, size: uint32(len(jpg))})
	return nil
}

func (w *mjpegAVIWriter) Close() (int, error) {
	if w == nil || w.f == nil {
		return 0, nil
	}
	defer func() {
		w.f.Close()
		w.f = nil
	}()
	moviEnd, _ := w.f.Seek(0, 1)
	moviSize := uint32(moviEnd - (w.moviStart - 4))

	// Write idx1 chunk
	idxSize := uint32(len(w.frames) * 16)
	var idxHdr [8]byte
	copy(idxHdr[0:4], "idx1")
	binary.LittleEndian.PutUint32(idxHdr[4:8], idxSize)
	_, _ = w.f.Write(idxHdr[:])
	for _, fr := range w.frames {
		var entry [16]byte
		copy(entry[0:4], "00dc")
		binary.LittleEndian.PutUint32(entry[4:8], 0x10) // AVIIF_KEYFRAME
		binary.LittleEndian.PutUint32(entry[8:12], fr.offset)
		binary.LittleEndian.PutUint32(entry[12:16], fr.size)
		_, _ = w.f.Write(entry[:])
	}
	totalEnd, _ := w.f.Seek(0, 1)
	riffSize := uint32(totalEnd - 8)

	// Build exact 224-byte RIFF AVI header
	var b bytes.Buffer
	put32 := func(v uint32) { _ = binary.Write(&b, binary.LittleEndian, v) }
	put16 := func(v uint16) { _ = binary.Write(&b, binary.LittleEndian, v) }

	b.WriteString("RIFF")
	put32(riffSize)
	b.WriteString("AVI ")

	// LIST hdrl (size = 192: 4 'hdrl' + 64 avih + 124 strl)
	b.WriteString("LIST")
	put32(192)
	b.WriteString("hdrl")

	// avih (56 bytes payload)
	b.WriteString("avih")
	put32(56)
	put32(1000000 / w.fps) // dwMicroSecPerFrame
	put32(w.width * w.height * 3)
	put32(0)
	put32(0x10) // AVIF_HASINDEX
	put32(uint32(len(w.frames)))
	put32(0)
	put32(1) // dwStreams
	put32(w.width * w.height)
	put32(w.width)
	put32(w.height)
	put32(0)
	put32(0)
	put32(0)
	put32(0)

	// LIST strl (size = 116: 4 'strl' + 64 strh + 48 strf)
	b.WriteString("LIST")
	put32(116)
	b.WriteString("strl")

	// strh (56 bytes payload)
	b.WriteString("strh")
	put32(56)
	b.WriteString("vids")
	b.WriteString("MJPG")
	put32(0) // flags
	put16(0) // priority
	put16(0) // language
	put32(0) // initial frames
	put32(1) // scale
	put32(w.fps)
	put32(0) // start
	put32(uint32(len(w.frames)))
	put32(w.width * w.height)
	put32(0xFFFFFFFF) // quality
	put32(0)          // sample size
	put16(0)
	put16(0)
	put16(uint16(w.width))
	put16(uint16(w.height))

	// strf BITMAPINFOHEADER (40 bytes payload)
	b.WriteString("strf")
	put32(40)
	put32(40)
	put32(w.width)
	put32(w.height)
	put16(1)  // planes
	put16(24) // bitCount
	b.WriteString("MJPG")
	put32(w.width * w.height * 3)
	put32(0)
	put32(0)
	put32(0)
	put32(0)

	// LIST movi header (ends at byte 224!)
	b.WriteString("LIST")
	put32(moviSize)
	b.WriteString("movi")

	_, _ = w.f.Seek(0, 0)
	_, err := w.f.Write(b.Bytes())
	return len(w.frames), err
}

// repairAVI finishes a recording that was cut off by a power loss or a crash. The frames are in
// the file, but the header and the index are only written at the end.
func repairAVI(path string, fps int) (int, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0644)
	if err != nil {
		return 0, err
	}
	w := &mjpegAVIWriter{f: f, path: path, width: 1280, height: 720, fps: uint32(max(fps, 1)), moviStart: 224}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return 0, err
	}
	pos := w.moviStart
	for {
		var hdr [8]byte
		if _, err := f.ReadAt(hdr[:], pos); err != nil || string(hdr[:4]) != "00dc" {
			break
		}
		size := int64(binary.LittleEndian.Uint32(hdr[4:]))
		next := pos + 8 + size + size%2
		if size == 0 || next > st.Size() {
			break // the last frame is incomplete
		}
		if len(w.frames) == 0 {
			if c, err := jpeg.DecodeConfig(io.NewSectionReader(f, pos+8, size)); err == nil {
				w.width, w.height = uint32(c.Width), uint32(c.Height)
			}
		}
		w.frames = append(w.frames, aviFrameIndex{offset: uint32(pos - (w.moviStart - 4)), size: uint32(size)})
		pos = next
	}
	if len(w.frames) == 0 {
		f.Close()
		return 0, nil
	}
	if err := f.Truncate(pos); err != nil {
		f.Close()
		return 0, err
	}
	if _, err := f.Seek(pos, io.SeekStart); err != nil {
		f.Close()
		return 0, err
	}
	return w.Close()
}

// repairInterrupted runs once at the start, before anything is recorded.
func (v *VisionService) repairInterrupted() {
	files, _ := filepath.Glob(filepath.Join(v.dir, "*.avi"))
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		var head [4]byte
		_, _ = io.ReadFull(f, head[:])
		f.Close()
		if head != [4]byte{} {
			continue // "RIFF": complete
		}
		n, err := repairAVI(path, v.srv.settings.Get().TimelapseFPS)
		log.Printf("[timelapse] repaired %s: %d frames, %v", filepath.Base(path), n, err)
		if err == nil && n == 0 {
			_ = os.Remove(path)
		}
	}
}

// =============================================================================
// Local CV Spaghetti / Failure Detector (Pure Go, 160x90 ROI Sobel + Frame Delta)
// =============================================================================

type CVMetrics struct {
	EdgeDensity float64 `json:"edge_density"`
	FrameDelta  float64 `json:"frame_delta"`
	Brightness  float64 `json:"brightness"`
}

// AnalyzeFrameCV decodes a JPEG frame and computes fast 160x90 ROI edge chaos & motion metrics.
func AnalyzeFrameCV(jpg []byte, prevGrid []uint8) (CVMetrics, []uint8, error) {
	img, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		return CVMetrics{}, nil, err
	}
	return analyzeImageCV(img, prevGrid)
}

func analyzeImageCV(img image.Image, prevGrid []uint8) (CVMetrics, []uint8, error) {
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW < 32 || srcH < 32 {
		return CVMetrics{}, nil, fmt.Errorf("frame too small")
	}

	const gw, gh = 160, 90
	grid := make([]uint8, gw*gh)

	// Focus ROI on build plate & print area (X: 15%..85%, Y: 18%..90%)
	x0 := b.Min.X + int(float64(srcW)*0.15)
	y0 := b.Min.Y + int(float64(srcH)*0.18)
	roiW := float64(srcW) * 0.70
	roiH := float64(srcH) * 0.72

	var lumSum float64
	for y := 0; y < gh; y++ {
		sy := y0 + int(float64(y)/float64(gh)*roiH)
		rowOff := y * gw
		for x := 0; x < gw; x++ {
			sx := x0 + int(float64(x)/float64(gw)*roiW)
			r, g, bl, _ := img.At(sx, sy).RGBA()
			lum := uint8((299*(r>>8) + 587*(g>>8) + 114*(bl>>8)) / 1000)
			grid[rowOff+x] = lum
			lumSum += float64(lum)
		}
	}

	// Sobel gradient edge density (spaghetti produces high chaotic edge density across ROI)
	var edgeStrong int
	totalInner := (gw - 2) * (gh - 2)
	for y := 1; y < gh-1; y++ {
		for x := 1; x < gw-1; x++ {
			tl := int(grid[(y-1)*gw+x-1])
			tc := int(grid[(y-1)*gw+x])
			tr := int(grid[(y-1)*gw+x+1])
			ml := int(grid[y*gw+x-1])
			mr := int(grid[y*gw+x+1])
			bl := int(grid[(y+1)*gw+x-1])
			bc := int(grid[(y+1)*gw+x])
			br := int(grid[(y+1)*gw+x+1])
			gx := -tl - 2*ml - bl + tr + 2*mr + br
			gy := -tl - 2*tc - tr + bl + 2*bc + br
			mag := gx
			if mag < 0 {
				mag = -mag
			}
			if gy < 0 {
				mag -= gy
			} else {
				mag += gy
			}
			if mag > 110 {
				edgeStrong++
			}
		}
	}

	var deltaMean float64
	if len(prevGrid) == len(grid) {
		var diffSum int
		for i := range grid {
			d := int(grid[i]) - int(prevGrid[i])
			if d < 0 {
				d = -d
			}
			diffSum += d
		}
		deltaMean = float64(diffSum) / float64(len(grid))
	}

	return CVMetrics{
		EdgeDensity: math.Round(float64(edgeStrong)/float64(totalInner)*10000) / 100, // percent 0..100
		FrameDelta:  math.Round(deltaMean*100) / 100,
		Brightness:  math.Round((lumSum/float64(len(grid)))*10) / 10,
	}, grid, nil
}

// =============================================================================
// Vision & Timelapse Coordinator Service
// =============================================================================

type VisionService struct {
	srv *OpenS1Server
	dir string

	recMu          sync.Mutex // one at a time writes to the video; taken before mu, never under it
	mu             sync.RWMutex
	writer         *mjpegAVIWriter
	lastFrame      []byte // newest picture of the video, for its small picture
	recordingFile  string
	noSpaceFor     string // print that is not recorded because the storage is nearly full
	framesRecorded int
	lastStep       int
	lastSnapAt     time.Time

	// Local CV spaghetti state
	prevGrid        []uint8
	baselineEdge    float64
	baselineSamples int
	anomalyScore    float64 // 0..100
	anomalyStreak   int
	alertActive     bool
	alertMessage    string
	lastMetrics     CVMetrics
	lastCVCheck     time.Time
	inPrint         bool // a job is running or paused
	wasPaused       bool
	cvFile          string // file the CV baseline belongs to

	snap     func() ([]byte, error) // replaced in tests
	watch    *plateWatch            // nil: not possible for this print, see watchFor
	watchKey string                 // the print it belongs to
	method   string                 // how the last look was judged: "plate", "server" or "picture"
	stray    int                    // cells with plastic where none belongs
	ai       aiMemory
	aiScore  float64
	aiError  string
	picture  []byte // the last one that was looked at, for the server that looks for failures
}

func NewVisionService(srv *OpenS1Server, otaDir string) *VisionService {
	dir := filepath.Join(otaDir, "timelapses")
	_ = os.MkdirAll(dir, 0755)
	v := &VisionService{
		srv: srv,
		dir: dir,
	}
	v.snap = func() ([]byte, error) { return srv.camera.CaptureSnapshot(snapshotWait) }
	return v
}

func (v *VisionService) Start(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				v.finishRecording()
				return
			case <-ticker.C:
				v.step()
			}
		}
	}()
}

func (v *VisionService) step() {
	cfg := v.srv.settings.Get()
	st := v.srv.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	state := strings.ToLower(toString(ps["state"]))
	fn := toString(ps["filename"])
	if ownJob(fn) {
		return
	}

	// 0. A new job gets a fresh CV baseline and a re-armed alert, with or without timelapse.
	// (This used to happen only when a timelapse started, so with timelapse off the first
	// alert stayed latched and no later print was protected.)
	active := v.srv.activePrintState() != ""
	v.mu.Lock()
	newJob := active && (!v.inPrint || v.cvFile != fn)
	resumed := v.wasPaused && state == "printing"
	v.inPrint = active
	v.wasPaused = state == "paused"
	if active {
		v.cvFile = fn
	}
	if newJob || resumed {
		v.resetSpaghettiLocked()
	}
	cvDue := time.Since(v.lastCVCheck) >= 12*time.Second
	v.mu.Unlock()

	// 1. Handle print start / finish for Timelapse
	if state == "printing" {
		if cfg.TimelapseEnabled {
			sd, _ := st["virtual_sdcard"].(map[string]any)
			step := timelapseStep(ps, sd)
			if step > 0 {
				v.ensureRecording(fn, cfg.TimelapseFPS)
			}
			v.mu.Lock()
			canSnap := v.writer != nil && step > 0 && step != v.lastStep && time.Since(v.lastSnapAt) >= 3*time.Second
			if canSnap {
				v.lastStep, v.lastSnapAt = step, time.Now()
			}
			v.mu.Unlock()
			if canSnap {
				if jpg, err := v.srv.camera.CaptureSnapshot(snapshotWait); err == nil {
					v.appendTimelapseFrame(jpg)
				} else {
					// The camera did not answer in time. The step is asked for again, or this
					// layer would be missing from the video for good.
					v.mu.Lock()
					if v.lastStep == step {
						v.lastStep = 0
					}
					v.mu.Unlock()
				}
			}
		}

		// 2. Local CV Spaghetti Detection every 12s during active print
		if cfg.SpaghettiEnabled && cvDue {
			_, _ = v.RunSpaghettiScan(true)
		}
	} else {
		// Print ended or idle -> finalize AVI cleanly
		v.mu.RLock()
		hasWriter := v.writer != nil
		v.mu.RUnlock()
		if hasWriter && !active {
			v.finishRecording()
		}
	}
}

func (v *VisionService) ensureRecording(printFilename string, fps int) {
	// The video file is made without the lock the screen takes for every picture it draws. On a
	// busy flash that takes a moment, and the screen stood still for it at the first layer.
	v.recMu.Lock()
	defer v.recMu.Unlock()
	v.mu.RLock()
	recording := v.writer != nil
	v.mu.RUnlock()
	if recording {
		return
	}
	base := strings.TrimSuffix(filepath.Base(printFilename), filepath.Ext(printFilename))
	if base == "" {
		base = "print"
	}
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, base)
	if len(safe) > 32 {
		safe = safe[:32]
	}
	if !enoughSpace(v.dir, reserveTimelapse+20*mb) {
		v.mu.Lock()
		if v.noSpaceFor != printFilename {
			v.noSpaceFor = printFilename
			log.Printf("[timelapse] not recording: the storage is nearly full")
		}
		v.mu.Unlock()
		return
	}
	name := fmt.Sprintf("tl_%s_%s.avi", time.Now().Format("20060102_150405"), safe)
	fullPath := filepath.Join(v.dir, name)
	w, err := newMJPEGAVIWriter(fullPath, 1280, 720, fps)
	if err != nil {
		log.Printf("[timelapse] create failed: %v", err)
		return
	}
	v.mu.Lock()
	v.writer = w
	v.recordingFile = name
	v.framesRecorded = 0
	v.lastStep = 0
	v.mu.Unlock()
	log.Printf("[timelapse] started recording %s (%d fps)", name, fps)
}

// timelapseStep numbers the pictures of a print: one per layer, or fewer for tall prints. The
// engine counts layers on virtual_sdcard; without layer marks in the file, progress is used.
func timelapseStep(ps, sd map[string]any) int {
	if toFloat(ps["filament_used"]) <= 0 {
		return 0 // still heating and levelling
	}
	layer, layers := int(toFloat(sd["current_layer"])), int(toFloat(sd["total_layer"]))
	if layer > 0 {
		return (layer-1)/(layers/timelapseFrames+1) + 1
	}
	if size := toFloat(sd["file_size"]); layers == 0 && size > 0 {
		return int(toFloat(sd["file_position"])/size*150) + 1
	}
	return 0
}

const timelapseFrames = 300 // at most, about 70 MB

func (v *VisionService) appendTimelapseFrame(jpg []byte) {
	if !enoughSpace(v.dir, reserveTimelapse) {
		log.Printf("[timelapse] stopped: the storage is nearly full")
		v.mu.Lock()
		v.noSpaceFor = v.cvFile
		v.mu.Unlock()
		v.finishRecording()
		return
	}
	// The file is written without the lock under which the pages read how the recording is
	// going: with the flash busy a picture takes seconds, and every page waited that long.
	v.recMu.Lock()
	defer v.recMu.Unlock()
	v.mu.RLock()
	w := v.writer
	v.mu.RUnlock()
	if w == nil {
		return
	}
	if err := w.WriteFrame(jpg); err != nil {
		return
	}
	v.mu.Lock()
	v.framesRecorded++
	n := v.framesRecorded
	v.lastFrame = jpg
	v.mu.Unlock()
	// The small picture next to the video shows its newest frame. Writing it with every frame
	// doubled what a recording wears off the flash; the last one is written when it ends.
	if n == 1 || n%thumbEvery == 0 {
		_ = os.WriteFile(thumbOf(w.path), jpg, 0644)
	}
}

const thumbEvery = 25

func thumbOf(video string) string { return strings.TrimSuffix(video, ".avi") + ".jpg" }

func (v *VisionService) finishRecording() {
	v.recMu.Lock()
	defer v.recMu.Unlock()
	v.mu.Lock()
	w, name, last := v.writer, v.recordingFile, v.lastFrame
	v.writer, v.recordingFile, v.lastFrame = nil, "", nil
	v.mu.Unlock()
	if w != nil {
		n, _ := w.Close()
		log.Printf("[timelapse] finished %s (%d frames)", name, n)
		if n == 0 {
			_ = os.Remove(w.path)
		} else if len(last) > 0 {
			_ = os.WriteFile(thumbOf(w.path), last, 0644)
		}
		v.pruneOldTimelapses(20)
	}
}

func (v *VisionService) pruneOldTimelapses(maxKeep int) {
	entries := v.ListTimelapses()
	if len(entries) <= maxKeep {
		return
	}
	for _, old := range entries[maxKeep:] {
		p := filepath.Join(v.dir, old.Name)
		_ = os.Remove(p)
		_ = os.Remove(strings.TrimSuffix(p, ".avi") + ".jpg")
	}
}

func (v *VisionService) ListTimelapses() []TimelapseEntry {
	entries, err := os.ReadDir(v.dir)
	if err != nil {
		return []TimelapseEntry{}
	}
	var out []TimelapseEntry
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(e.Name()), ".avi") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		thumbName := strings.TrimSuffix(e.Name(), ".avi") + ".jpg"
		hasThumb := fileExists(filepath.Join(v.dir, thumbName))
		item := TimelapseEntry{
			Name:     e.Name(),
			Size:     info.Size(),
			Modified: float64(info.ModTime().Unix()),
			HasThumb: hasThumb,
			URL:      "/opens1/timelapse/file/" + e.Name(),
		}
		if hasThumb {
			item.ThumbURL = "/opens1/timelapse/file/" + thumbName
		}
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified > out[j].Modified })
	return out
}

// watchFor gives the watch over the plate for a print; nil while it is being made, or when the
// camera cannot tell the filament from the plate.
func (v *VisionService) watchFor(file string) *plateWatch {
	v.mu.Lock()
	if file == "" || v.watchKey == file {
		defer v.mu.Unlock()
		return v.watch
	}
	v.watchKey, v.watch = file, nil
	v.mu.Unlock()
	inBackground(func() {
		w := v.newWatch(file)
		if w == nil {
			return
		}
		v.mu.Lock()
		if v.watchKey == file {
			v.watch = w
		}
		v.mu.Unlock()
	})
	return nil
}

func (v *VisionService) newWatch(file string) *plateWatch {
	full, clean, err := v.srv.safeGcodePath(file)
	if err != nil {
		return nil
	}
	colours := v.srv.jobStatus().Colors
	if !allColoursSeen(colours) || slices.ContainsFunc(colours, orangeLike) {
		return nil
	}
	_, touched, err := firstLayerCells(full)
	if err != nil {
		return nil
	}
	return newPlateWatch(touched, ParseGcodeFootprintCached(full, clean).Objects, colours)
}

// RunSpaghettiScan takes one look at a running print. There are three ways to judge it, and the
// best ones that are possible are used: plastic on the plate where the print has none (coloured
// filament), a trained server in the own network when there is one, and otherwise only how much the
// whole picture changes, which notices big failures at best.
func (v *VisionService) RunSpaghettiScan(allowAutoPause bool) (map[string]any, error) {
	jpg, err := v.snap()
	if err != nil {
		return nil, err
	}
	img, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	prev := v.prevGrid
	v.picture = jpg
	v.mu.Unlock()
	metrics, grid, err := analyzeImageCV(img, prev)
	if err != nil {
		return nil, err
	}
	cfg := v.srv.settings.Get()
	st := v.srv.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)

	// Only while it prints: in a pause the head stands elsewhere, and hands are in the picture.
	watch := v.watchFor(toString(ps["filename"]))
	place, placed := headPlace(st)
	stray, judged, failed := 0, false, false
	if watch != nil && placed && place[2] > 0 {
		if look, err := plateFrom(img, place[2]); err == nil && look.light > 12 {
			v.mu.Lock()
			stray, judged = watch.step(look, place[2]), true
			failed = watch.failed(stray, watchNeeds(cfg.SpaghettiSensitivity))
			v.mu.Unlock()
		}
	}
	aiSum, aiAsked, aiErr := 0.0, false, error(nil)
	if cfg.FailureAI != "" {
		aiAsked = true
		var address string
		if address, aiErr = v.srv.failurePicture(); aiErr == nil {
			aiSum, aiErr = askFailureAI(cfg.FailureAI, address)
		}
	}

	v.mu.Lock()
	defer func() { v.mu.Unlock() }()
	v.prevGrid, v.lastMetrics, v.lastCVCheck = grid, metrics, time.Now()
	v.stray, v.aiError = stray, ""
	text := ""
	picture := v.pictureScoreLocked(metrics, cfg.SpaghettiSensitivity)
	switch {
	case judged:
		v.method = "plate"
		need := watchNeeds(cfg.SpaghettiSensitivity)
		v.anomalyScore = math.Round(clampF(float64(stray)/float64(need)*65, 0, 100))
		if failed {
			text = "The camera sees plastic on the plate where the print has none."
		}
	default:
		v.method, v.anomalyScore = "picture", picture
		if v.anomalyStreak >= 3 {
			text = "The camera sees something that does not look like the print."
		}
	}
	if aiErr != nil {
		v.aiError = sentence(aiErr.Error())
	} else if aiAsked {
		v.aiScore = math.Round(v.ai.add(aiSum, cfg.SpaghettiSensitivity))
		if !judged {
			v.method, v.anomalyScore, text = "server", v.aiScore, ""
		}
		if v.aiScore >= 65 {
			v.method, v.anomalyScore, text = "server", v.aiScore, "The server that watches the pictures sees a failure."
		}
	}
	if text != "" && !v.alertActive {
		v.alertActive, v.alertMessage = true, text
		log.Printf("[cv] ALERT: %s (%s, score %.0f, %d stray cells)", text, v.method, v.anomalyScore, stray)
		TriggerBuzzer(350)
		pause := allowAutoPause && cfg.SpaghettiAutoPause
		alert := Notice{Title: "The print may have failed", Text: text + " Have a look at it.", Print: true}
		if pause {
			alert.Text = text + " It is being paused."
			v.srv.pauses.setWhy(text)
		}
		v.srv.notify.push(alert)
		if pause {
			log.Printf("[cv] pausing the print")
			go func() { _ = v.srv.klipper.RunGcode("PAUSE") }()
		}
	}
	return v.spaghettiStatusLocked(cfg), nil
}

// pictureScoreLocked is the old way: how much more edges the picture has than at first, and how
// much it changes from one look to the next.
func (v *VisionService) pictureScoreLocked(metrics CVMetrics, sensitivity int) float64 {
	// Sensitivity 10..100 -> anomaly threshold ratio 2.6 down to 1.35
	sensNorm := float64(sensitivity) / 100.0
	edgeThresholdRatio := 2.6 - sensNorm*1.25
	deltaThreshold := 26.0 - sensNorm*14.0

	// Build adaptive baseline from first 5 frames (or gently adapt when calm)
	if v.baselineSamples < 5 {
		v.baselineEdge = (v.baselineEdge*float64(v.baselineSamples) + metrics.EdgeDensity) / float64(v.baselineSamples+1)
		v.baselineSamples++
		return 0
	}
	base := math.Max(v.baselineEdge, 1.5)
	edgeRatio := metrics.EdgeDensity / base
	score := 0.0
	if edgeRatio > 1.1 {
		score += clampF((edgeRatio-1.1)/(edgeThresholdRatio-1.0)*65.0, 0, 75)
	}
	if metrics.FrameDelta > 4.0 {
		score += clampF((metrics.FrameDelta-4.0)/math.Max(4.0, deltaThreshold)*35.0, 0, 35)
	}
	// Dark/unlit chamber guard (brightness < 12 -> ignore)
	if metrics.Brightness < 12 {
		score = 0
	}
	score = math.Round(clampF(score, 0, 100)*10) / 10
	if score >= 65.0 {
		v.anomalyStreak++
	} else {
		v.anomalyStreak = 0
		// Slowly track normal print growth
		v.baselineEdge = v.baselineEdge*0.92 + metrics.EdgeDensity*0.08
	}
	return score
}

func (v *VisionService) GetSpaghettiStatus() map[string]any {
	cfg := v.srv.settings.Get()
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.spaghettiStatusLocked(cfg)
}

func (v *VisionService) spaghettiStatusLocked(cfg OpenS1Settings) map[string]any {
	var lastCheck string
	if !v.lastCVCheck.IsZero() {
		lastCheck = v.lastCVCheck.Format("15:04:05")
	}
	return map[string]any{
		"enabled":          cfg.SpaghettiEnabled,
		"sensitivity":      cfg.SpaghettiSensitivity,
		"auto_pause":       cfg.SpaghettiAutoPause,
		"anomaly_score":    v.anomalyScore,
		"baseline_edge":    math.Round(v.baselineEdge*100) / 100,
		"baseline_samples": v.baselineSamples,
		"streak":           v.anomalyStreak,
		"alert_active":     v.alertActive,
		"alert_message":    v.alertMessage,
		"metrics":          v.lastMetrics,
		"last_check":       lastCheck,
		"method":           v.method,
		"stray_cells":      v.stray,
		"server":           cfg.FailureAI,
		"server_error":     v.aiError,
		"recording":        v.writer != nil,
		"recording_file":   v.recordingFile,
		"frames_recorded":  v.framesRecorded,
	}
}

func (v *VisionService) ResetSpaghetti() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.resetSpaghettiLocked()
}

func (v *VisionService) resetSpaghettiLocked() {
	v.prevGrid = nil
	v.baselineEdge = 0
	v.baselineSamples = 0
	v.anomalyScore = 0
	v.anomalyStreak = 0
	v.alertActive = false
	v.alertMessage = ""
	v.watch, v.watchKey, v.method, v.stray = nil, "", "", 0
	v.ai, v.aiScore, v.aiError = aiMemory{}, 0, ""
}

func (s *OpenS1Server) registerVisionRoutes(mux *http.ServeMux) {
	// The picture that was looked at last. The server that looks for failures loads it from here.
	mux.HandleFunc(failurePicturePath, func(w http.ResponseWriter, r *http.Request) {
		s.vision.mu.RLock()
		jpg := s.vision.picture
		s.vision.mu.RUnlock()
		if len(jpg) == 0 {
			s.writeError(w, http.StatusNotFound, "no picture has been looked at yet")
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(jpg)
	})
	mux.HandleFunc("/opens1/timelapse/list", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"files":  s.vision.ListTimelapses(),
			"status": s.vision.GetSpaghettiStatus(),
		})
	})

	// Capture an instant test snapshot / manual timelapse frame
	mux.HandleFunc("/opens1/timelapse/snap", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		jpg, err := s.camera.CaptureSnapshot(snapshotWait)
		if err != nil {
			s.writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		s.vision.mu.RLock()
		recording := s.vision.writer != nil
		s.vision.mu.RUnlock()
		if recording {
			s.vision.appendTimelapseFrame(jpg)
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mode": "appended_to_active", "bytes": len(jpg)})
			return
		}
		// Not printing: create a quick 1-frame sample timelapse clip so user can test playback!
		name := fmt.Sprintf("snap_%s.avi", time.Now().Format("20060102_150405"))
		full := filepath.Join(s.vision.dir, name)
		wr, err := newMJPEGAVIWriter(full, 1280, 720, 12)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		for i := 0; i < 6; i++ {
			_ = wr.WriteFrame(jpg)
		}
		_, _ = wr.Close()
		_ = os.WriteFile(strings.TrimSuffix(full, ".avi")+".jpg", jpg, 0644)
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "file": name, "url": "/opens1/timelapse/file/" + name})
	})

	mux.HandleFunc("/opens1/timelapse/file/", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(strings.TrimPrefix(r.URL.Path, "/opens1/timelapse/file/"))
		if name == "" || name == "." || strings.Contains(name, "..") {
			s.writeError(w, http.StatusBadRequest, "invalid filename")
			return
		}
		full := filepath.Join(s.vision.dir, name)
		if r.Method == http.MethodDelete {
			_ = os.Remove(full)
			if strings.HasSuffix(name, ".avi") {
				_ = os.Remove(strings.TrimSuffix(full, ".avi") + ".jpg")
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		if !fileExists(full) {
			s.writeError(w, http.StatusNotFound, "timelapse not found")
			return
		}
		if strings.HasSuffix(strings.ToLower(name), ".avi") {
			if r.URL.Query().Get("play") == "" {
				w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
			}
			w.Header().Set("Content-Type", "video/x-msvideo")
		}
		http.ServeFile(w, r, full)
	})

	mux.HandleFunc("/opens1/spaghetti", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, s.vision.GetSpaghettiStatus())
	})
	mux.HandleFunc("/opens1/spaghetti/scan", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		st, err := s.vision.RunSpaghettiScan(false)
		if err != nil {
			s.writeError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("/opens1/spaghetti/reset", func(w http.ResponseWriter, r *http.Request) {
		s.vision.ResetSpaghetti()
		s.writeJSON(w, http.StatusOK, s.vision.GetSpaghettiStatus())
	})
}
