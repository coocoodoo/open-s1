package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"errors"
	"fmt"
	"image/png"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"opens1/updatefile"
)

// fakeGitHub is a release page with one release.
type fakeGitHub struct {
	*httptest.Server
	manifest, bundle []byte
	asked            atomic.Int32
	elsewhere        bool
}

var programNow, programNew = string(fakeProgram(0xA1)), string(fakeProgram(0xB2))

// updateFixture is a printer that runs programNow, and a release page with version 99.0.
func updateFixture(t *testing.T) (*updateService, *fakeGitHub, ed25519.PrivateKey, *atomic.Int32) {
	t.Helper()
	srv, _, _ := newTestServer(t, aceStatus(""))
	dir := t.TempDir()
	srv.dataDir = dir
	for name, text := range map[string]string{"opens1-daemon": programNow, "watchdog.sh": scriptOf("watchdog.sh", "old"), "start_opens1.sh": scriptOf("start_opens1.sh", "old"), "restore_stock.sh": scriptOf("restore_stock.sh", "old")} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0755); err != nil {
			t.Fatal(err)
		}
	}
	srv.ota = NewOTAManager(dir)
	restarts := &atomic.Int32{}
	srv.ota.restartFunc = func() { restarts.Add(1); srv.ota.end() }
	settleGap = 5 * time.Millisecond
	t.Cleanup(func() { settleGap = 2 * time.Second })

	pub, key, _ := ed25519.GenerateKey(nil)
	g := &fakeGitHub{}
	g.bundle = bundleOf(t, map[string]string{"opens1-daemon": programNew, "watchdog.sh": scriptOf("watchdog.sh", "new"), "start_opens1.sh": scriptOf("start_opens1.sh", "new")})
	g.manifest = sealFor(t, g.bundle, "99.0.0", key)
	g.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.asked.Add(1)
		switch {
		case g.elsewhere:
			http.Redirect(w, r, "https://example.com/update.json", http.StatusFound)
		case r.URL.Path == "/latest/download/update.json" && g.manifest != nil:
			w.Write(g.manifest)
		case r.URL.Path == "/download/v99.0.0/opens1_wifi_ota_v99.0.0.tar.gz":
			w.Write(g.bundle)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(g.Close)
	u := newUpdateService(srv, dir)
	pool := x509.NewCertPool()
	pool.AddCert(g.Certificate())
	u.base, u.pub, u.http = g.URL, pub, updateClient(pool, time.Now)
	srv.updates = u
	return u, g, key, restarts
}

func scriptOf(name, mark string) string {
	must := map[string]string{"start_opens1.sh": "watchdog.sh", "watchdog.sh": "opens1-daemon", "restore_stock.sh": "stock_backup"}[name]
	return "#!/bin/sh\n# " + mark + " " + must + "\n"
}

