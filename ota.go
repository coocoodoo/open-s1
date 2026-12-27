package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// BuildID can be overridden at compile time with -ldflags "-X main.BuildID=..."
var BuildID = "dev"

type OTAManager struct {
	mu          sync.RWMutex
	baseDir     string
	binPath     string
	prevBinPath string
	lastUpdate  string
	lastStatus  string
	lastSHA256  string
	restartFunc func()
}

func NewOTAManager(baseDir string) *OTAManager {
	if baseDir == "" {
		baseDir = "/userdata/opens1"
	}
	binPath := filepath.Join(baseDir, "opens1-daemon")
	om := &OTAManager{
		baseDir:     baseDir,
		binPath:     binPath,
		prevBinPath: binPath + ".prev",
		lastStatus:  "ready",
	}
	om.lastSHA256 = fileSHA256(binPath)
	om.restartFunc = func() {
		if runtime.GOOS != "linux" {
			return
		}
		// Exit cleanly so OpenS1 watchdog immediately launches the new binary
		go func() {
			time.Sleep(600 * time.Millisecond)
			log.Printf("[ota] restarting opens1-daemon for Wi-Fi update...")
			os.Exit(0)
		}()
	}
	return om
}

func fileSHA256(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (om *OTAManager) checkToken(r *http.Request) bool {
	tokBytes, err := os.ReadFile(filepath.Join(om.baseDir, "ota.token"))
	if err != nil {
		return true // Open on local LAN unless user explicitly creates ota.token
	}
	expected := strings.TrimSpace(string(tokBytes))
	if expected == "" {
		return true
	}
	got := strings.TrimSpace(r.Header.Get("X-OpenS1-Token"))
	if got == "" {
		got = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	return got == expected
}

func isValidARMELF(data []byte) error {
	if len(data) < 52 {
		return fmt.Errorf("binary too small (%d bytes)", len(data))
	}
	// ELF magic 0x7f 'E' 'L' 'F', class=1 (ELF32), data=1 (LE), machine=0x28 (ARM)
	if !bytes.Equal(data[0:4], []byte{0x7f, 'E', 'L', 'F'}) {
		return fmt.Errorf("not an ELF executable")
	}
	if data[4] != 1 || data[5] != 1 {
		return fmt.Errorf("expected 32-bit little-endian ELF (got class=%d data=%d)", data[4], data[5])
	}
	machine := uint16(data[18]) | uint16(data[19])<<8
	if machine != 40 { // EM_ARM = 40
		return fmt.Errorf("expected ARM ELF (EM_ARM=40), got machine=%d", machine)
	}
	return nil
}

func (om *OTAManager) applyBinary(data []byte, expectedSHA string, skipELFCheck bool) (string, error) {
	sum := sha256.Sum256(data)
	gotSHA := hex.EncodeToString(sum[:])
	if expectedSHA != "" && !strings.EqualFold(strings.TrimSpace(expectedSHA), gotSHA) {
		return "", fmt.Errorf("SHA-256 mismatch: expected %s, got %s", expectedSHA, gotSHA)
	}
	if !skipELFCheck {
		if err := isValidARMELF(data); err != nil {
			return "", err
		}
	}

	if err := os.MkdirAll(om.baseDir, 0755); err != nil {
		return "", err
	}

	newPath := om.binPath + ".new"
	if err := os.WriteFile(newPath, data, 0755); err != nil {
		return "", fmt.Errorf("write staging binary: %w", err)
	}
	_ = os.Chmod(newPath, 0755)

	// Backup current running binary for automatic/manual rollback
	if cur, err := os.ReadFile(om.binPath); err == nil && len(cur) > 0 {
		_ = os.WriteFile(om.prevBinPath, cur, 0755)
	}

	// Mark pending boot flag so watchdog auto-rolls back if new binary crashes rapidly
	_ = os.WriteFile(filepath.Join(om.baseDir, ".ota_pending"), []byte(gotSHA+"\n"), 0644)

	if err := os.Rename(newPath, om.binPath); err != nil {
		_ = os.Remove(newPath)
		return "", fmt.Errorf("atomic swap failed: %w", err)
	}

	om.mu.Lock()
	om.lastSHA256 = gotSHA
	om.lastUpdate = time.Now().Format(time.RFC3339)
	om.lastStatus = "updated_binary"
	om.mu.Unlock()
	return gotSHA, nil
}

// applyBundle extracts a .tar.gz OTA bundle updating binary & scripts atomically
func (om *OTAManager) applyBundle(data []byte, expectedSHA string, skipELFCheck bool) ([]string, string, error) {
	sum := sha256.Sum256(data)
	gotSHA := hex.EncodeToString(sum[:])
	if expectedSHA != "" && !strings.EqualFold(strings.TrimSpace(expectedSHA), gotSHA) {
		return nil, "", fmt.Errorf("bundle SHA-256 mismatch: expected %s, got %s", expectedSHA, gotSHA)
	}

	gzr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("invalid gzip bundle: %w", err)
	}
	defer gzr.Close()

	tr := tar.NewReader(gzr)
	allowedFiles := map[string]struct {
		dest  string
		mode  os.FileMode
		isBin bool
	}{
		"opens1-daemon":    {dest: om.binPath, mode: 0755, isBin: true},
		"start_opens1.sh":  {dest: "/userdata/app/gk/start.sh", mode: 0755},
		"watchdog.sh":      {dest: filepath.Join(om.baseDir, "watchdog.sh"), mode: 0755},
		"restore_stock.sh": {dest: filepath.Join(om.baseDir, "restore_stock.sh"), mode: 0755},
		"hosts.sinkhole":   {dest: filepath.Join(om.baseDir, "hosts.sinkhole"), mode: 0644},
		"version":          {dest: filepath.Join(om.baseDir, "version"), mode: 0644},
	}

	// Read all entries into memory first so a corrupt tar never leaves partial state
	staged := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, "", fmt.Errorf("tar read error: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		base := filepath.Base(hdr.Name)
		if _, ok := allowedFiles[base]; !ok {
			continue
		}
		content, err := io.ReadAll(io.LimitReader(tr, 64*1024*1024))
		if err != nil {
			return nil, "", fmt.Errorf("read %s failed: %w", base, err)
		}
		if allowedFiles[base].isBin && !skipELFCheck {
			if err := isValidARMELF(content); err != nil {
				return nil, "", fmt.Errorf("opens1-daemon validation failed: %w", err)
			}
		}
		staged[base] = content
	}

	if len(staged) == 0 {
		return nil, "", fmt.Errorf("bundle contained no recognized OpenS1 update files")
	}

	updated := []string{}
	for name, content := range staged {
		spec := allowedFiles[name]
		if spec.isBin {
			if _, err := om.applyBinary(content, "", skipELFCheck); err != nil {
				return nil, "", err
			}
			updated = append(updated, name)
			continue
		}
		dest := spec.dest
		// When running tests outside Linux, keep scripts inside baseDir
		if runtime.GOOS != "linux" && strings.HasPrefix(dest, "/userdata/") {
			dest = filepath.Join(om.baseDir, name)
		}
		_ = os.MkdirAll(filepath.Dir(dest), 0755)
		// Normalize CRLF -> LF on shell/text files for safety
		content = bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
		tmp := dest + ".tmp"
		if err := os.WriteFile(tmp, content, spec.mode); err != nil {
			return nil, "", fmt.Errorf("write %s failed: %w", dest, err)
		}
		_ = os.Chmod(tmp, spec.mode)
		if err := os.Rename(tmp, dest); err != nil {
			return nil, "", fmt.Errorf("swap %s failed: %w", dest, err)
		}
		// Keep appCheck.sh synced if watchdog.sh updated
		if name == "watchdog.sh" && runtime.GOOS == "linux" {
			_ = os.WriteFile("/userdata/app/gk/appCheck.sh", content, 0755)
		}
		updated = append(updated, name)
	}

	om.mu.Lock()
	om.lastUpdate = time.Now().Format(time.RFC3339)
	om.lastStatus = "updated_bundle"
	om.mu.Unlock()
	return updated, gotSHA, nil
}

func (om *OTAManager) RollbackBinary() error {
	prev, err := os.ReadFile(om.prevBinPath)
	if err != nil || len(prev) == 0 {
		return fmt.Errorf("no previous OpenS1 binary available for rollback")
	}
	tmp := om.binPath + ".rollback"
	if err := os.WriteFile(tmp, prev, 0755); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0755)
	if err := os.Rename(tmp, om.binPath); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(om.baseDir, ".ota_pending"))
	om.mu.Lock()
	om.lastStatus = "rolled_back"
	om.lastUpdate = time.Now().Format(time.RFC3339)
	om.mu.Unlock()
	return nil
}

