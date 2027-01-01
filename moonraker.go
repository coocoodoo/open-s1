package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type GcodeMetaCache struct {
	mu      sync.RWMutex
	entries map[string]GcodeFileInfo
	queued  map[string]bool
	queueCh chan string
}

func NewGcodeMetaCache() *GcodeMetaCache {
	c := &GcodeMetaCache{
		entries: make(map[string]GcodeFileInfo),
		queued:  make(map[string]bool),
		queueCh: make(chan string, 4096),
	}
	go c.worker()
	return c
}

func (c *GcodeMetaCache) worker() {
	for fullPath := range c.queueCh {
		st, err := os.Stat(fullPath)
		if err == nil {
			info := GcodeFileInfo{
				Modified: float64(st.ModTime().Unix()),
				Size:     st.Size(),
			}
			enrichGcodeMetadata(fullPath, &info, false)
			c.mu.Lock()
			c.entries[fullPath] = info
			delete(c.queued, fullPath)
			c.mu.Unlock()
		} else {
			c.mu.Lock()
			delete(c.queued, fullPath)
			c.mu.Unlock()
		}
	}
}

func (c *GcodeMetaCache) LookupOrQueue(fullPath string, size int64, mod float64) (GcodeFileInfo, bool) {
	c.mu.RLock()
	cached, ok := c.entries[fullPath]
	c.mu.RUnlock()
	if ok && cached.Size == size && cached.Modified == mod {
		return cached, true
	}
	c.mu.Lock()
	if !c.queued[fullPath] {
		c.queued[fullPath] = true
		select {
		case c.queueCh <- fullPath:
		default:
			delete(c.queued, fullPath)
		}
	}
	c.mu.Unlock()
	return GcodeFileInfo{}, false
}

type GcodeFileInfo struct {
	Path          string  `json:"path"`
	Modified      float64 `json:"modified"`
	Size          int64   `json:"size"`
	Permissions   string  `json:"permissions"`
	EstimatedTime float64 `json:"estimated_time,omitempty"`
	FilamentTotal float64 `json:"filament_total,omitempty"`
	LayerHeight   float64 `json:"layer_height,omitempty"`
	FirstLayerH   float64 `json:"first_layer_height,omitempty"`
	LayerCount    int     `json:"layer_count,omitempty"`
	Slicer        string  `json:"slicer,omitempty"`
	ThumbnailB64  string  `json:"thumbnail_b64,omitempty"`
	Preview       string  `json:"opens1_preview,omitempty"` // cache key of the 3D preview
}

func (s *OpenS1Server) writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *OpenS1Server) writeMoonraker(w http.ResponseWriter, result any) {
	s.writeJSON(w, http.StatusOK, map[string]any{"result": result})
}

func (s *OpenS1Server) writeError(w http.ResponseWriter, code int, msg string) {
	s.writeJSON(w, code, map[string]any{
		"error": map[string]any{"code": code, "message": msg},
	})
}

func (s *OpenS1Server) buildServerInfo() map[string]any {
	klippyState := "disconnected"
	if s.klipper.IsConnected() {
		info := s.klipper.GetInfo()
		if st, ok := info["state"].(string); ok && st != "" {
			klippyState = st
		} else {
			klippyState = "ready"
		}
	}
	return map[string]any{
		"klippy_connected":            s.klipper.IsConnected(),
		"klippy_state":                klippyState,
		"components":                  []string{"file_manager", "machine", "klippy_apis", "webcams", "opens1"},
		"failed_components":           []string{},
		"registered_directories":      []string{"gcodes", "config"},
		"warnings":                    []string{},
		"websocket_count":             s.ws.count(),
		"moonraker_version":           "v0.9.3-opens1-" + OpenS1Version,
		"api_version":                 []int{1, 5, 0},
		"api_version_string":          "1.5.0",
		"missing_klippy_requirements": []string{},
	}
}