func sealFor(t *testing.T, bundle []byte, version string, key ed25519.PrivateKey) []byte {
	t.Helper()
	sum := sha256.Sum256(bundle)
	b, err := updatefile.Seal(updatefile.Release{Version: version, Date: "2027-01-02", File: "opens1_wifi_ota_v" + version + ".tar.gz", Size: int64(len(bundle)), SHA256: hex.EncodeToString(sum[:]),
		Changes: []updatefile.Change{{Version: version, Date: "2027-01-02", Text: "• Something new."}, {Version: OpenS1Version, Date: "2026-12-30", Text: "• Known already."}}}, key)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (u *updateService) file(name string) string {
	b, _ := os.ReadFile(filepath.Join(u.srv.ota.baseDir, name))
	return string(b)
}

func TestAnUpdateFromGitHub(t *testing.T) {
	u, _, _, restarts := updateFixture(t)
	ctx := context.Background()
	if u.offered() != nil || u.install(ctx) == nil {
		t.Fatal("something is offered before the first check")
	}
	if err := u.check(ctx); err != nil {
		t.Fatal(err)
	}
	v := u.view()
	if v.New != "99.0.0" || len(v.Changes) != 1 || !strings.Contains(v.Changes[0].Text, "Something new") || v.CanBack {
		t.Fatalf("%+v", v)
	}
	if err := u.install(ctx); err != nil {
		t.Fatal(err)
	}
	if restarts.Load() != 1 || u.file("opens1-daemon") != programNew || !strings.Contains(u.file("watchdog.sh"), "new") {
		t.Fatalf("%d restarts, new program %v", restarts.Load(), u.file("opens1-daemon") == programNew)
	}
	if prev, ok := u.srv.ota.previous(); !ok || prev != OpenS1Version || u.file("opens1-daemon.prev") != programNow {
		t.Errorf("the way back leads to %q, %v", prev, ok)
	}
	// What is known survives a restart, and it is checked again when it is read.
	again := newUpdateService(u.srv, u.srv.dataDir)
	if again.offered() != nil {
		t.Error("a file signed with another key than this program's was believed")
	}
}

func TestWhatIsNotAnUpdate(t *testing.T) {
	ctx := context.Background()
	untouched := func(t *testing.T, u *updateService, restarts *atomic.Int32, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v, want %q", err, want)
		}
		if restarts.Load() != 0 || u.file("opens1-daemon") != programNow || !strings.Contains(u.file("watchdog.sh"), "old") || u.st.Trial != nil {
			t.Error("the printer was changed")
		}
		if u.view().Failed == "" || u.view().Doing != "" {
			t.Errorf("the page shows %+v", u.view())
		}
	}
	t.Run("another key", func(t *testing.T) {
		u, g, _, n := updateFixture(t)
		_, other, _ := ed25519.GenerateKey(nil)
		g.manifest = sealFor(t, g.bundle, "99.0.0", other)
		untouched(t, u, n, u.check(ctx), "not signed")
	})
	t.Run("changed after signing", func(t *testing.T) {
		u, g, _, n := updateFixture(t)
		g.manifest = []byte(strings.Replace(string(g.manifest), "Something new", "Something bad", 1))
		untouched(t, u, n, u.check(ctx), "not signed")
	})
	t.Run("another program under the same name", func(t *testing.T) {
		u, g, _, n := updateFixture(t)
		if err := u.check(ctx); err != nil {
			t.Fatal(err)
		}
		g.bundle = append([]byte{}, g.bundle...)
		g.bundle[len(g.bundle)/2] ^= 1
		untouched(t, u, n, u.install(ctx), "SHA-256")
	})
	t.Run("half of it", func(t *testing.T) {
		u, g, _, n := updateFixture(t)
		_ = u.check(ctx)
		g.bundle = g.bundle[:len(g.bundle)/2]
		untouched(t, u, n, u.install(ctx), "not complete")
	})
	t.Run("more than announced", func(t *testing.T) {
		u, g, _, n := updateFixture(t)
		_ = u.check(ctx)
		g.bundle = append(append([]byte{}, g.bundle...), 1)
		untouched(t, u, n, u.install(ctx), "larger")
	})
	t.Run("a release without the file", func(t *testing.T) {
		u, g, _, n := updateFixture(t)
		g.manifest = nil
		untouched(t, u, n, u.check(ctx), "no update for printers")
	})
	t.Run("a page that leads elsewhere", func(t *testing.T) {
		u, g, _, n := updateFixture(t)
		g.elsewhere = true
		untouched(t, u, n, u.check(ctx), "leads to example.com")
	})
	t.Run("during a print", func(t *testing.T) {
		u, _, _, n := updateFixture(t)
		_ = u.check(ctx)
		u.srv.prep.begin("cube.gcode")
		untouched(t, u, n, u.install(ctx), "stop the print")
	})
	t.Run("an older version", func(t *testing.T) {
		u, g, key, _ := updateFixture(t)
		g.manifest = sealFor(t, g.bundle, "1.3.0", key)
		if err := u.check(ctx); err != nil || u.offered() != nil {
			t.Errorf("%v, offered %v", err, u.offered())
		}
	})
}

// The new program does not run: the watchdog script puts the old one back, and Open S1 the scripts.
func TestABadUpdateIsTakenBackAndNotTriedAgain(t *testing.T) {
	u, _, _, restarts := updateFixture(t)
	ctx := context.Background()
	_ = u.check(ctx)
	if err := u.install(ctx); err != nil {
		t.Fatal(err)
	}
	dir := u.srv.dataDir
	_ = os.WriteFile(filepath.Join(dir, "opens1-daemon"), []byte(programNow), 0755) // what watchdog.sh does
	_ = os.Remove(filepath.Join(dir, ".ota_pending"))
	_ = os.WriteFile(filepath.Join(dir, "last_build"), []byte(BuildID+"\n"), 0644)

	u.srv.noteUpdate(dir)
	n := u.srv.notices.next(true)
	if n == nil || n.OK || !strings.Contains(n.Text, "99.0.0 did not run well") {
		t.Fatalf("notice %+v", n)
	}
	if !strings.Contains(u.file("watchdog.sh"), "old") || !strings.Contains(u.file("start_opens1.sh"), "old") {
		t.Error("the scripts of the bad version are still there")
	}
	u.srv.notices.confirm(n.ID)
	auto(u)
	for at := time.Now(); at.Before(time.Now().Add(3 * time.Hour)); at = at.Add(10 * time.Minute) {
		u.step(ctx, at)
	}
	if restarts.Load() != 1 {
		t.Error("the bad version was installed again")
	}
	if u.view().Skipped == "" || u.view().New != "99.0.0" { // by hand it can be
		t.Errorf("%+v", u.view())
	}
	u.srv.noteUpdate(dir)
	if n := u.srv.notices.next(true); n != nil {
		t.Errorf("told twice: %+v", n)
	}
}

