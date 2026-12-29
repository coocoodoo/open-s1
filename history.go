package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Print history: what was printed, when, how long it took and how it ended, with a small picture
// that stays when the file is deleted. A job is written down when it starts, so a power cut
// leaves an entry too.

const (
	historyKeep = 200
	jobRunning  = "in_progress"
)

type HistoryJob struct {
	ID       string  `json:"id"`
	File     string  `json:"file"`
	Status   string  `json:"status"` // in_progress, completed, cancelled, error or interrupted
	Start    int64   `json:"start"`
	End      int64   `json:"end"`
	Printed  int     `json:"printed"`  // seconds of printing
	Total    int     `json:"total"`    // seconds including heating and pauses
	Filament float64 `json:"filament"` // mm
	Layer    int     `json:"layer"`
	Layers   int     `json:"layers"`
	Material string  `json:"material,omitempty"`
	Picture  bool    `json:"picture"`
	Exists   bool    `json:"exists"` // the file is still on the printer; filled in when listed
}

type HistoryService struct {
	srv  *OpenS1Server
	path string
	pics string

	mu        sync.Mutex
	jobs      []HistoryJob   // newest first
	current   bool           // jobs[0] is running
	undecided int            // seconds since the engine stopped without saying how it ended
	pictures  sync.WaitGroup // pictures that are still being made; each ends with a save
}

func NewHistoryService(srv *OpenS1Server, dir string) *HistoryService {
	h := &HistoryService{srv: srv, path: filepath.Join(dir, "history.json"), pics: filepath.Join(dir, "history")}
	if !loadSaved(h.path, &h.jobs) {
		h.jobs = nil
	}
	_ = os.MkdirAll(h.pics, 0755)
	return h
}

func (h *HistoryService) saveLocked() {
	if len(h.jobs) > historyKeep {
		for _, old := range h.jobs[historyKeep:] {
			_ = os.Remove(h.picture(old.ID))
		}
		h.jobs = h.jobs[:historyKeep]
	}
	if b, err := json.Marshal(h.jobs); err == nil {
		_ = writeFileAtomic(h.path, b)
	}
}

func (h *HistoryService) picture(id string) string { return filepath.Join(h.pics, id+".png") }

// tick runs once a second and follows the engine's print state.
func (h *HistoryService) tick() {
	if h == nil {
		return
	}
	st := h.srv.klipper.GetStatusSnapshot()
	ps, _ := st["print_stats"].(map[string]any)
	sd, _ := st["virtual_sdcard"].(map[string]any)
	if len(ps) == 0 {
		return
	}
	file, state := toString(ps["filename"]), strings.ToLower(toString(ps["state"]))
	active := h.srv.activePrintState() != "" && file != "" && !ownJob(file)

	h.mu.Lock()
	defer h.mu.Unlock()
	open := len(h.jobs) > 0 && h.jobs[0].Status == jobRunning
	if open && !h.current { // left over from before a restart
		if active && h.jobs[0].File == file {
			h.current = true
		} else {
			h.jobs[0].Status = "interrupted"
			open = false
			h.saveLocked()
		}
	}
	if open && active && h.jobs[0].File != file { // the next print began between two looks
		h.closeLocked("completed")
		open = false
	}
	if active && !open {
		total := int(toFloat(ps["total_duration"]))
		start := time.Now().Add(-time.Duration(total) * time.Second).Unix()
		id := fmt.Sprintf("%x", time.Now().UnixMilli())
		h.jobs = append([]HistoryJob{{ID: id, File: file, Status: jobRunning, Start: start}}, h.jobs...)
		h.current, open = true, true
		h.fillLocked(ps, sd)
		h.saveLocked()
		h.pictures.Add(1)
		go func() {
			defer h.pictures.Done()
			h.savePicture(id, file)
		}()
		return
	}
	if !open {
		return
	}
	if active {
		h.undecided = 0
		h.fillLocked(ps, sd)
		return
	}
	switch state {
	case "complete", "completed":
		h.fillLocked(ps, sd)
		h.closeLocked("completed")
	case "error":
		h.closeLocked("error")
	case "cancelled", "canceled":
		h.closeLocked("cancelled")
	default: // not decided yet, see endingTicks
		if h.undecided++; h.undecided >= endingTicks {
			h.closeLocked("cancelled")
		}
	}
}

// fillLocked keeps the largest values: the engine clears its counters when a job ends.
func (h *HistoryService) fillLocked(ps, sd map[string]any) {
	j := &h.jobs[0]
	j.Printed = max(j.Printed, int(toFloat(ps["print_duration"])))
	j.Total = max(j.Total, int(toFloat(ps["total_duration"])))
	j.Filament = max(j.Filament, toFloat(ps["filament_used"]))
	j.Layer = max(j.Layer, int(toFloat(sd["current_layer"])))
	j.Layers = max(j.Layers, int(toFloat(sd["total_layer"])))
	// The engine does not say how many layers some files have, such as the test prints of Open S1:
	// the history then showed "6 of 0 layers". The file was read for its preview, which knows.
	if j.Layers == 0 && h.srv != nil && h.srv.preview != nil {
		if in, ok := h.srv.preview.Info(h.srv.preview.KeyFor(j.File)); ok && in.Error == "" {
			j.Layers = in.Layers
		}
	}
	j.End = time.Now().Unix()
}

func (h *HistoryService) closeLocked(status string) {
	j := &h.jobs[0]
	j.Status, j.End = status, time.Now().Unix()
	if status == "completed" && j.Layers > 0 {
		j.Layer = j.Layers
	}
	h.current, h.undecided = false, 0
	h.saveLocked()
}

