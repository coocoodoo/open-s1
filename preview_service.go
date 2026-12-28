package main

import (
	"compress/gzip"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

// Preview cache. Each G-code file is baked once into three files named after its key:
//
//	<key>.osm   3D toolpaths, gzip-compressed, sent as is to the browser
//	<key>.osg   pixel data for the touchscreen (see preview_render.go), gzip-compressed
//	<key>.png   picture for file lists
//	<key>.json  summary; written last, so its presence means the bake is complete
//
// Baking runs in a separate process at idle priority. The printer has one CPU core that also
// feeds the motion controller, so a bake is stopped as soon as a print starts to extrude.

const bakeCommand = "bake-preview"

// A printer can hold hundreds of files. The newest ones are prepared ahead, any other when
// someone opens it, and only the most recently opened of those are kept.
var (
	previewAhead  = 40
	previewOpened = 24
)

type PreviewInfo struct {
	Layers     int        `json:"layers"`
	Height     float64    `json:"height"`
	Size       [3]float64 `json:"size"`
	Points     int        `json:"points"`
	Colors     [][3]int   `json:"colors"`
	Materials  []string   `json:"materials"`
	Simplified bool       `json:"simplified"`
	FirstPos   int64      `json:"first_pos"`       // where the first printed layer starts in the file
	Error      string     `json:"error,omitempty"` // the file cannot be previewed; do not retry
}

type PreviewService struct {
	srv  *OpenS1Server
	dir  string
	kick chan struct{}
	// bake is replaced in tests; the default starts a separate process.
	bake func(ctx context.Context, gcode, outBase string) error

	mu       sync.Mutex
	infos    map[string]*PreviewInfo // finished bakes, so a file list does not read hundreds of files
	wanted   []string                // files someone is looking at, most recent first
	baking   string                  // file being baked, for the UI
	retries  map[string]int
	cleared  int // counts Clear, so a preview that was being made meanwhile is not taken
	imageKey string
	image    *previewImage
}

func NewPreviewService(srv *OpenS1Server, dir string) *PreviewService {
	return &PreviewService{srv: srv, dir: dir, kick: make(chan struct{}, 1), bake: spawnBake, retries: map[string]int{}, infos: map[string]*PreviewInfo{}}
}

func previewKey(rel string, size int64, mod int64) string {
	sum := sha1.Sum([]byte(fmt.Sprintf("v1|%s|%d|%d", filepath.ToSlash(rel), size, mod)))
	return hex.EncodeToString(sum[:8])
}

// KeyFor returns the cache key of a G-code file, or "" when the file does not exist.
func (p *PreviewService) KeyFor(rel string) string {
	if p == nil || rel == "" {
		return ""
	}
	full, clean, err := p.srv.safeGcodePath(rel)
	if err != nil {
		return ""
	}
	st, err := os.Stat(full)
	if err != nil {
		return ""
	}
	return previewKey(clean, st.Size(), st.ModTime().Unix())
}

func (p *PreviewService) base(key string) string { return filepath.Join(p.dir, key) }

// Info returns the summary of a finished bake.
func (p *PreviewService) Info(key string) (*PreviewInfo, bool) {
	if p == nil || key == "" {
		return nil, false
	}
	p.mu.Lock()
	in := p.infos[key]
	p.mu.Unlock()
	if in != nil {
		return in, true
	}
	b, err := os.ReadFile(p.base(key) + ".json")
	if err != nil {
		return nil, false
	}
	in = &PreviewInfo{}
	if json.Unmarshal(b, in) != nil {
		return nil, false
	}
	p.mu.Lock()
	p.infos[key] = in
	p.mu.Unlock()
	return in, true
}

// Want moves a file to the front of the queue, or marks its preview as used.
func (p *PreviewService) Want(rel string) {
	key := p.KeyFor(rel)
	if key == "" {
		return
	}
	if _, done := p.Info(key); done {
		now := time.Now()
		_ = os.Chtimes(p.base(key)+".json", now, now)
		return
	}
	_, clean, _ := p.srv.safeGcodePath(rel)
	p.mu.Lock()
	first := len(p.wanted) > 0 && p.wanted[0] == clean
	if !first {
		p.wanted = append([]string{clean}, slices.DeleteFunc(p.wanted, func(w string) bool { return w == clean })...)
		if len(p.wanted) > previewOpened {
			p.wanted = p.wanted[:previewOpened]
		}
	}
	p.mu.Unlock()
	if !first {
		p.Notify()
	}
}

// Clear throws all previews away. The newest are made again when the printer is idle.
func (p *PreviewService) Clear() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.wanted, p.retries = nil, map[string]int{}
	p.cleared++
	p.mu.Unlock()
	p.cleanUp(nil)
	p.Notify()
}