// Going back by hand: program and scripts, and the version stays away.
func TestGoingBackByHand(t *testing.T) {
	u, _, _, restarts := updateFixture(t)
	if err := u.srv.goBack(); err == nil || restarts.Load() != 0 {
		t.Fatalf("went back to nothing: %v", err)
	}
	dir := u.srv.dataDir
	if _, _, err := u.srv.ota.applyBundle(bundleOf(t, map[string]string{"opens1-daemon": programNew, "watchdog.sh": scriptOf("watchdog.sh", "new")}), "", false); err != nil {
		t.Fatal(err)
	}
	if err := u.srv.goBack(); err != nil {
		t.Fatal(err)
	}
	if restarts.Load() != 1 || u.file("opens1-daemon") != programNow || !strings.Contains(u.file("watchdog.sh"), "old") {
		t.Errorf("previous program %v, script %q", u.file("opens1-daemon") == programNow, u.file("watchdog.sh"))
	}
	if u.st.Skip[OpenS1Version] == "" {
		t.Error("the version would come back tomorrow")
	}
	if NewOTAManager(dir).canGoBack || u.view().CanBack {
		t.Error("the way back leads to the program that runs")
	}
}

func auto(u *updateService) {
	u.srv.settings.Update(func(s *OpenS1Settings) { s.UpdateMode = updatesAuto })
}

func TestWhenAnUpdateInstallsItself(t *testing.T) {
	ctx := context.Background()
	u, g, _, restarts := updateFixture(t)
	begin := time.Now()
	at := func(d time.Duration) { u.step(ctx, begin.Add(d)) }

	// Off, as it is until somebody switches it on: nothing is asked, ever.
	for d := time.Duration(0); d < 72*time.Hour; d += time.Hour {
		at(d)
	}
	if g.asked.Load() != 0 {
		t.Fatalf("asked %d times while it is off", g.asked.Load())
	}
	// Tell: one check a day, one message, nothing installed.
	u.srv.settings.Update(func(s *OpenS1Settings) { s.UpdateMode = updatesTell })
	for m := 0; m < 26*60; m += 5 {
		at(time.Duration(m) * time.Minute)
	}
	if g.asked.Load() != 2 || restarts.Load() != 0 {
		t.Errorf("in 26 hours: %d checks, %d installs", g.asked.Load(), restarts.Load())
	}
	n := u.srv.notices.next(true)
	if n == nil || n.Page != "update" {
		t.Fatalf("notice %+v", n)
	}
	// Auto. Every one of these keeps it from installing.
	auto(u)
	day := 48 * time.Hour
	busy := func(what string, on, off func()) {
		t.Helper()
		on()
		for m := 0; m <= 120; m += 5 {
			at(day + time.Duration(m)*time.Minute)
		}
		if restarts.Load() != 0 {
			t.Fatalf("installed in spite of %s", what)
		}
		off()
		day += 3 * time.Hour
	}
	busy("a message nobody has read", func() {}, func() { u.srv.notices.confirm(n.ID) })
	busy("a print that is prepared", func() { u.srv.prep.begin("cube.gcode") }, func() { u.srv.prep.finish(nil); u.srv.notices.remove(func(Notice) bool { return true }) })
	busy("a change of network", func() { u.srv.wifiBusy.Store(true) }, func() { u.srv.wifiBusy.Store(false) })
	eng := func(target float64) func() {
		return func() {
			u.srv.klipper.mu.Lock()
			u.srv.klipper.status["extruder"] = map[string]any{"temperature": 30.0, "target": target}
			u.srv.klipper.mu.Unlock()
		}
	}
	busy("a hot nozzle", eng(200), eng(0))
	// Nothing goes on any more, but somebody touches the screen; the half hour begins again.
	touched := begin.Add(day)
	u.lastUse.Store(&touched)
	at(day + 20*time.Minute)
	if restarts.Load() != 0 {
		t.Fatal("installed 20 minutes after a touch")
	}
	at(day + 31*time.Minute)
	if restarts.Load() != 1 {
		t.Fatalf("%d installs after a quiet half hour: %s", restarts.Load(), u.view().Failed)
	}
}

