package main

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "golang.org/x/crypto/x509roots/fallback" // the printer has no web certificates of its own

	"opens1/updatefile"
)

// New versions from the release page on GitHub. Nothing is asked for until the user switches it
// on, and nothing about the printer is told: it fetches two files that are there for everybody.
//
// What is installed is the finished program. The printer cannot build it from the source: that
// takes 200 MB of memory, and the printer has 213 MB, most of which the motion system needs.

const releasesURL = "https://github.com/coocoodoo/open-s1/releases"

const (
	updatesOff  = "off"  // only when somebody asks
	updatesTell = "tell" // look every day and say so
	updatesAuto = "auto" // and install it when nobody uses the printer
)

func updateMode(s string) string {
	if s == updatesTell || s == updatesAuto {
		return s
	}
	return updatesOff
}

const (
	updateEvery = 24 * time.Hour
	updateRetry = time.Hour // after a check that did not work
	updateFirst = 5 * time.Minute
	updateQuiet = 30 * time.Minute // nobody has used the printer for this long
)

//go:embed CHANGELOG.md
var changelogText string

// updateState survives a restart.
type updateState struct {
	Checked int64             `json:"checked"` // when the last check worked
	Sealed  json.RawMessage   `json:"sealed,omitempty"`
	Told    string            `json:"told,omitempty"` // the version the user was told about
	Skip    map[string]string `json:"skip,omitempty"` // versions that are not installed by themselves, and why
	Trial   *updateTrial      `json:"trial,omitempty"`
}

// updateTrial is an update that was installed, or a way back, and what ran before it.
type updateTrial struct {
	From      string `json:"from"`
	FromBuild string `json:"from_build"`
	To        string `json:"to"`
	Back      bool   `json:"back,omitempty"`
}

type updateService struct {
	srv  *OpenS1Server
	path string
	base string
	pub  ed25519.PublicKey
	http *http.Client

	lastUse atomic.Pointer[time.Time] // somebody touched the screen or changed something

	mu          sync.Mutex
	st          updateState
	release     *updatefile.Release // the newest one that is known
	doing       string              // "Looking for a new version", "Downloading", "Installing"; empty when idle
	got, all    int64
	failed      string // why the last thing did not work
	nextTry     time.Time
	quiet       time.Time // since when nothing goes on
	nextInstall time.Time // one that did not work is not tried again at once
}

func newUpdateService(s *OpenS1Server, dir string) *updateService {
	u := &updateService{srv: s, path: filepath.Join(dir, "updates.json"), base: releasesURL, http: updateClient(nil, time.Now), quiet: time.Now()}
	u.pub, _ = updatefile.PublicKey()
	_ = loadSaved(u.path, &u.st)
	if u.st.Skip == nil {
		u.st.Skip = map[string]string{}
	}
	if len(u.st.Sealed) > 0 {
		if r, err := updatefile.Open(u.st.Sealed, u.pub); err == nil {
			u.release = &r
		}
	}
	return u
}

func (u *updateService) saveLocked() {
	if b, err := json.MarshalIndent(u.st, "", "  "); err == nil {
		if err := writeFileAtomic(u.path, b); err != nil {
			log.Printf("[update] the state could not be saved: %v", err)
		}
	}
}

// used notes that somebody is at the printer.
func (u *updateService) used() {
	if u != nil {
		now := time.Now()
		u.lastUse.Store(&now)
	}
}

// buildDay is when this program was built. BuildID begins with it.
func buildDay() time.Time {
	if len(BuildID) >= 8 {
		if t, err := time.Parse("20060102", BuildID[:8]); err == nil {
			return t
		}
	}
	return time.Time{}
}

// updateClient talks to GitHub only, and only encrypted.
func updateClient(roots *x509.CertPool, now func() time.Time) *http.Client {
	conf := func(host string) *tls.Config {
		if !now().Before(buildDay()) {
			return &tls.Config{ServerName: host, RootCAs: roots}
		}
		// The printer's clock starts in 1970 until the web page has told it the time. Every
		// certificate would be refused as one from the future. Who the other side is, is still
		// checked; only for how long its certificate has been good cannot be said. What it
		// sends has a signature of its own.
		return &tls.Config{ServerName: host, InsecureSkipVerify: true, VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			leaf, mid := cs.PeerCertificates[0], x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				mid.AddCert(c)
			}
			_, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Roots: roots, Intermediates: mid, CurrentTime: leaf.NotBefore.Add(time.Hour)})
			return err
		}}
	}
	return &http.Client{
		Timeout: 10 * time.Minute,
		Transport: &http.Transport{DisableKeepAlives: true, ResponseHeaderTimeout: 30 * time.Second, DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			return (&tls.Dialer{Config: conf(host)}).DialContext(ctx, network, addr)
		}},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 5 || !fromGitHub(r.URL) {
				return fmt.Errorf("the release page leads to %s", r.URL.Host)
			}
			return nil
		},
	}
}

