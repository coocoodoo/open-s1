package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	canGoBack   bool // the program that is kept is another one than the running one
	restartFunc func()
	// working: an update or a way back is being installed. They share the files they prepare
	// in, so two at once could leave a previous program with a hole in it, which nobody notices
	// until it is needed.
	working atomic.Bool
	// busy says that a print or an upload is going on. A fresh program is not ended then.
	busy func() bool
}

var errUpdateRunning = errors.New("an update is already being installed. Wait for the printer to restart")

// begin lets one update in at a time. It stays taken after an update that went well: the program
// ends a moment later, and until then no other one may begin.
func (om *OTAManager) begin() bool { return om.working.CompareAndSwap(false, true) }
func (om *OTAManager) end()        { om.working.Store(false) }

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
	if now, err := os.Stat(binPath); err == nil {
		if prev, err := os.Stat(om.prevBinPath); err == nil {
			om.canGoBack = prev.Size() != now.Size() || fileSHA256(om.prevBinPath) != om.lastSHA256
		}
	}
	om.restartFunc = func() {
		if runtime.GOOS != "linux" {
			om.end() // nothing restarts here
			return
		}
		// Exit cleanly so OpenS1 watchdog immediately launches the new binary
		go func() {
			time.Sleep(600 * time.Millisecond)
			log.Printf("[ota] restarting opens1-daemon for Wi-Fi update...")
			flushSaves(3 * time.Second)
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

// writeSynced writes a file and waits until it is on the flash. A program or a start script that
// is only half there after a power cut keeps the printer from starting.
func writeSynced(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	serr := f.Sync()
	cerr := f.Close()
	for _, e := range []error{werr, serr, cerr} {
		if e != nil {
			_ = os.Remove(path)
			return e
		}
	}
	return os.Chmod(path, mode)
}

// copySynced copies a file piece by piece: the program is some 15 MB, and the printer has little
// memory to hold it twice.
func copySynced(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, werr := io.Copy(out, in)
	serr := out.Sync()
	cerr := out.Close()
	for _, e := range []error{werr, serr, cerr} {
		if e != nil {
			_ = os.Remove(dst)
			return e
		}
	}
	return os.Chmod(dst, mode)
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
	if err := om.stageBinary(data); err != nil {
		return "", err
	}
	_ = os.RemoveAll(om.keptScripts()) // the scripts stay as they are, so a way back changes none
	if err := om.commitBinary(gotSHA); err != nil {
		return "", err
	}
	return gotSHA, nil
}

// stageBinary puts the new program next to the running one and keeps the running one for the way
// back. Nothing the printer starts from is touched yet, so a failure here changes nothing.
func (om *OTAManager) stageBinary(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("the new program is empty")
	}
	if err := os.MkdirAll(om.baseDir, 0755); err != nil {
		return err
	}
	newPath := om.binPath + ".new"
	if err := writeSynced(newPath, data, 0755); err != nil {
		return fmt.Errorf("write staging binary: %w", err)
	}
	// Without the previous program a bad update cannot be undone, so the update does not go on
	// without it. It is replaced in one step: a copy that fails leaves the older one in place.
	if st, err := os.Stat(om.binPath); err == nil && st.Size() > 0 {
		tmp := om.prevBinPath + ".tmp"
		err := copySynced(om.binPath, tmp, 0755)
		if err == nil {
			err = os.Rename(tmp, om.prevBinPath)
		}
		if err != nil {
			_ = os.Remove(tmp)
			_ = os.Remove(newPath)
			return fmt.Errorf("cannot keep the previous program for the way back: %w", err)
		}
		_ = writeFileAtomic(om.prevBinPath+".version", []byte(OpenS1Version+"\n"))
		om.mu.Lock()
		om.canGoBack = true
		om.mu.Unlock()
	}
	return nil
}

// previous is the version the printer can go back to. ok is false when there is none; the name is
// empty when it was installed before 1.4.0, which did not write it down.
func (om *OTAManager) previous() (version string, ok bool) {
	om.mu.RLock()
	ok = om.canGoBack
	om.mu.RUnlock()
	if !ok || !fileExists(om.prevBinPath) {
		return "", false
	}
	b, _ := os.ReadFile(om.prevBinPath + ".version")
	return strings.TrimSpace(string(b)), true
}

// scriptPlaces says where the scripts of a bundle live.
func (om *OTAManager) scriptPlaces() map[string][]string {
	places := map[string][]string{
		"start_opens1.sh":  {"/userdata/app/gk/start.sh"},
		"watchdog.sh":      {filepath.Join(om.baseDir, "watchdog.sh")},
		"restore_stock.sh": {filepath.Join(om.baseDir, "restore_stock.sh")},
		"hosts.sinkhole":   {filepath.Join(om.baseDir, "hosts.sinkhole")},
		"version":          {filepath.Join(om.baseDir, "version")},
	}
	if runtime.GOOS != "linux" { // tests keep everything in one folder
		places["start_opens1.sh"] = []string{filepath.Join(om.baseDir, "start_opens1.sh")}
	} else {
		places["watchdog.sh"] = append(places["watchdog.sh"], "/userdata/app/gk/appCheck.sh") // a copy the printer starts
	}
	return places
}

func scriptMode(name string) os.FileMode {
	if strings.HasSuffix(name, ".sh") {
		return 0755
	}
	return 0644
}

// keptScripts holds the scripts that belong to the previous program.
func (om *OTAManager) keptScripts() string { return filepath.Join(om.baseDir, "prev") }

func (om *OTAManager) keepScripts() error {
	if err := os.MkdirAll(om.keptScripts(), 0755); err != nil {
		return err
	}
	for name, places := range om.scriptPlaces() {
		kept := filepath.Join(om.keptScripts(), name)
		b, err := os.ReadFile(places[0])
		if err != nil {
			_ = os.Remove(kept)
			continue
		}
		if err := writeFileAtomic(kept, b); err != nil {
			return err
		}
	}
	return nil
}

// restoreScripts puts the scripts of the previous program back. One that is damaged is left out:
// the printer starts through them.
func (om *OTAManager) restoreScripts() {
	for name, places := range om.scriptPlaces() {
		b, err := os.ReadFile(filepath.Join(om.keptScripts(), name))
		if err != nil || checkBundleFile(name, b) != nil {
			continue
		}
		for _, dest := range places {
			if cur, err := os.ReadFile(dest); err == nil && bytes.Equal(cur, b) {
				continue
			}
			tmp := dest + ".tmp"
			if err := writeSynced(tmp, b, scriptMode(name)); err == nil {
				err = os.Rename(tmp, dest)
				if err == nil {
					log.Printf("[ota] %s is the previous one again", name)
				}
			}
		}
	}
}

// cleanLeftovers takes away what an update that was cut short left behind.
func (om *OTAManager) cleanLeftovers() {
	for _, f := range []string{om.binPath + ".new", om.binPath + ".rollback", om.prevBinPath + ".tmp"} {
		_ = os.Remove(f)
	}
}

// commitBinary makes the staged program the one that starts next.
func (om *OTAManager) commitBinary(sha string) error {
	newPath := om.binPath + ".new"
	// The mark lets the watchdog script put the previous program back if this one keeps ending.
	if err := writeSynced(filepath.Join(om.baseDir, ".ota_pending"), []byte(sha+"\n"), 0644); err != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("cannot mark the update: %w", err)
	}
	if err := os.Rename(newPath, om.binPath); err != nil {
		_ = os.Remove(newPath)
		_ = os.Remove(filepath.Join(om.baseDir, ".ota_pending"))
		return fmt.Errorf("atomic swap failed: %w", err)
	}
	om.mu.Lock()
	om.lastSHA256 = sha
	om.lastUpdate = time.Now().Format(time.RFC3339)
	om.lastStatus = "updated_binary"
	om.mu.Unlock()
	return nil
}