// A check that fails is not repeated every minute.
func TestAFailedCheckWaits(t *testing.T) {
	u, g, _, _ := updateFixture(t)
	g.manifest = nil
	auto(u)
	begin := time.Now()
	for m := 0; m < 150; m++ {
		u.step(context.Background(), begin.Add(time.Duration(m)*time.Minute))
	}
	if n := g.asked.Load(); n != 3 {
		t.Errorf("%d checks in two and a half hours", n)
	}
}

func TestAGoodUpdateSaysSo(t *testing.T) {
	u, _, _, _ := updateFixture(t)
	dir := u.srv.dataDir
	u.st.Trial = &updateTrial{From: "1.3.9", FromBuild: "another", To: OpenS1Version}
	mark, left := filepath.Join(dir, ".ota_pending"), filepath.Join(dir, "opens1-daemon.new")
	_ = os.WriteFile(mark, []byte("x"), 0644)
	_ = os.WriteFile(left, []byte("x"), 0644)
	u.srv.noteUpdate(dir)
	time.Sleep(40 * time.Millisecond)
	if n := u.srv.notices.next(true); n != nil {
		t.Fatalf("told before the program has shown that it runs: %+v", n)
	}
	_ = os.Remove(mark)
	waitFor(t, "the message", func() bool { return u.srv.notices.next(true) != nil })
	if n := u.srv.notices.next(true); !n.OK || !strings.Contains(n.Text, OpenS1Version) || fileExists(left) {
		t.Errorf("%+v, leftovers %v", n, fileExists(left))
	}
	// A trial that was overtaken by an update from a file says nothing.
	u.srv.notices.remove(func(Notice) bool { return true })
	u.st.Trial = &updateTrial{From: "98.0.0", FromBuild: "another", To: "98.5.0", Back: true}
	if u.settle() || u.st.Trial != nil {
		t.Error("an old trial is still told about")
	}
}

// The printer's clock starts in 1970. The certificate is still checked for whom it belongs to.
func TestTheClockMayBeWrong(t *testing.T) {
	old := BuildID
	BuildID = "20270601-000000"
	defer func() { BuildID = old }()
	serve := func(host string) (*httptest.Server, *x509.CertPool) {
		key, pool := ed25519.NewKeyFromSeed(make([]byte, 32)), x509.NewCertPool()
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host}, NotBefore: time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2027, 8, 1, 0, 0, 0, 0, time.UTC), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
		if ip := net.ParseIP(host); ip != nil {
			tmpl.IPAddresses = []net.IP{ip}
		} else {
			tmpl.DNSNames = []string{host}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := x509.ParseCertificate(der)
		pool.AddCert(c)
		ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("hello")) }))
		ts.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
		ts.StartTLS()
		t.Cleanup(ts.Close)
		return ts, pool
	}
	clock := func() time.Time { return time.Unix(300, 0) }
	good, pool := serve("127.0.0.1")
	if res, err := updateClient(pool, clock).Get(good.URL); err != nil || res.StatusCode != 200 {
		t.Errorf("a good certificate with a wrong clock: %v", err)
	}
	if _, err := updateClient(x509.NewCertPool(), clock).Get(good.URL); err == nil {
		t.Error("a certificate nobody vouches for was taken")
	}
	other, pool2 := serve("somebody.example")
	var wrong x509.HostnameError
	if _, err := updateClient(pool2, clock).Get(other.URL); !errors.As(err, &wrong) {
		t.Errorf("the certificate of somebody else: %v", err)
	}
}

// The key that is built in, and the changelog that is.
func TestWhatIsBuiltIn(t *testing.T) {
	if _, err := updatefile.PublicKey(); err != nil {
		t.Error(err)
	}
	c := ownChanges()
	if len(c) != 1 || c[0].Version != OpenS1Version || len(c[0].Text) < 50 || strings.ContainsAny(c[0].Text, "*`") {
		t.Errorf("the changelog begins with %+v", c)
	}
}