func (om *OTAManager) MarkBootHealthy() {
	// Once daemon runs stably for 15s, clear .ota_pending so watchdog knows update succeeded
	go func() {
		time.Sleep(15 * time.Second)
		_ = os.Remove(filepath.Join(om.baseDir, ".ota_pending"))
		_ = os.Remove(filepath.Join(om.baseDir, ".crash_count"))
	}()
}

func readUploadPayload(r *http.Request) ([]byte, string, error) {
	expectedSHA := r.Header.Get("X-OpenS1-SHA256")
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "multipart/form-data") {
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			return nil, "", err
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			return nil, "", fmt.Errorf("missing 'file' form field")
		}
		defer file.Close()
		if s := r.FormValue("sha256"); s != "" && expectedSHA == "" {
			expectedSHA = s
		}
		data, err := io.ReadAll(io.LimitReader(file, 64<<20))
		return data, expectedSHA, err
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	return data, expectedSHA, err
}

func (s *OpenS1Server) registerOTARoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/ota/status", func(w http.ResponseWriter, r *http.Request) {
		s.ota.mu.RLock()
		res := map[string]any{
			"version":          OpenS1Version,
			"build_id":         BuildID,
			"wifi_ota_enabled": true,
			"binary_sha256":    s.ota.lastSHA256,
			"has_prev_binary":  fileExists(s.ota.prevBinPath),
			"ota_pending":      fileExists(filepath.Join(s.ota.baseDir, ".ota_pending")),
			"last_update":      s.ota.lastUpdate,
			"last_status":      s.ota.lastStatus,
			"uptime_seconds":   int(time.Since(s.startedAt).Seconds()),
			"token_protected":  fileExists(filepath.Join(s.ota.baseDir, "ota.token")),
		}
		s.ota.mu.RUnlock()
		s.writeJSON(w, http.StatusOK, res)
	})

	mux.HandleFunc("/opens1/ota/binary", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if s.refuseDuringPrint(w, r) {
			return
		}
		if !s.ota.checkToken(r) {
			s.writeError(w, http.StatusUnauthorized, "invalid X-OpenS1-Token")
			return
		}
		data, expectedSHA, err := readUploadPayload(r)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		sha, err := s.ota.applyBinary(data, expectedSHA, false)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		log.Printf("[ota] Wi-Fi binary update staged (sha256=%s, %d bytes)", sha[:12], len(data))
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"sha256":  sha,
			"bytes":   len(data),
			"message": "Binary verified & installed. Restarting OpenS1 daemon over Wi-Fi...",
		})
		s.ota.restartFunc()
	})

	mux.HandleFunc("/opens1/ota/bundle", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if s.refuseDuringPrint(w, r) {
			return
		}
		if !s.ota.checkToken(r) {
			s.writeError(w, http.StatusUnauthorized, "invalid X-OpenS1-Token")
			return
		}
		data, expectedSHA, err := readUploadPayload(r)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		files, sha, err := s.ota.applyBundle(data, expectedSHA, false)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		log.Printf("[ota] Wi-Fi bundle update applied (%v, sha256=%s)", files, sha[:12])
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"files":   files,
			"sha256":  sha,
			"message": "Wi-Fi bundle verified & installed. Restarting OpenS1 daemon...",
		})
		s.ota.restartFunc()
	})

	mux.HandleFunc("/opens1/ota/rollback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if s.refuseDuringPrint(w, r) {
			return
		}
		if !s.ota.checkToken(r) {
			s.writeError(w, http.StatusUnauthorized, "invalid X-OpenS1-Token")
			return
		}
		if err := s.ota.RollbackBinary(); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"message": "Rolled back to previous OpenS1 binary. Restarting daemon...",
		})
		s.ota.restartFunc()
	})

	// Live remote diagnostic logs over local Wi-Fi (super handy for iterative feature dev!)
	mux.HandleFunc("/opens1/logs", func(w http.ResponseWriter, r *http.Request) {
		which := r.URL.Query().Get("name")
		logPath := "/tmp/opens1.log"
		switch which {
		case "gklib":
			logPath = "/tmp/gklib.log"
		case "wifi":
			logPath = "/tmp/wpa.log"
		case "usb":
			logPath = "/tmp/usb_init.log"
		}
		b, err := os.ReadFile(logPath)
		if err != nil {
			s.writeJSON(w, http.StatusOK, map[string]any{"name": which, "path": logPath, "content": "(log not available yet)"})
			return
		}
		// Return last 32KB
		if len(b) > 32768 {
			b = b[len(b)-32768:]
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"name": which, "path": logPath, "content": string(b)})
	})

	// Allow reading/updating optional LAN OTA token
	mux.HandleFunc("/opens1/ota/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if !s.ota.checkToken(r) {
			s.writeError(w, http.StatusUnauthorized, "invalid current token")
			return
		}
		var body struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		tokPath := filepath.Join(s.ota.baseDir, "ota.token")
		if strings.TrimSpace(body.Token) == "" {
			_ = os.Remove(tokPath)
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token_protected": false})
			return
		}
		_ = os.MkdirAll(s.ota.baseDir, 0755)
		_ = os.WriteFile(tokPath, []byte(strings.TrimSpace(body.Token)+"\n"), 0600)
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token_protected": true})
	})
}