func (s *OpenS1Server) buildServerConfig() map[string]any {
	return map[string]any{
		"config": map[string]any{
			"server": map[string]any{
				"host": "0.0.0.0",
				"port": 7125,
			},
			"file_manager": map[string]any{
				"enable_object_processing": false,
			},
			"octoprint_compat": map[string]any{},
		},
		"orig":  map[string]any{},
		"files": []any{},
	}
}

func (s *OpenS1Server) buildPrinterInfo() map[string]any {
	info := s.klipper.GetInfo()
	if _, ok := info["hostname"]; !ok {
		h, _ := os.Hostname()
		info["hostname"] = h
	}
	if _, ok := info["software_version"]; !ok {
		info["software_version"] = "OpenS1-" + OpenS1Version + " (Kobra S1 Local)"
	}
	if _, ok := info["cpu_info"]; !ok {
		info["cpu_info"] = "Rockchip RV1106 ARMv7"
	}
	return info
}

func (s *OpenS1Server) buildWebcamsList() map[string]any {
	return map[string]any{
		"webcams": []map[string]any{
			{
				"name":            "Kobra S1 Local Camera",
				"location":        "printer",
				"service":         "mjpegstreamer-adaptive",
				"target_fps":      15,
				"stream_url":      "/webcam/?action=stream",
				"snapshot_url":    "/webcam/?action=snapshot",
				"flip_horizontal": false,
				"flip_vertical":   false,
				"rotation":        0,
				"aspect_ratio":    "16:9",
				"enabled":         true,
				"source":          "opens1",
			},
		},
	}
}

func (s *OpenS1Server) buildFileRoots() []map[string]any {
	return []map[string]any{
		{"name": "gcodes", "path": s.gcodeDir, "permissions": "rw"},
		{"name": "config", "path": filepath.Dir(s.printerCfg), "permissions": "rw"},
	}
}

func (s *OpenS1Server) safeGcodePath(rel string) (string, string, error) {
	rel = strings.TrimPrefix(filepath.ToSlash(rel), "/")
	clean := filepath.Clean(rel)
	if clean == "." || clean == "" || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return "", "", fmt.Errorf("invalid filename: %q", rel)
	}
	full := filepath.Join(s.gcodeDir, clean)
	absRoot, _ := filepath.Abs(s.gcodeDir)
	absFull, _ := filepath.Abs(full)
	if !strings.HasPrefix(absFull, absRoot) {
		return "", "", fmt.Errorf("path escapes gcode directory")
	}
	return full, filepath.ToSlash(clean), nil
}

func (s *OpenS1Server) listGcodeFiles() []GcodeFileInfo {
	var files []GcodeFileInfo
	_ = filepath.WalkDir(s.gcodeDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext != ".gcode" && ext != ".gco" && ext != ".g" || ownJob(d.Name()) {
			return nil
		}
		rel, err := filepath.Rel(s.gcodeDir, path)
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		item := GcodeFileInfo{
			Path:        filepath.ToSlash(rel),
			Modified:    float64(info.ModTime().Unix()),
			Size:        info.Size(),
			Permissions: "rw",
		}
		if s.metaCache != nil {
			if cached, ok := s.metaCache.LookupOrQueue(path, item.Size, item.Modified); ok {
				item.EstimatedTime = cached.EstimatedTime
				item.FilamentTotal = cached.FilamentTotal
				item.LayerHeight = cached.LayerHeight
				item.FirstLayerH = cached.FirstLayerH
				item.LayerCount = cached.LayerCount
				item.Slicer = cached.Slicer
			}
		}
		if key := previewKey(item.Path, item.Size, info.ModTime().Unix()); s.preview.Ready(key) {
			item.Preview = key
		}
		files = append(files, item)
		return nil
	})
	sort.Slice(files, func(i, j int) bool {
		return files[i].Modified > files[j].Modified
	})
	if files == nil {
		files = []GcodeFileInfo{}
	}
	return files
}