func fromGitHub(u *url.URL) bool {
	h := u.Hostname()
	return u.Scheme == "https" && (h == "github.com" || strings.HasSuffix(h, ".githubusercontent.com"))
}

var errNoUpdateFile = errors.New("the newest release has no update for printers that update themselves")

// fetch reads a file of at most limit bytes. progress may be nil.
func (u *updateService) fetch(ctx context.Context, where string, limit int64, progress func(int64)) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, where, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Open-S1")
	res, err := u.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the long address
		}
		return nil, fmt.Errorf("GitHub cannot be reached: %w", err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return nil, errNoUpdateFile
	case res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub answered %d", res.StatusCode)
	}
	var out []byte
	buf := make([]byte, 64<<10)
	for {
		n, err := res.Body.Read(buf)
		out = append(out, buf[:n]...)
		if int64(len(out)) > limit {
			return nil, errors.New("the file is larger than it should be")
		}
		if progress != nil {
			progress(int64(len(out)))
		}
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("the download broke off: %w", err)
		}
	}
}

var errUpdateBusy = errors.New("this is being done already")

func (u *updateService) start(what string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.doing != "" {
		return false
	}
	u.doing, u.failed, u.got, u.all = what, "", 0, 0
	return true
}

func (u *updateService) stop(err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.doing = ""
	if err != nil {
		u.failed = capital(err.Error())
		log.Printf("[update] %v", err)
	}
}

// check looks for a new version.
func (u *updateService) check(ctx context.Context) (err error) {
	if !u.start("Looking for a new version") {
		return errUpdateBusy
	}
	defer func() { u.stop(err) }()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	data, err := u.fetch(ctx, u.base+"/latest/download/"+updatefile.Name, 1<<20, nil)
	if err != nil {
		return err
	}
	r, err := updatefile.Open(data, u.pub)
	if err != nil {
		return err
	}
	u.mu.Lock()
	u.release, u.st.Sealed, u.st.Checked = &r, data, time.Now().Unix()
	u.saveLocked()
	u.mu.Unlock()
	return nil
}

// offered is the version that could be installed, or nil.
func (u *updateService) offered() *updatefile.Release {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.release == nil || !updatefile.Newer(u.release.Version, OpenS1Version) {
		return nil
	}
	return u.release
}

// install downloads the offered version, checks it and starts it. Until the last step nothing on
// the printer has changed. What a new program has to show before it stays is in ota.go.
func (u *updateService) install(ctx context.Context) (err error) {
	r := u.offered()
	if r == nil {
		return errors.New("there is no newer version")
	}
	if !u.start("Downloading") {
		return errUpdateBusy
	}
	defer func() { u.stop(err) }()
	if why := u.srv.printAtRisk(); why != "" {
		return errors.New("this would stop the print: " + why)
	}
	if _, free, ok := diskUsage(u.srv.dataDir); ok && int64(free) < 4*r.Size+32<<20 {
		return errors.New("there is not enough space on the printer")
	}
	u.mu.Lock()
	u.all = r.Size
	u.mu.Unlock()
	data, err := u.fetch(ctx, u.base+"/download/v"+r.Version+"/"+r.File, r.Size, func(n int64) {
		u.mu.Lock()
		u.got = n
		u.mu.Unlock()
	})
	if err != nil {
		return err
	}
	if int64(len(data)) != r.Size {
		return errors.New("the download is not complete")
	}
	u.mu.Lock()
	u.doing = "Installing"
	u.mu.Unlock()
	// A print may have been started during the download.
	if why := u.srv.printAtRisk(); why != "" {
		return errors.New("this would stop the print: " + why)
	}
	if !u.srv.ota.begin() {
		return errUpdateRunning
	}
	if _, _, err := u.srv.ota.applyBundle(data, r.SHA256, false); err != nil {
		u.srv.ota.end()
		return err
	}
	u.mu.Lock()
	u.st.Trial = &updateTrial{From: OpenS1Version, FromBuild: BuildID, To: r.Version}
	u.saveLocked()
	u.mu.Unlock()
	log.Printf("[update] version %s is installed and starts now", r.Version)
	u.srv.ota.restartFunc()
	return nil
}