func (p *PreviewService) Ready(key string) bool {
	in, ok := p.Info(key)
	return ok && in.Error == ""
}

// Image returns the touchscreen pixel data; the last one used stays in memory.
func (p *PreviewService) Image(key string) *previewImage {
	if p == nil || key == "" {
		return nil
	}
	p.mu.Lock()
	if p.imageKey == key {
		defer p.mu.Unlock()
		return p.image
	}
	p.mu.Unlock()
	// Reading and unpacking takes a while, and the job status of every picture and every page
	// request needs the same lock. It is taken again only to keep the result.
	f, err := os.Open(p.base(key) + ".osg")
	if err != nil {
		return nil
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(gz, 8<<20))
	if err != nil {
		return nil
	}
	img, err := decodePreviewImage(b)
	if err != nil {
		return nil
	}
	p.mu.Lock()
	p.imageKey, p.image = key, img
	p.mu.Unlock()
	return img
}

// Rekey keeps the cached preview when OpenS1 edits a file before printing it. The added lines
// are start and end commands, so the model is still right.
func (p *PreviewService) Rekey(oldKey, newKey string) {
	if p == nil || oldKey == "" || newKey == "" || oldKey == newKey || !p.Ready(oldKey) {
		return
	}
	for _, ext := range []string{".osm", ".osg", ".png", ".json"} {
		if err := os.Rename(p.base(oldKey)+ext, p.base(newKey)+ext); err != nil {
			return
		}
	}
	p.mu.Lock()
	p.infos[newKey] = p.infos[oldKey]
	delete(p.infos, oldKey)
	p.mu.Unlock()
}

// Notify asks for a look at the file list soon, for example after an upload.
func (p *PreviewService) Notify() {
	if p == nil {
		return
	}
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

func (p *PreviewService) Start(ctx context.Context) {
	if err := os.MkdirAll(p.dir, 0755); err != nil {
		log.Printf("[preview] disabled: %v", err)
		return
	}
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-p.kick:
			case <-ticker.C:
			}
			for p.bakeNext(ctx) {
			}
		}
	}()
}

// extruding reports whether a print has started to lay down plastic. Heating, homing and
// probing before that leave the CPU mostly idle.
func (p *PreviewService) extruding() bool {
	if p.srv.activePrintState() == "" {
		return false
	}
	ps, _ := p.srv.klipper.GetStatusSnapshot()["print_stats"].(map[string]any)
	return toFloat(ps["filament_used"]) > 0
}