var (
	reEstTime     = regexp.MustCompile(`(?i)estimated printing time.*?=\s*(.+)`)
	reFilamentMM  = regexp.MustCompile(`(?i)filament used \[mm\]\s*=\s*([0-9.]+)`)
	reLayerH      = regexp.MustCompile(`(?i)(?:^;\s*layer_height\s*=\s*|LAYER_HEIGHT:)([0-9.]+)`)
	reFirstLayerH = regexp.MustCompile(`(?i)(?:first_layer_height\s*=\s*)([0-9.]+)`)
	reTotalLayers = regexp.MustCompile(`(?i)(?:total layer number:|total_layers\s*=)\s*(\d+)`)
)

func parseHumanDuration(s string) float64 {
	var total float64
	re := regexp.MustCompile(`(\d+)\s*([dhms])`)
	for _, m := range re.FindAllStringSubmatch(strings.ToLower(s), -1) {
		v, _ := strconv.ParseFloat(m[1], 64)
		switch m[2] {
		case "d":
			total += v * 86400
		case "h":
			total += v * 3600
		case "m":
			total += v * 60
		case "s":
			total += v
		}
	}
	return total
}

func enrichGcodeMetadata(fullPath string, out *GcodeFileInfo, includeThumb bool) {
	f, err := os.Open(fullPath)
	if err != nil {
		return
	}
	defer f.Close()

	// Scan first 400 lines (header & OrcaSlicer thumbnail) + last 200 lines (footer)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 512*1024)
	inThumb := false
	var thumbBuf strings.Builder
	var bestThumb string

	// A plain search first: running every pattern on every line of 250 files takes this CPU
	// the better part of a minute.
	parseLine := func(line string) {
		if strings.HasPrefix(line, "; generated by ") && out.Slicer == "" {
			out.Slicer = strings.TrimSpace(strings.TrimPrefix(line, "; generated by "))
		}
		low := strings.ToLower(line)
		find := func(word string, re *regexp.Regexp) string {
			if strings.Contains(low, word) {
				if m := re.FindStringSubmatch(line); len(m) == 2 {
					return m[1]
				}
			}
			return ""
		}
		if v := find("estimated printing time", reEstTime); out.EstimatedTime == 0 && v != "" {
			out.EstimatedTime = parseHumanDuration(v)
		}
		if v := find("filament used [mm]", reFilamentMM); out.FilamentTotal == 0 && v != "" {
			out.FilamentTotal, _ = strconv.ParseFloat(v, 64)
		}
		if v := find("layer_height", reLayerH); out.LayerHeight == 0 && v != "" {
			out.LayerHeight, _ = strconv.ParseFloat(v, 64)
		}
		if v := find("first_layer_height", reFirstLayerH); out.FirstLayerH == 0 && v != "" {
			out.FirstLayerH, _ = strconv.ParseFloat(v, 64)
		}
		if v := find("total", reTotalLayers); out.LayerCount == 0 && v != "" {
			out.LayerCount, _ = strconv.Atoi(v)
		}
	}

	for i := 0; i < 600 && scanner.Scan(); i++ {
		line := scanner.Text()
		if strings.HasPrefix(line, "; thumbnail begin") {
			inThumb = true
			thumbBuf.Reset()
			continue
		}
		if strings.HasPrefix(line, "; thumbnail end") {
			inThumb = false
			if thumbBuf.Len() > len(bestThumb) {
				bestThumb = thumbBuf.String()
			}
			continue
		}
		if inThumb {
			if includeThumb && strings.HasPrefix(line, "; ") {
				thumbBuf.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "; ")))
			}
			continue
		}
		if strings.HasPrefix(line, ";") {
			parseLine(line)
		}
	}
	if includeThumb && bestThumb != "" {
		out.ThumbnailB64 = bestThumb
	}

	// Read tail 32KB for OrcaSlicer/PrusaSlicer footer stats
	if st, err := f.Stat(); err == nil && st.Size() > 1024 {
		off := st.Size() - 32768
		if off < 0 {
			off = 0
		}
		if _, err := f.Seek(off, io.SeekStart); err == nil {
			tailScan := bufio.NewScanner(f)
			for tailScan.Scan() {
				line := tailScan.Text()
				if strings.HasPrefix(line, ";") {
					parseLine(line)
				}
			}
		}
	}
}