func TestTheUpdatePageOnTheTouchscreen(t *testing.T) {
	a, _ := touchFixture(t)
	u, _, _, restarts := updateFixture(t)
	u.srv.klipper, u.srv.hms, u.srv.preview = a.srv.klipper, a.srv.hms, a.srv.preview
	a.srv = u.srv
	a.open("settings", "update")
	tapID(t, a, "up_m1")
	if m := u.srv.settings.Get().UpdateMode; m != updatesTell {
		t.Errorf("mode %q", m)
	}
	tapID(t, a, "up_ck")
	waitFor(t, "the check", func() bool { return u.offered() != nil && u.view().Doing == "" })
	a.render()
	tapID(t, a, "up_go")
	if a.modal == nil {
		t.Fatal("no question before an update")
	}
	a.modal.OnYes()
	a.modal = nil
	waitFor(t, "the update", func() bool { return restarts.Load() == 1 && u.view().Doing == "" })
	tapID(t, a, "up_bk")
	if a.modal == nil {
		t.Fatal("no question before going back")
	}
	a.modal.OnYes()
	a.modal = nil
	waitFor(t, "the way back", func() bool { return restarts.Load() == 2 })
	if u.file("opens1-daemon") != programNow {
		t.Error("still the new program")
	}
}

// With OPENS1_SHOTS=<folder> the pictures are written.
func TestTheUpdatePageFits(t *testing.T) {
	a, _ := touchFixture(t)
	u, g, key, _ := updateFixture(t)
	u.srv.klipper, u.srv.hms, u.srv.preview = a.srv.klipper, a.srv.hms, a.srv.preview
	a.srv = u.srv
	n := 0
	check := func(name string) {
		a.show("settings/update")
		for i, b := range a.buttons {
			r := b.Rect
			if r.W < 40 || r.H < 40 || r.X+r.W > 800 || r.Y+r.H > 490 {
				t.Errorf("%s: %q is at %+v", name, b.ID, r)
			}
			for _, o := range a.buttons[i+1:] {
				if r.X < o.Rect.X+o.Rect.W && o.Rect.X < r.X+r.W && r.Y < o.Rect.Y+o.Rect.H && o.Rect.Y < r.Y+r.H {
					t.Errorf("%s: %q lies on %q", name, o.ID, b.ID)
				}
			}
		}
		if dir := os.Getenv("OPENS1_SHOTS"); dir != "" {
			f, err := os.Create(filepath.Join(dir, fmt.Sprintf("update_%d_%s.png", n, name)))
			if err != nil {
				t.Fatal(err)
			}
			_ = png.Encode(f, a.canvas.Img)
			f.Close()
		}
		n++
	}
	check("before the first look")
	md := "# Changelog\n\n## 99.0.0 (2027-01-02)\n\n" + strings.Repeat("- **Something new.** It does a thing that takes a whole sentence to explain, and then another half of one to say why.\n", 5) + "\n## 98.0.0 (2027-01-01)\n\n- **Fixed:** a thing.\n"
	sum := sha256.Sum256(g.bundle)
	b, err := updatefile.Seal(updatefile.Release{Version: "99.0.0", Date: "2027-01-02", File: "opens1_wifi_ota_v99.0.0.tar.gz", Size: int64(len(g.bundle)), SHA256: hex.EncodeToString(sum[:]), Changes: updatefile.Changelog(md, 9)}, key)
	if err != nil {
		t.Fatal(err)
	}
	g.manifest = b
	if err := u.check(context.Background()); err != nil {
		t.Fatal(err)
	}
	auto(u)
	check("a new version")
	if last := a.newsLines[len(a.newsLines)-1]; len(a.newsLines) != 8 || last != "• Fixed: a thing." || strings.Contains(strings.Join(a.newsLines, ""), "…") {
		t.Errorf("the changes are not all there: %q", a.newsLines)
	}
	u.start("Downloading")
	u.all, u.got = 100, 42
	check("on its way")
	u.stop(errors.New("GitHub cannot be reached: no such host"))
	_, _, _ = u.srv.ota.applyBundle(g.bundle, "", false)
	check("not reached, with a way back")
}

func TestThePrivacyAuditNamesWhatWasSwitchedOn(t *testing.T) {
	srv, _, _ := newTestServer(t, map[string]any{"print_stats": map[string]any{"state": "standby"}})
	if got := srv.chosenConnections(); len(got) != 0 {
		t.Fatalf("a new printer talks to nobody, but the audit names %v", got)
	}
	srv.settings.Update(func(c *OpenS1Settings) { c.UpdateMode = updatesTell })
	on, server, topic := true, "http://127.0.0.1:1", "printer"
	if err := srv.notify.update(notifyPatch{Enabled: &on, Server: &server, Topic: &topic}); err != nil {
		t.Fatal(err)
	}
	if got := srv.buildPrivacyAudit()["switched_on_by_you"].([]string); len(got) != 2 {
		t.Fatalf("updates and messages are on, but the audit names %v", got)
	}
}