// bakeNext bakes one missing preview and reports whether there may be more work.
func (p *PreviewService) bakeNext(ctx context.Context) bool {
	if ctx.Err() != nil || p.extruding() || !enoughSpace(p.dir, reservePreview) {
		return false
	}
	files := p.srv.listGcodeFiles()
	p.mu.Lock()
	wanted := slices.Clone(p.wanted)
	p.mu.Unlock()
	keep := map[string]bool{}
	known := map[string]bool{}
	var next *GcodeFileInfo
	rank := len(wanted) + len(files)
	for i := range files { // newest first
		key := previewKey(files[i].Path, files[i].Size, int64(files[i].Modified))
		known[key] = true
		at := slices.Index(wanted, files[i].Path)
		_, done := p.Info(key)
		if i >= previewAhead && (at < 0 || done) {
			continue // keepOpened decides about finished ones
		}
		keep[key] = true
		if at < 0 {
			at = len(wanted) + i
		}
		if !done && at < rank && p.tries(key) < 3 {
			next, rank = &files[i], at
		}
	}
	p.keepOpened(known, keep)
	p.cleanUp(keep)
	if next == nil {
		return false
	}
	full, clean, err := p.srv.safeGcodePath(next.Path)
	if err != nil {
		return false
	}
	key := previewKey(clean, next.Size, int64(next.Modified))

	p.mu.Lock()
	p.baking = clean
	cleared := p.cleared
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.baking = ""
		p.mu.Unlock()
	}()

	bctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	stopped := make(chan struct{})
	watcherDone := make(chan struct{})
	yielded := false
	go func() {
		defer close(watcherDone)
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stopped:
				return
			case <-t.C:
				if p.extruding() {
					yielded = true
					cancel()
					return
				}
			}
		}
	}()
	begin := time.Now()
	err = p.bake(bctx, full, p.base(key))
	close(stopped)
	<-watcherDone
	if yielded {
		log.Printf("[preview] paused: a print is running")
		return false
	}
	if err != nil {
		p.mu.Lock()
		p.retries[key]++
		p.mu.Unlock()
		log.Printf("[preview] %s: %v", clean, err)
		return true
	}
	p.mu.Lock()
	whole := cleared == p.cleared
	p.mu.Unlock()
	if !whole {
		// "Clear previews" came while this one was made. The files written before it are gone
		// and the ones after it are there: a preview marked ready whose 3D view is missing.
		for _, ext := range []string{".osm", ".osg", ".png", ".json"} {
			_ = os.Remove(p.base(key) + ext)
		}
		p.mu.Lock()
		delete(p.infos, key)
		p.mu.Unlock()
		return true
	}
	log.Printf("[preview] %s ready in %.1fs", clean, time.Since(begin).Seconds())
	return true
}

var rePreviewFile = regexp.MustCompile(`^([0-9a-f]{16})\.(osm|osg|png|json)$`)

func (p *PreviewService) tries(key string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.retries[key]
}

// keepOpened adds the previews of older files that were opened most recently.
func (p *PreviewService) keepOpened(known, keep map[string]bool) {
	type used struct {
		key string
		at  time.Time
	}
	var list []used
	entries, _ := os.ReadDir(p.dir)
	for _, e := range entries {
		key, isInfo := strings.CutSuffix(e.Name(), ".json")
		if !isInfo || keep[key] || !known[key] {
			continue
		}
		if info, err := e.Info(); err == nil {
			list = append(list, used{key, info.ModTime()})
		}
	}
	slices.SortFunc(list, func(a, b used) int { return b.at.Compare(a.at) })
	for _, u := range list[:min(len(list), previewOpened)] {
		keep[u.key] = true
	}
}

func (p *PreviewService) cleanUp(keep map[string]bool) {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		m := rePreviewFile.FindStringSubmatch(e.Name())
		if (m != nil && !keep[m[1]]) || strings.HasSuffix(e.Name(), ".tmp") {
			_ = os.Remove(filepath.Join(p.dir, e.Name()))
		}
	}
	p.mu.Lock()
	for key := range p.infos {
		if !keep[key] {
			delete(p.infos, key)
		}
	}
	p.mu.Unlock()
}