const maxUpload = 2 << 30 // no print file comes near this

// printableName says whether a file is one the printer lists and prints.
func printableName(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".gcode", ".gco", ".g":
		return true
	}
	return false
}

func (s *OpenS1Server) handleUpload(w http.ResponseWriter, r *http.Request, octoMode bool) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	s.ioBusy.Add(1)
	defer s.ioBusy.Add(-1)
	// The engine writes its own files here too; a full disk would hurt more than a refused upload.
	if n := r.ContentLength; n > 0 && !enoughSpace(s.gcodeDir, uint64(n)+reserveUpload) {
		_, free, _ := diskUsage(s.gcodeDir)
		s.writeError(w, http.StatusInsufficientStorage, fmt.Sprintf("not enough space on the printer: the file needs %s, %s are free. Delete old files first", sizeText(uint64(n)), sizeText(free)))
		return
	}
	// Stream multipart upload safely up to 512MB
	mr, err := r.MultipartReader()
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid multipart upload: "+err.Error())
		return
	}

	var (
		subPath   string
		printNow  bool
		savedRel  string
		savedFull string
		savedSize int64
		tempPath  string
		origName  string
	)

	defer func() {
		if tempPath != "" {
			_ = os.Remove(tempPath)
		}
	}()

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "upload read error: "+err.Error())
			return
		}
		field := part.FormName()
		if field == "file" {
			origName = filepath.Base(part.FileName())
			if origName == "" || origName == "." {
				origName = fmt.Sprintf("orca_%d.gcode", time.Now().Unix())
			}
			// Only what the printer can print is kept. Anything else would sit on the flash
			// where no page shows it and nothing ever deletes it.
			if !printableName(origName) {
				s.writeError(w, http.StatusUnsupportedMediaType, fmt.Sprintf("%s is not stored: the printer keeps G-code files only (.gcode, .gco, .g)", origName))
				return
			}
			// A sender that does not say how large its file is was let through above. No file
			// may take the room the engine needs for its own.
			room := int64(maxUpload)
			if _, free, ok := diskUsage(s.gcodeDir); ok {
				room = min(room, int64(free)-reserveUpload)
			}
			if room <= 0 {
				s.writeError(w, http.StatusInsufficientStorage, "not enough space on the printer. Delete old files first")
				return
			}
			_ = os.MkdirAll(s.gcodeDir, 0755)
			if tempPath != "" { // a second file in one upload: the first would stay behind for ever
				_ = os.Remove(tempPath)
				tempPath = ""
			}
			tmp, err := os.CreateTemp(s.gcodeDir, ".upload_*.tmp")
			if err != nil {
				s.writeError(w, http.StatusInternalServerError, "create temp failed: "+err.Error())
				return
			}
			tempPath = tmp.Name()
			n, copyErr := io.Copy(tmp, io.LimitReader(part, room+1))
			tmp.Close()
			if copyErr != nil {
				s.writeError(w, http.StatusInternalServerError, "write failed: "+copyErr.Error())
				return
			}
			if n > room {
				s.writeError(w, http.StatusInsufficientStorage, fmt.Sprintf("not enough space on the printer: the file is larger than the %s that are free for it. Delete old files first", sizeText(uint64(room))))
				return
			}
			savedSize = n
		} else {
			b, _ := io.ReadAll(io.LimitReader(part, 4096))
			val := strings.TrimSpace(string(b))
			switch field {
			case "path":
				subPath = val
			case "print":
				printNow = strings.EqualFold(val, "true") || val == "1"
			}
		}
		part.Close()
	}

	if tempPath == "" {
		s.writeError(w, http.StatusBadRequest, "missing 'file' form field")
		return
	}

	relTarget := origName
	subPath = strings.ReplaceAll(subPath, "\\", "/")
	if subPath != "" && subPath != "." && subPath != "/" {
		relTarget = filepath.ToSlash(filepath.Join(subPath, origName))
	}
	full, cleanRel, err := s.safeGcodePath(engineSafeName(relTarget))
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if why := s.fileInUse(cleanRel); why != "" {
		s.writeError(w, http.StatusConflict, fmt.Sprintf("%s is not replaced: %s. Stop the print first, or send the file under another name.", cleanRel, why))
		return
	}
	_ = os.MkdirAll(filepath.Dir(full), 0755)
	if err := os.Rename(tempPath, full); err != nil {
		s.writeError(w, http.StatusInternalServerError, "finalize upload failed: "+err.Error())
		return
	}
	tempPath = ""
	savedRel = cleanRel
	savedFull = full
	s.preview.Notify()
	log.Printf("[upload] saved %s (%d bytes, print=%v)", savedRel, savedSize, printNow)

	printStarted := false
	printError := ""
	if printNow {
		if err := s.startPrintFile(savedRel); err != nil {
			log.Printf("[upload] auto-print failed: %v", err)
			printError = err.Error()
			// The slicer says "sent" whatever comes back here. A print that was turned away
			// before it began, because a job is running for example, left nothing on the
			// printer's screens either: the file was there and nothing happened.
			if s.prep.lastError() != printError {
				s.notices.add(Notice{Title: "The print did not start", Text: "The file is stored on the printer. " + sentence(printError)})
			}
		} else {
			printStarted = true
		}
	}

	st, _ := os.Stat(savedFull)
	mod := float64(time.Now().Unix())
	if st != nil {
		mod = float64(st.ModTime().Unix())
	}

	if octoMode {
		s.writeJSON(w, http.StatusCreated, map[string]any{
			"files": map[string]any{
				"local": map[string]any{
					"name":   filepath.Base(savedRel),
					"path":   savedRel,
					"origin": "local",
					"size":   savedSize,
				},
			},
			"done": true,
		})
		return
	}

	s.writeJSON(w, http.StatusCreated, map[string]any{
		"item": map[string]any{
			"path":        savedRel,
			"root":        "gcodes",
			"modified":    mod,
			"size":        savedSize,
			"permissions": "rw",
		},
		"print_started": printStarted,
		"print_error":   printError,
		"print_queued":  false,
		"action":        "create_file",
	})
}