// goBack returns to the version from before the last update.
func (s *OpenS1Server) goBack() error {
	if !s.ota.begin() {
		return errUpdateRunning
	}
	version, ok := s.ota.previous()
	if !ok {
		s.ota.end()
		return errors.New("there is no other version to go back to")
	}
	if err := s.ota.RollbackBinary(); err != nil {
		s.ota.end()
		return err
	}
	if u := s.updates; u != nil {
		u.mu.Lock()
		// Or it would be back tomorrow.
		u.st.Skip[OpenS1Version] = "you went back from it"
		u.st.Trial = &updateTrial{From: OpenS1Version, FromBuild: BuildID, To: version, Back: true}
		u.saveLocked()
		u.mu.Unlock()
	}
	s.ota.restartFunc()
	return nil
}

// settle runs at the start and says how an update ended. handled is false when there was none
// from here; then noteUpdate does the talking.
func (u *updateService) settle() (handled bool) {
	u.mu.Lock()
	t := u.st.Trial
	u.mu.Unlock()
	if t == nil {
		return false
	}
	want := t.To
	if BuildID == t.FromBuild {
		want = t.From
	}
	if want != "" && want != OpenS1Version || t.Back && BuildID == t.FromBuild {
		// Something else was installed since then, by hand for example.
		u.mu.Lock()
		u.st.Trial = nil
		u.saveLocked()
		u.mu.Unlock()
		return false
	}
	end := func(n Notice) {
		u.mu.Lock()
		u.st.Trial = nil
		u.saveLocked()
		u.mu.Unlock()
		u.srv.notices.add(n)
	}
	switch {
	case t.Back:
		end(Notice{Title: "Open S1 went back", Text: "Version " + OpenS1Version + " is running again. Version " + t.From + " will not be installed by itself any more.", OK: true})
	case BuildID == t.FromBuild:
		// The watchdog script put the program back. The scripts that came with the new one are
		// put back here.
		u.srv.ota.restoreScripts()
		u.mu.Lock()
		u.st.Skip[t.To] = "it did not run well on this printer"
		u.mu.Unlock()
		end(Notice{Title: "The update was taken back", Text: "Version " + t.To + " did not run well, so version " + OpenS1Version + " is running again. It will not be tried again by itself."})
	default:
		go func() {
			// ota.go takes the mark away when the program has shown that it works. When it does
			// not, the program ends, and this with it.
			for fileExists(filepath.Join(u.srv.ota.baseDir, ".ota_pending")) {
				time.Sleep(settleGap)
			}
			u.srv.ota.cleanLeftovers()
			end(Notice{Title: "Open S1 is updated", Text: "Version " + OpenS1Version + " is running now. What is new is under Settings, Firmware, Updates.", OK: true})
		}()
	}
	return true
}

var settleGap = 2 * time.Second

// idle says that a restart of Open S1 would bother nobody.
func (u *updateService) idle() bool {
	s := u.srv
	if !s.idleForSure() || s.queue.soon() || s.guide.on() || s.wifiBusy.Load() || s.importing.Load() || s.notices.next(false) != nil {
		return false
	}
	if toString(s.klipper.GetInfo()["state"]) != "ready" {
		return false
	}
	st := s.klipper.GetStatusSnapshot()
	for _, h := range []string{"extruder", "heater_bed"} {
		m, _ := st[h].(map[string]any)
		if toFloat(m["target"]) > 0 {
			return false
		}
	}
	return true
}