// checkBundleFile refuses a start script that cannot be one. The printer starts through these
// scripts, and one that is empty or cut off leaves it dark until it is flashed from a USB stick.
func checkBundleFile(name string, content []byte) error {
	switch name {
	case "start_opens1.sh", "watchdog.sh", "restore_stock.sh":
		if !bytes.HasPrefix(content, []byte("#!/bin/sh\n")) {
			return fmt.Errorf("%s is not a shell script", name)
		}
		if !bytes.HasSuffix(content, []byte("\n")) {
			return fmt.Errorf("%s is cut off", name)
		}
		must := map[string]string{"start_opens1.sh": "watchdog.sh", "watchdog.sh": "opens1-daemon", "restore_stock.sh": "stock_backup"}[name]
		if !bytes.Contains(content, []byte(must)) {
			return fmt.Errorf("%s does not do its work: it never names %s", name, must)
		}
	case "version":
		if v := strings.TrimSpace(string(content)); v == "" || len(v) > 64 || strings.ContainsAny(v, "\n\x00") {
			return fmt.Errorf("the version in the bundle is not a version")
		}
	}
	return nil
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
	places := om.scriptPlaces()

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
		isBin := base == "opens1-daemon"
		if _, ok := places[base]; !ok && !isBin {
			continue
		}
		content, err := io.ReadAll(io.LimitReader(tr, 64*1024*1024))
		if err != nil {
			return nil, "", fmt.Errorf("read %s failed: %w", base, err)
		}
		if isBin {
			if !skipELFCheck {
				if err := isValidARMELF(content); err != nil {
					return nil, "", fmt.Errorf("opens1-daemon validation failed: %w", err)
				}
			}
		} else {
			// Normalize CRLF -> LF on shell/text files for safety
			content = bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
			if err := checkBundleFile(base, content); err != nil {
				return nil, "", err
			}
		}
		staged[base] = content
	}

	if len(staged) == 0 {
		return nil, "", fmt.Errorf("bundle contained no recognized OpenS1 update files")
	}

	// Everything is written next to its place first. Only when all of it is on the flash do the
	// files change places, the program last: a bundle that fails half way leaves the printer as
	// it was.
	type swap struct{ tmp, dest string }
	var swaps []swap
	undo := func() {
		for _, sw := range swaps {
			_ = os.Remove(sw.tmp)
		}
		_ = os.Remove(om.binPath + ".new")
	}
	names := make([]string, 0, len(staged))
	for name := range staged {
		names = append(names, name)
	}
	sort.Strings(names)
	updated := []string{}
	for _, name := range names {
		content := staged[name]
		updated = append(updated, name)
		for _, dest := range places[name] { // none for the program itself
			// A script that is already there as it should be is left alone.
			if cur, err := os.ReadFile(dest); err == nil && bytes.Equal(cur, content) {
				continue
			}
			_ = os.MkdirAll(filepath.Dir(dest), 0755)
			tmp := dest + ".tmp"
			if err := writeSynced(tmp, content, scriptMode(name)); err != nil {
				undo()
				return nil, "", fmt.Errorf("write %s failed: %w", dest, err)
			}
			swaps = append(swaps, swap{tmp, dest})
		}
	}
	bin, hasBin := staged["opens1-daemon"]
	binSHA := ""
	if hasBin {
		if err := om.stageBinary(bin); err != nil {
			undo()
			return nil, "", err
		}
		binSum := sha256.Sum256(bin)
		binSHA = hex.EncodeToString(binSum[:])
	}
	if err := om.keepScripts(); err != nil {
		undo()
		return nil, "", fmt.Errorf("cannot keep the previous scripts for the way back: %w", err)
	}
	for i, sw := range swaps {
		if err := os.Rename(sw.tmp, sw.dest); err != nil {
			swaps = swaps[i:]
			undo()
			return nil, "", fmt.Errorf("swap %s failed: %w", sw.dest, err)
		}
	}
	if hasBin {
		if err := om.commitBinary(binSHA); err != nil {
			return nil, "", err
		}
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
	if err := isValidARMELF(prev); err != nil {
		return fmt.Errorf("the previous program is damaged and was not put back: %w", err)
	}
	tmp := om.binPath + ".rollback"
	if err := writeSynced(tmp, prev, 0755); err != nil {
		return err
	}
	if err := os.Rename(tmp, om.binPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	om.restoreScripts()
	_ = os.Remove(filepath.Join(om.baseDir, ".ota_pending"))
	om.mu.Lock()
	om.canGoBack = false // the one that is kept is the one that runs now
	om.lastStatus = "rolled_back"
	om.lastUpdate = time.Now().Format(time.RFC3339)
	om.mu.Unlock()
	return nil
}

// How a program that was just installed is judged.
var (
	bootCheckAfter = 15 * time.Second
	bootCheckGap   = 5 * time.Second
	bootCheckTries = 12
)

// MarkBootHealthy decides whether a program that was just installed stays. Before 1.1.13 the mark
// of a fresh update was taken away after 15 seconds whatever the program did. One that ran but did
// not answer on the network stayed for good, and with it went the only way to install another
// one without a USB stick. Now it has to pass healthy. If it does not within a good minute it
// ends itself; the watchdog script counts that, and puts the previous program back when the
// count is three. The restart that installed the update is the first of the three, so the new
// program gets two tries.
func (om *OTAManager) MarkBootHealthy(healthy func() error) {
	go om.confirmBoot(healthy, bootCheckAfter, bootCheckGap, bootCheckTries, func() {
		flushSaves(time.Second)
		os.Exit(4)
	})
}

func (om *OTAManager) confirmBoot(healthy func() error, first, gap time.Duration, tries int, giveUp func()) {
	time.Sleep(first)
	pending := filepath.Join(om.baseDir, ".ota_pending")
	crashes := filepath.Join(om.baseDir, ".crash_count")
	if !fileExists(pending) {
		_ = os.Remove(crashes)
		return
	}
	var err error
	for i := 0; i < tries; i++ {
		if i > 0 {
			time.Sleep(gap)
		}
		if err = nil; healthy != nil {
			err = healthy()
		}
		if err == nil {
			_ = os.Remove(pending)
			_ = os.Remove(crashes)
			log.Printf("[ota] the update runs well")
			return
		}
	}
	if !fileExists(om.prevBinPath) {
		log.Printf("[ota] the new program does not run well (%v), and there is no previous one to go back to", err)
		_ = os.Remove(pending)
		_ = os.Remove(crashes)
		return
	}
	// Ending in the middle of a print that was started in this first minute, or of an upload,
	// would break that off. The verdict waits for it, and a program that recovers stays.
	for om.busy != nil && om.busy() {
		time.Sleep(gap)
		if healthy == nil || healthy() == nil {
			_ = os.Remove(pending)
			_ = os.Remove(crashes)
			log.Printf("[ota] the update runs well after all")
			return
		}
	}
	log.Printf("[ota] the new program does not run well (%v). It ends; if the next start fails too the previous one comes back", err)
	giveUp()
}

// listenPatiently opens a web address. Right after a restart the address can still be held for a
// moment; giving up at once left the program running with no web page until the next restart.
func listenPatiently(addr string, tries int, gap time.Duration) (net.Listener, error) {
	var ln net.Listener
	var err error
	for i := 0; i < tries; i++ {
		if i > 0 {
			time.Sleep(gap)
		}
		if ln, err = net.Listen("tcp", addr); err == nil {
			return ln, nil
		}
		log.Printf("[opens1] cannot listen on %s yet: %v", addr, err)
	}
	return nil, err
}

// loopbackURL is the printer's own way to a web address it listens on.
func loopbackURL(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// webFront is the web page as the program itself sees it.
type webFront struct {
	open    atomic.Bool // the web address is open
	mu      sync.Mutex
	handler http.Handler
}

func (f *webFront) setHandler(h http.Handler) {
	f.mu.Lock()
	f.handler = h
	f.mu.Unlock()
}

// answers asks the page behind the web address directly, without the network.
func (f *webFront) answers(path string, timeout time.Duration) error {
	f.mu.Lock()
	h := f.handler
	f.mu.Unlock()
	if !f.open.Load() || h == nil {
		return fmt.Errorf("the web address is not open")
	}
	done := make(chan int, 1)
	go func() {
		rec := &statusOnly{code: http.StatusOK}
		req, err := http.NewRequest(http.MethodGet, path, nil)
		if err != nil {
			done <- 0
			return
		}
		h.ServeHTTP(rec, req)
		done <- rec.code
	}()
	select {
	case code := <-done:
		if code != http.StatusOK {
			return fmt.Errorf("the web page answers with %d", code)
		}
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("the web page does not answer")
	}
}

// statusOnly takes an answer and keeps what kind it was.
type statusOnly struct {
	code   int
	header http.Header
}

func (r *statusOnly) Header() http.Header {
	if r.header == nil {
		r.header = http.Header{}
	}
	return r.header
}
func (r *statusOnly) Write(b []byte) (int, error) { return len(b), nil }
func (r *statusOnly) WriteHeader(code int)        { r.code = code }

var selfCheckTimeout = 5 * time.Second

// selfCheck is what a freshly installed program has to pass: it answers on its own web address,
// which is the way the next update comes in, and the screen is not stuck.
func (s *OpenS1Server) selfCheck(httpAddr string) error {
	if base := loopbackURL(httpAddr); base != "" {
		c := http.Client{Timeout: selfCheckTimeout, Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := c.Get(base + "/opens1/ota/status")
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("the web page answers with %d", resp.StatusCode)
			}
		} else if ferr := s.web.answers("/opens1/ota/status", selfCheckTimeout); ferr != nil {
			// A printer without a network way to itself is no reason to take a good update back:
			// then it counts that the address is open and the page behind it answers.
			return fmt.Errorf("%v (%v)", ferr, err)
		}
	}
	if a := s.touch.Load(); a != nil {
		if h := a.health.snapshot(); h.BusyMs >= ms(stallAfter) {
			return fmt.Errorf("the screen is stuck in %s", h.Doing)
		}
	}
	return nil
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
		prevVersion, _ := s.ota.previous()
		s.ota.mu.RLock()
		res := map[string]any{
			"version":          OpenS1Version,
			"build_id":         BuildID,
			"wifi_ota_enabled": true,
			"binary_sha256":    s.ota.lastSHA256,
			"has_prev_binary":  s.ota.canGoBack,
			"prev_version":     prevVersion,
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
		s.ioBusy.Add(1)
		defer s.ioBusy.Add(-1)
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
		if !s.ota.begin() {
			s.writeError(w, http.StatusConflict, errUpdateRunning.Error())
			return
		}
		sha, err := s.ota.applyBinary(data, expectedSHA, false)
		if err != nil {
			s.ota.end()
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
		s.ioBusy.Add(1)
		defer s.ioBusy.Add(-1)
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
		if !s.ota.begin() {
			s.writeError(w, http.StatusConflict, errUpdateRunning.Error())
			return
		}
		files, sha, err := s.ota.applyBundle(data, expectedSHA, false)
		if err != nil {
			s.ota.end()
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
		if err := s.goBack(); err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, errUpdateRunning) {
				code = http.StatusConflict
			}
			s.writeError(w, code, err.Error())
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"message": "Rolled back to previous OpenS1 binary. Restarting daemon...",
		})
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
		case "faults": // stuck screens and faults in jobs; this one survives a power cut
			logPath = filepath.Join(s.dataDir, freezeFile)
		case "engine": // the open engine's own log
			logPath = openEngineLog
		case "engine-err": // what the open engine said when it fell over
			logPath = openEngineErr
		case "engine-reset": // the last restart of the chips on the way back to the stock engine
			logPath = chipResetLog
		case "flow": // the last flow test of the open engine: the extruder and every reading of the gauge
			logPath = "/tmp/open-s1-flow.csv"
		}
		size := int64(32768) // the last part only: the whole log can be megabytes
		if n, err := strconv.ParseInt(r.URL.Query().Get("bytes"), 10, 64); err == nil && n > 0 {
			size = min(n, 1<<20)
		}
		b, err := readTail(logPath, size)
		if err != nil {
			s.writeJSON(w, http.StatusOK, map[string]any{"name": which, "path": logPath, "content": "(log not available yet)"})
			return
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