func (s *OpenS1Server) registerMoonrakerRoutes(mux *http.ServeMux) {
	// Moonraker WebSocket
	mux.HandleFunc("/websocket", s.ws.HandleUpgrade)

	// Server endpoints
	mux.HandleFunc("/server/info", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, s.buildServerInfo())
	})
	mux.HandleFunc("/server/config", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, s.buildServerConfig())
	})
	mux.HandleFunc("/server/temperature_store", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, s.klipper.GetTempStore())
	})
	mux.HandleFunc("/server/gcode_store", func(w http.ResponseWriter, r *http.Request) {
		count, _ := strconv.Atoi(r.URL.Query().Get("count"))
		if count <= 0 {
			count = 100
		}
		s.writeMoonraker(w, map[string]any{"gcode_store": s.klipper.GetGcodeLog(count)})
	})
	mux.HandleFunc("/server/webcams/list", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, s.buildWebcamsList())
	})
	mux.HandleFunc("/server/files/roots", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, s.buildFileRoots())
	})
	mux.HandleFunc("/server/files/list", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, s.listGcodeFiles())
	})
	mux.HandleFunc("/server/files/directory", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, map[string]any{
			"dirs":       []any{},
			"files":      s.listGcodeFiles(),
			"disk_usage": getDiskUsage(s.gcodeDir),
			"root_info":  map[string]any{"name": "gcodes", "permissions": "rw"},
		})
	})
	mux.HandleFunc("/server/files/metadata", func(w http.ResponseWriter, r *http.Request) {
		fn := r.URL.Query().Get("filename")
		full, clean, err := s.safeGcodePath(fn)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		st, err := os.Stat(full)
		if err != nil {
			s.writeError(w, http.StatusNotFound, "file not found")
			return
		}
		meta := GcodeFileInfo{
			Path:        clean,
			Modified:    float64(st.ModTime().Unix()),
			Size:        st.Size(),
			Permissions: "rw",
		}
		enrichGcodeMetadata(full, &meta, true)
		s.writeMoonraker(w, meta)
	})
	mux.HandleFunc("/server/files/upload", func(w http.ResponseWriter, r *http.Request) {
		s.handleUpload(w, r, false)
	})
	mux.HandleFunc("/server/files/gcodes/", func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, "/server/files/gcodes/")
		full, clean, err := s.safeGcodePath(rel)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		switch r.Method {
		case http.MethodDelete:
			if why := s.fileInUse(clean); why != "" {
				s.writeError(w, http.StatusConflict, fmt.Sprintf("%s is not deleted: %s.", clean, why))
				return
			}
			if err := os.Remove(full); err != nil {
				s.writeError(w, http.StatusNotFound, err.Error())
				return
			}
			_ = os.Remove(acmPath(full))
			s.writeMoonraker(w, map[string]any{"item": map[string]any{"path": clean, "root": "gcodes"}, "action": "delete_file"})
		case http.MethodGet:
			http.ServeFile(w, r, full)
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "GET or DELETE required")
		}
	})

	// Printer endpoints
	mux.HandleFunc("/printer/info", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, s.buildPrinterInfo())
	})
	mux.HandleFunc("/printer/objects/list", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, map[string]any{"objects": s.klipper.GetObjects()})
	})
	mux.HandleFunc("/printer/objects/query", func(w http.ResponseWriter, r *http.Request) {
		snap := s.klipper.GetStatusSnapshot()
		// Filter if query params specify specific objects
		if len(r.URL.Query()) > 0 {
			filtered := make(map[string]any)
			for k := range r.URL.Query() {
				if v, ok := snap[k]; ok {
					filtered[k] = v
				} else {
					filtered[k] = map[string]any{}
				}
			}
			snap = filtered
		}
		s.writeMoonraker(w, map[string]any{
			"eventtime": float64(time.Now().UnixNano()) / 1e9,
			"status":    snap,
		})
	})
	mux.HandleFunc("/printer/gcode/script", func(w http.ResponseWriter, r *http.Request) {
		script := r.URL.Query().Get("script")
		if script == "" && r.Body != nil {
			var body struct {
				Script string `json:"script"`
			}
			if json.NewDecoder(r.Body).Decode(&body) == nil {
				script = body.Script
			}
		}
		if err := s.RunUserGcode(script); err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeMoonraker(w, "ok")
	})
	mux.HandleFunc("/printer/gcode/help", func(w http.ResponseWriter, r *http.Request) {
		raw, err := s.klipper.Call("gcode/help", nil, 5*time.Second)
		if err != nil {
			s.writeMoonraker(w, map[string]any{})
			return
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		s.writeMoonraker(w, m)
	})
	mux.HandleFunc("/printer/print/start", func(w http.ResponseWriter, r *http.Request) {
		fn := r.URL.Query().Get("filename")
		var opt PrintOptions
		if fn == "" && r.Body != nil {
			var body struct {
				Filename    string      `json:"filename"`
				Slots       map[int]int `json:"slots"`       // optional: tool index -> ACE slot (0-based)
				Calibration string      `json:"calibration"` // optional: auto, skip or manual
				PauseAt     []int       `json:"pause_at"`    // optional: layers to pause before
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			fn = body.Filename
			opt.Slots, opt.Calibration, opt.PauseAt = body.Slots, body.Calibration, body.PauseAt
		}
		if err := s.startPrintFile(fn, opt); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeMoonraker(w, "ok")
	})
	mux.HandleFunc("/printer/print/pause", func(w http.ResponseWriter, r *http.Request) {
		if err := s.klipper.RunGcode("PAUSE"); err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeMoonraker(w, "ok")
	})
	mux.HandleFunc("/printer/print/resume", func(w http.ResponseWriter, r *http.Request) {
		if err := s.klipper.RunGcode("RESUME"); err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeMoonraker(w, "ok")
	})
	mux.HandleFunc("/printer/print/cancel", func(w http.ResponseWriter, r *http.Request) {
		if err := s.cancelPrint(); err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeMoonraker(w, "ok")
	})
	mux.HandleFunc("/printer/emergency_stop", func(w http.ResponseWriter, r *http.Request) {
		if err := s.emergencyStop(); err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.writeMoonraker(w, "ok")
	})
	mux.HandleFunc("/printer/restart", func(w http.ResponseWriter, r *http.Request) {
		if s.refuseDuringPrint(w, r) {
			return
		}
		s.restartMotion()
		s.writeMoonraker(w, "ok")
	})
	mux.HandleFunc("/printer/firmware_restart", func(w http.ResponseWriter, r *http.Request) {
		if s.refuseDuringPrint(w, r) {
			return
		}
		s.restartMotion()
		s.writeMoonraker(w, "ok")
	})

	// Machine endpoints
	mux.HandleFunc("/machine/system_info", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, s.buildSystemInfo())
	})
	mux.HandleFunc("/machine/proc_stats", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, s.buildProcStats())
	})
	mux.HandleFunc("/machine/reboot", func(w http.ResponseWriter, r *http.Request) {
		if s.refuseDuringPrint(w, r) {
			return
		}
		s.writeMoonraker(w, "ok")
		scheduleSystemCommand("reboot")
	})
	mux.HandleFunc("/machine/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if s.refuseDuringPrint(w, r) {
			return
		}
		s.writeMoonraker(w, "ok")
		scheduleSystemCommand("poweroff")
	})

	// OctoPrint compatibility endpoints (used by OrcaSlicer Test Connection & Octo/Klipper upload)
	// NOTE: OrcaSlicer's OctoPrint::validate_version_text() requires "text" to start with "OctoPrint".
	mux.HandleFunc("/api/version", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"api":    "0.1",
			"server": "1.9.0",
			"text":   "OctoPrint 1.9.0 (OpenS1 " + OpenS1Version + " - Kobra S1 Local)",
		})
	})
	mux.HandleFunc("/api/printer", func(w http.ResponseWriter, r *http.Request) {
		st := s.klipper.GetStatusSnapshot()
		ext, _ := st["extruder"].(map[string]any)
		bed, _ := st["heater_bed"].(map[string]any)
		ps, _ := st["print_stats"].(map[string]any)
		stateStr := toString(ps["state"])
		printing := stateStr == "printing"
		paused := stateStr == "paused"
		s.writeJSON(w, http.StatusOK, map[string]any{
			"temperature": map[string]any{
				"tool0": map[string]any{"actual": toFloat(ext["temperature"]), "target": toFloat(ext["target"])},
				"bed":   map[string]any{"actual": toFloat(bed["temperature"]), "target": toFloat(bed["target"])},
			},
			"state": map[string]any{
				"text": stateStr,
				"flags": map[string]any{
					"operational": s.klipper.IsConnected(),
					"printing":    printing,
					"paused":      paused,
					"ready":       s.klipper.IsConnected() && !printing && !paused,
					"error":       stateStr == "error",
				},
			},
		})
	})
	mux.HandleFunc("/api/files/local", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			s.handleUpload(w, r, true)
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"files": s.listGcodeFiles()})
	})
}

// removeStaleUploads deletes what an upload left behind when the printer was switched off in
// the middle of it.
// removeStaleUploads clears away what a power cut left half done: an upload, or the copy of a
// print file that was being prepared. Each can be as big as the print file, and no page shows them.
func removeStaleUploads(dir string) {
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		half := strings.HasSuffix(name, ".tmp") && (strings.HasPrefix(name, ".upload_") || strings.HasPrefix(name, ".prepare_") || strings.HasSuffix(name, ".gcode.tmp"))
		if half {
			log.Printf("[files] %s was left half done and is removed", path)
			_ = os.Remove(path)
		}
		return nil
	})
}
