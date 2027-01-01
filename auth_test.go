package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func lockedServer(t *testing.T) (*OpenS1Server, *httptest.Server) {
	t.Helper()
	srv, _, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	old := fromPrinter
	fromPrinter = func(*http.Request) bool { return false }
	mux := http.NewServeMux()
	srv.registerAllRoutes(mux)
	mux.Handle("/", http.NotFoundHandler())
	ts := httptest.NewServer(corsMiddleware(srv.requirePassword(mux)))
	t.Cleanup(func() { ts.Close(); fromPrinter = old })
	return srv, ts
}

func TestWithoutThePasswordNothingAnswers(t *testing.T) {
	srv, ts := lockedServer(t)
	ask := func(c *http.Client, method, path, body string, head map[string]string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		for k, v := range head {
			req.Header.Set(k, v)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	stranger := &http.Client{}
	if code, _ := ask(stranger, "GET", "/opens1/state", "", nil); code != 200 {
		t.Fatalf("no password, and the answer is %d", code)
	}
	if code, m := ask(stranger, "POST", "/opens1/auth/password", `{"new":"12345"}`, nil); code != 400 {
		t.Errorf("five signs were taken: %d %v", code, m)
	}
	jar, _ := cookiejar.New(nil)
	owner := &http.Client{Jar: jar}
	code, m := ask(owner, "POST", "/opens1/auth/password", `{"new":"green ring"}`, nil)
	key := toString(m["key"])
	if code != 200 || len(key) < 16 {
		t.Fatalf("%d %v", code, m)
	}
	if raw, _ := os.ReadFile(srv.auth.path); strings.Contains(string(raw), "green ring") {
		t.Error("the password is in the file as it is")
	}

	closed := [][2]string{{"GET", "/opens1/state"}, {"GET", "/printer/info"}, {"GET", "/server/files/list"}, {"POST", "/printer/gcode/script"}, {"POST", "/printer/print/start"},
		{"GET", "/webcam/?action=snapshot"}, {"GET", "/websocket"}, {"POST", "/opens1/ota/bundle"}, {"GET", "/opens1/backup"}, {"POST", "/opens1/screen/tap"},
		{"POST", "/opens1/auth/password"}, {"POST", "/opens1/auth/logout"}, {"GET", "/opens1/screen.png"}, {"POST", "/server/files/upload"}, {"GET", "/icons/../opens1/state"}, {"GET", "//opens1/state"},
		{"GET", "/index.html/../opens1/state"}, {"POST", "/"}, {"GET", "/nothing.js"}}
	for _, c := range closed {
		code, _ := ask(stranger, c[0], c[1], "{}", nil)
		if code != 401 {
			t.Errorf("%s %s answers a stranger with %d", c[0], c[1], code)
		}
		if code, _ := ask(stranger, c[0], c[1], "{}", map[string]string{"X-Api-Key": "wrong", "Cookie": sessionName + "=abc", "X-OpenS1-Token": "x", "X-Forwarded-For": "127.0.0.1"}); code != 401 {
			t.Errorf("%s %s takes a wrong key: %d", c[0], c[1], code)
		}
	}
	for _, p := range []string{"/", "/app.js", "/app.css", "/access.js", "/icons/edit.svg"} { // 404 here: only what is in front of the pages is tested
		if code, _ := ask(stranger, "GET", p, "", nil); code == 401 {
			t.Errorf("%s has to load before anybody can log in", p)
		}
	}
	if code, m := ask(stranger, "GET", "/opens1/auth", "", nil); code != 200 || m["password"] != true || m["in"] != false || m["key"] != nil {
		t.Errorf("a stranger is told %d %v", code, m)
	}
	if code, m := ask(owner, "GET", "/opens1/auth", "", nil); code != 200 || m["in"] != true || m["key"] != key {
		t.Errorf("the owner is told %d %v", code, m)
	}
	if code, _ := ask(owner, "GET", "/opens1/state", "", nil); code != 200 {
		t.Errorf("the browser that set the password is out: %d", code)
	}
	for _, h := range []map[string]string{{"X-Api-Key": key}, {"Authorization": "Bearer " + key}} {
		if code, _ := ask(stranger, "GET", "/printer/info", "", h); code != 200 {
			t.Errorf("OrcaSlicer with the key: %d", code)
		}
	}
	if code, _ := ask(stranger, "GET", "/opens1/state?key="+key, "", nil); code != 401 {
		t.Error("the key in an address is only for the camera")
	}
	if code, _ := ask(stranger, "GET", "/webcam/?action=snapshot&key="+key, "", nil); code == 401 {
		t.Error("a camera program cannot get in")
	}

	// Logging in, and trying around.
	jar2, _ := cookiejar.New(nil)
	guest := &http.Client{Jar: jar2}
	if code, _ := ask(guest, "POST", "/opens1/auth/login", `{"password":"green ring"}`, nil); code != 200 {
		t.Fatalf("the right password: %d", code)
	}
	if code, _ := ask(guest, "GET", "/opens1/state", "", nil); code != 200 {
		t.Errorf("logged in, and refused: %d", code)
	}
	srv.auth = newWebAuth(filepath.Dir(srv.auth.path)) // Open S1 starts anew
	if code, _ := ask(guest, "GET", "/opens1/state", "", nil); code != 200 {
		t.Errorf("after a restart everybody has to log in again: %d", code)
	}
	ask(guest, "POST", "/opens1/auth/logout", "{}", nil)
	if code, _ := ask(guest, "GET", "/opens1/state", "", nil); code != 401 {
		t.Errorf("logged out, and still in: %d", code)
	}
	for i := 0; i < authTries; i++ {
		if code, _ := ask(guest, "POST", "/opens1/auth/login", `{"password":"red ring"}`, nil); code != 403 {
			t.Fatalf("a wrong password: %d", code)
		}
	}
	if _, m := ask(guest, "POST", "/opens1/auth/login", `{"password":"green ring"}`, nil); !strings.Contains(toString(m["error"].(map[string]any)["message"]), "oo many") {
		t.Errorf("after %d wrong ones: %v", authTries, m)
	}
	srv.auth.fails["127.0.0.1"].until = time.Now().Add(-time.Second)
	if code, _ := ask(guest, "POST", "/opens1/auth/login", `{"password":"green ring"}`, nil); code != 200 {
		t.Errorf("a minute later: %d", code)
	}

	// A change: other browsers are out, the key stays.
	if code, _ := ask(guest, "POST", "/opens1/auth/password", `{"old":"no","new":"blue ring"}`, nil); code != 403 {
		t.Errorf("changed without the old one: %d", code)
	}
	if code, m := ask(guest, "POST", "/opens1/auth/password", `{"old":"green ring","new":"blue ring"}`, nil); code != 200 || m["key"] != key {
		t.Errorf("%d %v", code, m)
	}
	if code, _ := ask(owner, "GET", "/opens1/state", "", nil); code != 401 {
		t.Errorf("the other browser is still in: %d", code)
	}
	if err := srv.auth.set(""); err != nil { // on the touchscreen
		t.Fatal(err)
	}
	if code, _ := ask(stranger, "GET", "/opens1/state", "", nil); code != 200 {
		t.Errorf("the password was taken away: %d", code)
	}
}

func TestTheClockDoesNotEndALogin(t *testing.T) {
	a := newWebAuth(t.TempDir())
	if err := a.set("green ring"); err != nil {
		t.Fatal(err)
	}
	tok, err := a.newSession()
	if err != nil || !a.sessionGood(tok) || a.sessionGood(tok+"0") || a.sessionGood("") {
		t.Fatal("the session")
	}
	for _, until := range a.data.Sessions {
		if until < clockIsSet.Add(sessionLasts-time.Minute).Unix() {
			t.Error("a login in the printer's past ends as soon as the clock is right")
		}
	}
	for i := 0; i < mostSessions+5; i++ {
		if _, err := a.newSession(); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.data.Sessions) > mostSessions {
		t.Errorf("%d sessions are kept", len(a.data.Sessions))
	}
}

func TestTheBackupComesBack(t *testing.T) {
	srv, _, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"}))
	srv.history = NewHistoryService(srv, t.TempDir())
	srv.settings.Update(func(c *OpenS1Settings) {
		c.AceFlushMultiplier = 0.7
		c.FinishTuneName = "elise"
		c.FirstLayerTrim = -0.05
	})
	srv.cal.update(func(d *calData) {
		d.Filaments["PLA|0,187,49"] = &FilamentCal{Key: "PLA|0,187,49", Type: "PLA", Nozzle: 0.6, Temp: 220, K: 0.016, Flow: 0.98}
		d.OuterAccel = 5000
	})
	srv.slots.note(1, slotNote{Type: "PLA Silk", Color: [3]int{255, 127, 181}}, "stock")
	_ = srv.spools.set("1", 640)
	srv.hms.mu.Lock()
	srv.hms.stats.TotalPrintHours = 55
	srv.hms.mu.Unlock()
	srv.history.putBack([]HistoryJob{{ID: "100", File: "a.gcode", Status: "completed", Start: 100}, {ID: "../x", File: "evil", Start: 5}})
	_ = srv.auth.set("green ring")

	resp, err := http.Get(ts.URL + "/opens1/backup")
	if err != nil {
		t.Fatal(err)
	}
	var file bytes.Buffer
	_, _ = file.ReadFrom(resp.Body)
	resp.Body.Close()
	for _, secret := range []string{srv.auth.data.Hash, srv.auth.data.Key, "token", "hash"} {
		if strings.Contains(file.String(), secret) {
			t.Errorf("%q is in the backup", secret)
		}
	}

	// Another printer, or this one after everything was lost.
	srv2, eng2, ts2 := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"}))
	srv2.history = NewHistoryService(srv2, t.TempDir())
	srv2.history.putBack([]HistoryJob{{ID: "200", File: "b.gcode", Status: "completed", Start: 200}})
	if code, m := post(t, ts2.URL+"/opens1/backup?check=1", file.String()); code != 200 || !strings.Contains(strings.Join(asTexts(m["contents"]), ", "), "1 calibrated filament") {
		t.Fatalf("%d %v", code, m)
	}
	if srv2.settings.Get().AceFlushMultiplier == 0.7 {
		t.Fatal("asking what is in it has changed something")
	}
	setPrintState(srv2, eng2, map[string]any{"state": "printing"}, nil)
	if code, _ := post(t, ts2.URL+"/opens1/backup", file.String()); code != 409 {
		t.Error("put back in the middle of a print")
	}
	setPrintState(srv2, eng2, map[string]any{"state": "standby"}, nil)
	if code, m := post(t, ts2.URL+"/opens1/backup", file.String()); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	c := srv2.settings.Get()
	if c.AceFlushMultiplier != 0.7 || c.FinishTuneName != "elise" || c.FirstLayerTrim != -0.05 {
		t.Errorf("settings: %+v", c)
	}
	if f := srv2.cal.data.Filaments["PLA|0,187,49"]; f == nil || f.K != 0.016 || srv2.cal.data.OuterAccel != 5000 {
		t.Error("the calibration is not back")
	}
	if g, _ := srv2.spools.left("1"); g != 640 {
		t.Error("the spool amount is not back")
	}
	if n := srv2.slots.data.Slots["1"]; n.Type != "PLA Silk" || srv2.slots.data.Engine != "" {
		t.Errorf("slot 2: %+v", n)
	}
	if srv2.hms.stats.TotalPrintHours != 55 {
		t.Error("the counters are not back")
	}
	if j := srv2.history.jobs; len(j) != 2 || j[0].ID != "200" || j[1].ID != "100" {
		t.Errorf("prints: %+v", j)
	}
	// Files that are something else.
	for _, bad := range []string{"", "{}", "[]", `{"open_s1_backup":99,"version":"9.0"}`, `{"open_s1_backup":1,"settings":"x"}`, "G1 X1"} {
		if code, _ := post(t, ts2.URL+"/opens1/backup", bad); code != 400 {
			t.Errorf("%q was taken: %d", bad, code)
		}
	}
	wild := `{"open_s1_backup":1,"filaments":{"a":{"k":50},"b":null},"slots":{"x":{},"99":{},"0":{"type":"PLA","color":[1,2,999]}},"spools":{"7":-5,"zz":3},"settings":{"mesh_grid_size":400,"first_layer_trim":9}}`
	if code, _ := post(t, ts2.URL+"/opens1/backup", wild); code != 200 {
		t.Error("values that make no sense are left out, the rest is taken")
	}
	c = srv2.settings.Get()
	if c.MeshGridSize != 5 || c.FirstLayerTrim > maxZTrim || srv2.cal.data.Filaments["a"] != nil || len(srv2.slots.data.Slots) != 1 {
		t.Errorf("nonsense came through: %+v", c)
	}
}

func asTexts(v any) (out []string) {
	list, _ := v.([]any)
	for _, x := range list {
		out = append(out, toString(x))
	}
	return out
}