// spawnBake runs this program again as a low-priority child. A separate process keeps the
// memory it needs away from the daemon, and the system ends it first if memory runs out.
func spawnBake(ctx context.Context, gcode, outBase string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, self, bakeCommand, gcode, outBase)
	cmd.Env = append(os.Environ(), "GOMAXPROCS=1", "GOMEMLIMIT=72MiB", "GOGC=40")
	// The watchdog finds the daemon by name with ps. A helper that carried the same name, or
	// outlived a crashed daemon, would keep it from being restarted.
	cmd.Args[0] = "os1-preview"
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	dieWithParent(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

// RunBakeCommand is the child process entry point.
func RunBakeCommand(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: "+bakeCommand+" <file.gcode> <output base>")
		return 2
	}
	enterIdlePriority()
	runtime.GOMAXPROCS(1)
	if err := BakePreview(args[0], args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// BakePreview writes the cached files for one G-code file.
func BakePreview(gcode, outBase string) error {
	m, err := ParsePreview(gcode)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return err
		}
		// Remember files without printable paths so they are not tried again and again.
		return writeWith(outBase+".json", func(w io.Writer) error {
			return json.NewEncoder(w).Encode(PreviewInfo{Error: err.Error()})
		})
	}
	if err := writeWith(outBase+".osm", func(w io.Writer) error {
		gz, _ := gzip.NewWriterLevel(w, 5)
		if _, err := m.WriteTo(gz); err != nil {
			return err
		}
		return gz.Close()
	}); err != nil {
		return err
	}
	img := RenderPreview(m)
	info := PreviewInfo{
		FirstPos: int64(m.Layers[0].Offset), Layers: len(m.Layers), Height: m.Max[2], Points: m.points(), Colors: m.Colors, Materials: m.Materials, Simplified: m.Simplified,
		Size: [3]float64{m.Max[0] - m.Min[0], m.Max[1] - m.Min[1], m.Max[2]},
	}
	m = nil
	debug.FreeOSMemory()
	if err := writeWith(outBase+".osg", func(w io.Writer) error {
		gz, _ := gzip.NewWriterLevel(w, 5)
		if _, err := gz.Write(img.encode()); err != nil {
			return err
		}
		return gz.Close()
	}); err != nil {
		return err
	}
	if err := writeWith(outBase+".png", func(w io.Writer) error { return png.Encode(w, img.Paint(info.Colors, -1)) }); err != nil {
		return err
	}
	return writeWith(outBase+".json", func(w io.Writer) error { return json.NewEncoder(w).Encode(info) })
}

func writeWith(path string, fill func(io.Writer) error) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := fill(f); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func parseColorList(list string) [][3]int {
	var out [][3]int
	for _, h := range strings.Split(list, "-") {
		b, err := hex.DecodeString(h)
		if err != nil || len(b) != 3 || len(out) == 16 {
			return nil
		}
		out = append(out, [3]int{int(b[0]), int(b[1]), int(b[2])})
	}
	return out
}

func (s *OpenS1Server) registerPreviewRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/preview", func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Query().Get("filename")
		key := s.preview.KeyFor(name)
		if key == "" {
			s.writeError(w, http.StatusNotFound, "file not found")
			return
		}
		s.preview.Want(name)
		info, done := s.preview.Info(key)
		s.writeJSON(w, http.StatusOK, map[string]any{"key": key, "ready": done && info.Error == "", "info": info})
	})
	mux.HandleFunc("/opens1/preview/file/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/opens1/preview/file/")
		if s.preview == nil || !rePreviewFile.MatchString(name) {
			http.NotFound(w, r)
			return
		}
		full := filepath.Join(s.preview.dir, name)
		if !fileExists(full) {
			http.NotFound(w, r)
			return
		}
		// The key changes whenever the G-code changes, so browsers may keep these for good.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		// ?colors=00bb31-ffffff paints the picture in the colours of the loaded spools.
		if colors := parseColorList(r.URL.Query().Get("colors")); colors != nil && strings.HasSuffix(name, ".png") {
			if img := s.preview.Image(strings.TrimSuffix(name, ".png")); img != nil {
				w.Header().Set("Content-Type", "image/png")
				_ = png.Encode(w, img.Paint(colors, -1))
				return
			}
		}
		if strings.HasSuffix(name, ".osm") || strings.HasSuffix(name, ".osg") {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Encoding", "gzip")
		}
		http.ServeFile(w, r, full)
	})
}