// savePicture stores a small copy of the 3D preview, or of the slicer's picture.
func (h *HistoryService) savePicture(id, file string) {
	var img image.Image
	key := h.srv.preview.KeyFor(file)
	material := ""
	if in, ok := h.srv.preview.Info(key); ok && in.Error == "" {
		if len(in.Materials) > 0 {
			material = in.Materials[0]
		}
		if p := h.srv.preview.Image(key); p != nil {
			colors := in.Colors
			if loaded := h.srv.loadedColors(file); loaded != nil {
				colors = loaded
			}
			img = p.Paint(colors, -1)
		}
	}
	if img == nil {
		if full, _, err := h.srv.safeGcodePath(file); err == nil {
			var meta GcodeFileInfo
			enrichGcodeMetadata(full, &meta, true)
			raw, _ := base64.StdEncoding.DecodeString(meta.ThumbnailB64)
			if c, err := png.DecodeConfig(bytes.NewReader(raw)); err == nil && c.Width <= 1024 && c.Height <= 1024 {
				if m, err := png.Decode(bytes.NewReader(raw)); err == nil {
					img = m
				}
			}
		}
	}
	ok := false
	if img != nil {
		b := img.Bounds()
		big := max(b.Dx(), b.Dy(), 1)
		w0, h0 := max(1, b.Dx()*128/big), max(1, b.Dy()*128/big)
		ok = writeWith(h.picture(id), func(w io.Writer) error { return png.Encode(w, scaleImage(toNRGBA(img), w0, h0)) }) == nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.jobs {
		if h.jobs[i].ID == id {
			h.jobs[i].Picture, h.jobs[i].Material = ok, material
			h.saveLocked()
			return
		}
	}
}

// printed tells how long the last print of a file took, once it has ended.
func (h *HistoryService) printed(file string) (seconds int, ok bool) {
	if h == nil || file == "" {
		return 0, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for i, j := range h.jobs {
		if j.File == file {
			if (i == 0 && h.current) || j.Status == jobRunning || j.Printed <= 0 {
				return 0, false
			}
			return j.Printed, true
		}
	}
	return 0, false
}

func (h *HistoryService) list() []HistoryJob {
	if h == nil {
		return []HistoryJob{}
	}
	h.mu.Lock()
	out := append([]HistoryJob{}, h.jobs...)
	h.mu.Unlock()
	for i := range out {
		full, _, err := h.srv.safeGcodePath(out[i].File)
		out[i].Exists = err == nil && fileExists(full)
	}
	return out
}

func (h *HistoryService) remove(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	kept := h.jobs[:0:0]
	for _, j := range h.jobs {
		if (id == "all" || j.ID == id) && j.Status != jobRunning {
			_ = os.Remove(h.picture(j.ID))
			continue
		}
		kept = append(kept, j)
	}
	h.jobs = kept
	h.saveLocked()
}

type historyTotals struct {
	Jobs     int     `json:"jobs"`
	Done     int     `json:"completed"`
	Printed  int     `json:"printed"`
	Total    int     `json:"total"`
	Filament float64 `json:"filament"`
	Longest  int     `json:"longest"`
}

func (h *HistoryService) totals() historyTotals {
	var t historyTotals
	if h == nil {
		return t
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, j := range h.jobs {
		t.Jobs++
		if j.Status == "completed" {
			t.Done++
		}
		t.Printed += j.Printed
		t.Total += j.Total
		t.Filament += j.Filament
		t.Longest = max(t.Longest, j.Printed)
	}
	return t
}

// The same data in the form Moonraker clients expect.
func (h *HistoryService) moonrakerList() map[string]any {
	jobs := []map[string]any{}
	for _, j := range h.list() {
		status := j.Status
		if status == "interrupted" {
			status = "klippy_shutdown"
		}
		var end any = j.End
		if status == jobRunning {
			end = nil
		}
		jobs = append(jobs, map[string]any{
			"job_id": j.ID, "exists": j.Exists, "filename": j.File, "status": status, "start_time": j.Start, "end_time": end,
			"print_duration": j.Printed, "total_duration": j.Total, "filament_used": j.Filament, "metadata": map[string]any{"layer_count": j.Layers},
		})
	}
	return map[string]any{"count": len(jobs), "jobs": jobs}
}

func (h *HistoryService) moonrakerTotals() map[string]any {
	t := h.totals()
	return map[string]any{"job_totals": map[string]any{
		"total_jobs": t.Jobs, "total_time": t.Total, "total_print_time": t.Printed, "total_filament_used": t.Filament, "longest_job": t.Longest, "longest_print": t.Longest,
	}}
}

var reHistoryID = regexp.MustCompile(`^[0-9a-f]{6,16}$`)

func (s *OpenS1Server) registerHistoryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/history", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && s.history != nil {
			id := r.URL.Query().Get("id")
			if id != "all" && !reHistoryID.MatchString(id) {
				s.writeError(w, http.StatusBadRequest, "unknown entry")
				return
			}
			s.history.remove(id)
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"jobs": s.history.list(), "totals": s.history.totals()})
	})
	mux.HandleFunc("/opens1/history/picture/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/opens1/history/picture/"), ".png")
		if s.history == nil || !reHistoryID.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeFile(w, r, s.history.picture(id))
	})
	mux.HandleFunc("/server/history/list", func(w http.ResponseWriter, r *http.Request) { s.writeMoonraker(w, s.history.moonrakerList()) })
	mux.HandleFunc("/server/history/totals", func(w http.ResponseWriter, r *http.Request) { s.writeMoonraker(w, s.history.moonrakerTotals()) })
}