// step is one look at what is to be done. It is called every minute.
func (u *updateService) step(ctx context.Context, now time.Time) {
	mode := u.srv.settings.Get().UpdateMode
	if !u.idle() {
		u.quiet = now
	}
	if mode != updatesTell && mode != updatesAuto {
		return
	}
	u.mu.Lock()
	since := now.Sub(time.Unix(u.st.Checked, 0))
	due := (since >= updateEvery || since < 0) && !now.Before(u.nextTry) // before zero: the clock was set
	u.mu.Unlock()
	if due {
		err := u.check(ctx)
		u.mu.Lock()
		if u.nextTry = now.Add(updateRetry); err == nil {
			u.nextTry = now.Add(updateEvery) // with a clock that is wrong, too
		}
		u.mu.Unlock()
	}
	r := u.offered()
	if r == nil {
		return
	}
	u.mu.Lock()
	_, skip := u.st.Skip[r.Version]
	tell := mode == updatesTell && !skip && u.st.Told != r.Version
	if tell {
		u.st.Told = r.Version
		u.saveLocked()
	}
	u.mu.Unlock()
	if tell {
		u.srv.notices.add(Notice{Title: "Version " + r.Version + " of Open S1 is out", Text: "You can read what is new and install it.", OK: true, Page: "update"})
	}
	if mode != updatesAuto || skip || now.Sub(u.quiet) < updateQuiet {
		return
	}
	if last := u.lastUse.Load(); last != nil && now.Sub(*last) < updateQuiet {
		return
	}
	u.mu.Lock()
	wait := now.Before(u.nextInstall)
	u.nextInstall = now.Add(updateRetry)
	u.mu.Unlock()
	if !wait {
		log.Printf("[update] nobody uses the printer: installing version %s", r.Version)
		_ = u.install(ctx)
	}
}

func (u *updateService) run(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(updateFirst):
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		u.step(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// updateView is what the web page and the touchscreen show.
type updateView struct {
	Mode     string `json:"mode"`
	Version  string `json:"version"`
	New      string `json:"new,omitempty"` // a version that can be installed
	NewDate  string `json:"new_date,omitempty"`
	Size     int64  `json:"size,omitempty"`
	Skipped  string `json:"skipped,omitempty"` // why it is not installed by itself
	Previous string `json:"previous,omitempty"`
	CanBack  bool   `json:"can_go_back"`
	Checked  int64  `json:"checked"`
	Doing    string `json:"doing,omitempty"`
	Percent  int    `json:"percent"`
	Failed   string `json:"failed,omitempty"`
	// Changes are those of the new version and of all between, or those of the running one.
	Changes []updatefile.Change `json:"changes"`
}

var ownChanges = sync.OnceValue(func() []updatefile.Change { return updatefile.Changelog(changelogText, 1) })

func (u *updateService) view() updateView {
	v := updateView{Mode: updateMode(u.srv.settings.Get().UpdateMode), Version: OpenS1Version, Changes: ownChanges()}
	v.Previous, v.CanBack = u.srv.ota.previous()
	r := u.offered()
	u.mu.Lock()
	defer u.mu.Unlock()
	v.Checked, v.Doing, v.Failed = u.st.Checked, u.doing, u.failed
	if u.all > 0 {
		v.Percent = int(100 * u.got / u.all)
	}
	if r != nil {
		v.New, v.NewDate, v.Size, v.Skipped, v.Changes = r.Version, r.Date, r.Size, u.st.Skip[r.Version], nil
		for _, c := range r.Changes {
			if updatefile.Newer(c.Version, OpenS1Version) {
				v.Changes = append(v.Changes, c)
			}
		}
	}
	return v
}

func (s *OpenS1Server) registerUpdateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/update", func(w http.ResponseWriter, r *http.Request) {
		if s.updates == nil {
			s.writeError(w, http.StatusNotFound, "no updates here")
			return
		}
		if r.Method == http.MethodPost {
			var body struct {
				Action string `json:"action"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				s.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			switch body.Action {
			case "check":
				go s.updates.check(context.Background())
			case "install":
				if s.refuseDuringPrint(w, r) {
					return
				}
				if !s.ota.checkToken(r) {
					s.writeError(w, http.StatusUnauthorized, "invalid X-OpenS1-Token")
					return
				}
				if s.updates.offered() == nil {
					s.writeError(w, http.StatusConflict, "there is no newer version")
					return
				}
				go s.updates.install(context.Background())
			default:
				s.writeError(w, http.StatusBadRequest, "action must be check or install")
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		}
		s.writeJSON(w, http.StatusOK, s.updates.view())
	})
}

// noteUse tells the updates that somebody is at the web page or sends something.
func (s *OpenS1Server) noteUse(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			s.updates.used()
			s.extras.touched(time.Now())
		}
		next.ServeHTTP(w, r)
	})
}
