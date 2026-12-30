package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"html"
	"io"
	stdlog "log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeNtfy answers as an ntfy server does and keeps what it was sent.
type fakeNtfy struct {
	*httptest.Server
	mu    sync.Mutex
	got   []map[string]any
	auth  []string
	fails int // requests that get an error 500 first
	tries int
}

func newFakeNtfy(t *testing.T) *fakeNtfy {
	t.Helper()
	f := &fakeNtfy{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tries++
		if f.fails > 0 {
			f.fails--
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var m map[string]any
		if r.Method != http.MethodPost || r.URL.Path != "/" || json.NewDecoder(r.Body).Decode(&m) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.got, f.auth = append(f.got, m), append(f.auth, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"id":"abc","event":"message"}`))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeNtfy) titles() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.got {
		out = append(out, toString(m["title"]))
	}
	return strings.Join(out, ", ")
}

func quiet(n *Notifier) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.busy
}

func notifyTo(t *testing.T, n *Notifier, server string, problemsOnly bool) {
	t.Helper()
	on, topic := true, "printer"
	if err := n.update(notifyPatch{Enabled: &on, Server: &server, Topic: &topic, ProblemsOnly: &problemsOnly}); err != nil {
		t.Fatal(err)
	}
}

func TestMessagesGoToThePhone(t *testing.T) {
	srv, _, _ := newTestServer(t, aceStatus(""))
	f := newFakeNtfy(t)

	srv.notices.add(Notice{Title: "Before", OK: true})
	if !quiet(srv.notify) || f.titles() != "" {
		t.Error("a message was sent before anybody asked for it")
	}

	notifyTo(t, srv.notify, f.URL, false)
	srv.notices.add(Notice{Title: "Preheated", Text: "The nozzle has 220°C.", OK: true})
	srv.notices.add(Notice{Title: "The print stopped", Text: "Why."})
	waitFor(t, "both messages", func() bool { return f.titles() == "Preheated, The print stopped" })
	f.mu.Lock()
	good, bad := f.got[0], f.got[1]
	f.mu.Unlock()
	if good["topic"] != "printer" || good["message"] != "The nozzle has 220°C." || toFloat(good["priority"]) != 3 {
		t.Errorf("a good message: %v", good)
	}
	if toFloat(bad["priority"]) != 4 {
		t.Errorf("a problem is not marked: %v", bad)
	}

	notifyTo(t, srv.notify, f.URL, true)
	srv.notices.add(Notice{Title: "Fine", OK: true})
	srv.notices.add(Notice{Title: "Not fine"})
	waitFor(t, "the problem", func() bool { return strings.HasSuffix(f.titles(), "Not fine") })
	if strings.Contains(f.titles(), "Fine") {
		t.Errorf("only problems were asked for: %s", f.titles())
	}
}

// A server that is away must not hold up a print, and what happened meanwhile is not lost.
func TestAServerThatIsAwayHoldsNothingUp(t *testing.T) {
	n := NewNotifier(t.TempDir())
	n.retry = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	f := newFakeNtfy(t)
	f.fails = 2
	notifyTo(t, n, f.URL, false)
	n.push(Notice{Title: "one"})
	waitFor(t, "the third try", func() bool { return f.titles() == "one" })
	waitFor(t, "the end", func() bool { return quiet(n) })
	if e := n.status()["last_error"]; e != "" {
		t.Errorf("delivered, and still: %v", e)
	}

	// One that never answers.
	release := make(chan struct{})
	hangs := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer hangs.Close()
	defer close(release)
	n.retry = nil
	notifyTo(t, n, hangs.URL, false)
	start := time.Now()
	for range 200 {
		n.push(Notice{Title: "x"})
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("200 messages took %v", d)
	}
	n.mu.Lock()
	waiting := len(n.queue)
	n.mu.Unlock()
	if waiting > notifyQueued {
		t.Errorf("%d messages wait", waiting)
	}
	off := false
	_ = n.update(notifyPatch{Enabled: &off})
}

// "No cloud" holds for messages too, whatever the name of the server leads to.
func TestMessagesStayOnTheOwnNetwork(t *testing.T) {
	for ip, want := range map[string]bool{
		"192.168.1.20": true, "10.0.0.5": true, "172.16.3.4": true, "169.254.1.1": true, "127.0.0.1": true,
		"::1": true, "fd12::1": true, "fe80::1": true, "::ffff:192.168.1.20": true,
		"8.8.8.8": false, "172.32.0.1": false, "100.64.0.1": false, "2001:db8::1": false, "::ffff:8.8.8.8": false, "0.0.0.0": false,
	} {
		if got := localAddr(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s is local: %v", ip, got)
		}
		if err := localOnly("tcp", netip.AddrPortFrom(netip.MustParseAddr(ip), 80).String(), nil); (err == nil) != want {
			t.Errorf("a connection to %s: %v", ip, err)
		}
	}
	for text, want := range map[string]string{
		"http://192.168.1.20:2586": "http://192.168.1.20:2586", " 192.168.1.20:2586/ ": "http://192.168.1.20:2586",
		"https://ntfy.lan": "https://ntfy.lan", "": "",
	} {
		if got, err := notifyServer(text); err != nil || got != want {
			t.Errorf("%q: %q, %v", text, got, err)
		}
	}
	for _, text := range []string{"http://8.8.8.8", "http://192.168.1.20/printer", "ftp://192.168.1.20", "http://", "http://me:secret@192.168.1.20", "http://192.168.1.20?x=1"} {
		if got, err := notifyServer(text); err == nil {
			t.Errorf("%q was taken as %q", text, got)
		}
	}

	// A server that sends the printer elsewhere: the token must not follow.
	other := newFakeNtfy(t)
	moved := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer moved.Close()
	n := NewNotifier(t.TempDir())
	if again, err := n.send(NotifyConfig{Server: moved.URL, Topic: "printer", Token: "tk_1"}, Notice{Title: "x"}, nil); err == nil || again {
		t.Errorf("a redirect: %v, again %v", err, again)
	}
	if other.tries != 0 {
		t.Error("the printer followed a redirect")
	}
}

func TestTheTokenStaysOnThePrinter(t *testing.T) {
	srv, _, ts := newTestServer(t, aceStatus(""))
	f := newFakeNtfy(t)
	code, m := post(t, ts.URL+"/opens1/notify", `{"enabled":true,"server":"`+f.URL+`","topic":"printer","token":"tk_secret"}`)
	if code != http.StatusOK || m["has_token"] != true {
		t.Fatalf("%d %v", code, m)
	}
	for _, path := range []string{"/opens1/notify", "/opens1/settings"} {
		res, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		_ = res.Write(&b)
		res.Body.Close()
		if strings.Contains(b.String(), "tk_secret") {
			t.Errorf("%s gives the token away", path)
		}
	}
	if code, m := post(t, ts.URL+"/opens1/notify/test", ""); code != http.StatusOK {
		t.Errorf("a test message: %d %v", code, m)
	}
	if f.titles() != "Test from Open S1" || f.auth[0] != "Bearer tk_secret" {
		t.Errorf("sent %s with %q", f.titles(), f.auth)
	}
	if res, err := http.Get(ts.URL + "/opens1/notify/test"); err != nil || res.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("a GET sends a test message: %v %v", res, err)
	}

	// It is there after a restart, and goes when another server is entered.
	dir := filepath.Dir(srv.notify.path)
	if c := NewNotifier(dir).config(); c.Token != "tk_secret" || !c.Enabled || c.Topic != "printer" {
		t.Errorf("after a restart: %+v", c)
	}
	if _, m := post(t, ts.URL+"/opens1/notify", `{"topic":"other"}`); m["has_token"] != true {
		t.Error("the token went with a change of the topic")
	}
	if _, m := post(t, ts.URL+"/opens1/notify", `{"server":"http://192.168.77.7"}`); m["has_token"] != false {
		t.Error("the token would be sent to another server")
	}
	if b, _ := os.ReadFile(srv.notify.path); strings.Contains(string(b), "tk_secret") {
		t.Error("the token is still in the file")
	}

	before := srv.notify.config()
	for _, bad := range []string{`{"topic":"a b"}`, `{"topic":"","enabled":true}`, `{"server":"http://8.8.8.8"}`, `{"token":"a\nb"}`, `{`} {
		if code, _ := post(t, ts.URL+"/opens1/notify", bad); code != http.StatusBadRequest {
			t.Errorf("%s: %d", bad, code)
		}
	}
	if srv.notify.config() != before {
		t.Error("a change that was refused was made in part")
	}
}

func TestAnswersOfTheServerAreExplained(t *testing.T) {
	for _, c := range []struct {
		code       int
		body, want string
	}{
		{200, `{"id":"x"}`, ""},
		{200, `<html>`, "not an ntfy server"},
		{403, `{"error":"forbidden"}`, "token"},
		{302, ``, "another address"},
		{429, `{"error":"limit reached"}`, "limit reached"},
		{502, ``, "502"},
	} {
		err := ntfyAnswer(c.code, []byte(c.body))
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%d %s: %v", c.code, c.body, err)
		}
	}
}

// Only a pause nobody asked for is news.
func TestAPrintThatPausesByItselfIsToldOnce(t *testing.T) {
	srv, eng, _ := newTestServer(t, aceStatus(""))
	f := newFakeNtfy(t)
	notifyTo(t, srv.notify, f.URL, false)
	now := time.Now()
	look := func(state string, seconds int) {
		t.Helper()
		// Both, or the next look at the engine would bring the state from before back.
		setPrintState(srv, eng, map[string]any{"state": state, "filename": "part.gcode", "message": ""}, map[string]any{})
		for range seconds {
			now = now.Add(time.Second)
			srv.tickPause(now)
		}
	}
	sent := func() int {
		waitFor(t, "the queue", func() bool { return quiet(srv.notify) })
		return strings.Count(f.titles(), "paused")
	}

	look("paused", 20) // Open S1 was started while the print waited
	look("printing", 3)
	look("paused", pauseSettled-1)
	look("printing", 3)
	if n := sent(); n != 0 {
		t.Fatalf("%d messages before anything happened", n)
	}
	look("paused", 60)
	if n := sent(); n != 1 {
		t.Fatalf("%d messages about one pause", n)
	}
	if srv.notices.next(false) != nil {
		t.Error("the screens show it anyway and need no message")
	}
	look("printing", 3)
	_ = srv.klipper.RunGcode("PAUSE")
	now = time.Now()
	look("paused", 60)
	if n := sent(); n != 1 {
		t.Error("a pause the user asked for was told")
	}
	look("printing", 3)
	look("paused", 60)
	if n := sent(); n != 2 {
		t.Errorf("%d messages after the next pause", n)
	}
}

// The page must not wipe the saved token when something else is changed.
func TestTheWebPageKeepsTheToken(t *testing.T) {
	app := webSource(t, "app.js")
	runJS(t, `
const els = {};
const document = { getElementById: id => els[id] ??= { value: '', checked: false } };
const toast = () => {};
const sent = [];
const apiPost = async (url, body) => { sent.push([url, body]); return { enabled: true, service: 'ntfy', server: 'http://192.168.1.20', topic: 'p', has_token: true, last_error: '' }; };
let notifySaved = {};
`+jsFunction(t, app, "function showNotifyService() {")+jsFunction(t, app, "function showNotify(d) {")+jsFunction(t, app, "async function saveNotify(test) {")+`
(async () => {
  await saveNotify(false);
  if (sent.length !== 1 || 'token' in sent[0][1]) throw new Error('saved: ' + JSON.stringify(sent));
  els.notifyToken.value = 'tk_1';
  await saveNotify(true);
  if (sent[1][1].token !== 'tk_1' || sent[2][0] !== '/opens1/notify/test') throw new Error('test: ' + JSON.stringify(sent));
  if (els.notifyToken.value !== '') throw new Error('the token stays in the field');
  if (els.notifyNoTokenRow.hidden || !els.notifyToken.placeholder.startsWith('Saved')) throw new Error('a saved token is not shown');
  els.notifyService.value = 'homeassistant';
  showNotifyService();
  if (els.notifyToken.placeholder.startsWith('Saved') || !els.notifyTopic.hidden) throw new Error('the token of ntfy is offered as a webhook');
  els.notifyService.value = 'ntfy';
  els.notifyNoToken.checked = true;
  await saveNotify(false);
  if (sent[3][1].token !== '') throw new Error('not removed: ' + JSON.stringify(sent[3]));
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// Told when the part begins: not while the printer heats and levels, not at the purge line, and
// not again after a pause.
func TestTheFirstLayerIsToldOnce(t *testing.T) {
	srv, eng, _ := newPreviewServer(t, aceStatus(""))
	writeGcode(t, eng, "box.gcode", boxGcode(4))
	for srv.preview.bakeNext(t.Context()) {
	}
	in, ok := srv.preview.Info(srv.preview.KeyFor("box.gcode"))
	if !ok || in.FirstPos <= 0 {
		t.Fatalf("no preview: %+v", in)
	}
	f := newFakeNtfy(t)
	notifyTo(t, srv.notify, f.URL, true) // it has a switch of its own
	at := func(state, file string, used, layer, layers float64, pos int64) int {
		t.Helper()
		setPrintState(srv, eng, map[string]any{"state": state, "filename": file, "filament_used": used},
			map[string]any{"current_layer": layer, "total_layer": layers, "file_position": float64(pos)})
		srv.tickFirstLayer()
		srv.tickFirstLayer()
		waitFor(t, "the queue", func() bool { return quiet(srv.notify) })
		return strings.Count(f.titles(), "The first layer begins")
	}
	for _, c := range []struct {
		what, state, file   string
		used, layer, layers float64
		pos                 int64
		want                int
	}{
		{"Open S1 was started in the middle of a print", "printing", "box.gcode", 5, 1, 4, 1e9, 0},
		{"idle", "standby", "", 0, 0, 0, 0, 0},
		{"a job of Open S1 itself", "printing", ownJobFile, 5, 1, 4, 1e9, 0},
		{"leveling", "leveling", "box.gcode", 0, 0, 4, 10, 0},
		{"heating", "printing", "box.gcode", 0, 1, 4, 1e9, 0},
		{"purge line", "printing", "box.gcode", 5, 1, 4, in.FirstPos - 1, 0},
		{"the part", "printing", "box.gcode", 6, 1, 4, in.FirstPos, 1},
		{"a pause", "paused", "box.gcode", 7, 1, 4, 1e9, 1},
		{"going on", "printing", "box.gcode", 8, 1, 4, 1e9, 1},
		{"finished", "complete", "box.gcode", 9, 4, 4, 1e9, 1},
		{"continued after a power cut", "printing", "box.gcode", 5, 3, 4, 1e9, 1},
		{"finished again", "complete", "box.gcode", 9, 4, 4, 1e9, 1},
		{"a file without layer marks", "printing", "box.gcode", 5, 0, 0, in.FirstPos, 2},
		{"idle again", "standby", "", 0, 0, 0, 0, 2},
		{"a file without a preview", "printing", "other.gcode", 5, 1, 4, 10, 3},
	} {
		if got := at(c.state, c.file, c.used, c.layer, c.layers, c.pos); got != c.want {
			t.Fatalf("%s: %d messages, not %d", c.what, got, c.want)
		}
	}
	off := false
	if err := srv.notify.update(notifyPatch{FirstLayer: &off}); err != nil {
		t.Fatal(err)
	}
	at("standby", "", 0, 0, 0, 0)
	if at("printing", "box.gcode", 5, 1, 4, 1e9) != 3 {
		t.Error("told although it is switched off")
	}
	if NewNotifier(filepath.Dir(srv.notify.path)).config().FirstLayer || !NewNotifier(t.TempDir()).config().FirstLayer {
		t.Error("the switch is on at first, and off stays off after a restart")
	}
}

// A picture comes with a message about a print. Whatever goes wrong with it, the words arrive.
func TestAPictureComesWithAMessageAboutAPrint(t *testing.T) {
	srv, _, ts := newTestServer(t, aceStatus(""))
	n := srv.notify
	var mu sync.Mutex
	var log []string
	refuse := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodPut {
			q := r.URL.Query()
			if refuse {
				log = append(log, "refused")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":40014,"error":"invalid request: attachments not allowed"}`))
				return
			}
			log = append(log, r.URL.Path+" "+q.Get("title")+" "+q.Get("message")+" "+string(body))
		} else {
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			log = append(log, "text "+toString(m["title"]))
		}
		_, _ = w.Write([]byte(`{"id":"x"}`))
	}))
	defer server.Close()
	expect := func(what, want string) {
		t.Helper()
		waitFor(t, "the queue", func() bool { return quiet(n) })
		mu.Lock()
		defer mu.Unlock()
		if got := strings.Join(log, ", "); got != want {
			t.Errorf("%s: %q, not %q", what, got, want)
		}
		log = nil
	}
	var broken error
	taken := 0
	n.camera = func() ([]byte, error) { taken++; return []byte("JPG"), broken }
	about := Notice{Title: "Print finished", Text: "Größe 20°C & more is done.", OK: true, Print: true}

	n.push(about)
	expect("switched off", "")
	notifyTo(t, n, server.URL, false)
	n.push(Notice{Title: "Preheated", OK: true})
	expect("not about a print", "text Preheated")
	if taken != 0 {
		t.Error("the camera was woken for nothing")
	}
	n.push(about)
	expect("about a print", "/printer Print finished Größe 20°C & more is done. JPG")

	refuse = true
	n.push(about)
	expect("a server without pictures", "refused, text Print finished")
	if st := n.status(); st["last_error"] != "" || !strings.Contains(toString(st["note"]), "picture") {
		t.Errorf("%v", st)
	}
	if code, m := post(t, ts.URL+"/opens1/notify/test", ""); code != http.StatusOK || m["note"] == "" {
		t.Errorf("the test does not say it: %d %v", code, m)
	}
	expect("the test", "refused, text Test from Open S1")

	broken = errors.New("no camera")
	n.push(about)
	expect("a camera that does not answer", "text Print finished")

	off := false
	taken = 0
	if err := n.update(notifyPatch{Picture: &off}); err != nil {
		t.Fatal(err)
	}
	n.push(about)
	expect("pictures switched off", "text Print finished")
	if taken != 0 {
		t.Error("a picture was taken although they are switched off")
	}
}

// The printer's page has no https, and browsers keep the clipboard from such pages.
func TestHelpCanBeCopiedWithoutHttps(t *testing.T) {
	runJS(t, `
const el = { textContent: 'docker run' }, btn = { textContent: 'Copy' };
let selected = null, works = true;
const document = { getElementById: () => el, execCommand: c => c === 'copy' && selected === el && works };
const getSelection = () => ({ selectAllChildren: e => { selected = e; } });
const setTimeout = () => {};
Object.defineProperty(globalThis, 'navigator', { value: {}, configurable: true });
`+jsFunction(t, webSource(t, "app.js"), "async function copyHelp(id, btn) {")+`
(async () => {
  await copyHelp('x', btn);
  if (btn.textContent !== 'Copied') throw new Error('without a clipboard: ' + btn.textContent);
  works = false;
  await copyHelp('x', btn);
  if (!btn.textContent.includes('Ctrl+C')) throw new Error('not said: ' + btn.textContent);
})().catch(e => { console.error(e); process.exit(1); });
`)
}

// A message that comes right after another stays its full time, a long one longer.
func TestAMessageOnThePageCanBeRead(t *testing.T) {
	runJS(t, `
let shown = false, next = 0;
const timers = new Map();
const el = { classList: { add() { shown = true; }, remove() { shown = false; } } };
const document = { getElementById: () => el };
const setTimeout = (fn, ms) => { timers.set(++next, { fn, ms }); return next; };
const clearTimeout = id => timers.delete(id);
let toastTimer = 0;
`+jsFunction(t, webSource(t, "app.js"), "function toast(msg) {")+`
toast('Sending');
toast('x'.repeat(100));
if (timers.size !== 1) throw new Error('the timer of the message before still runs');
const [last] = timers.values();
if (last.ms < 6000) throw new Error('100 letters in ' + last.ms + ' ms');
last.fn();
if (shown) throw new Error('it never goes');
`)
}

func TestMessagesGoToHomeAssistant(t *testing.T) {
	srv, _, ts := newTestServer(t, aceStatus(""))
	var mu sync.Mutex
	var got []map[string]any
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.EscapedPath() == "/api/webhook/a%2Fb" && r.Header.Get("Authorization") == "" {
			got = append(got, m)
		}
	}))
	defer ha.Close()
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(got) }

	if code, _ := post(t, ts.URL+"/opens1/notify", `{"service":"homeassistant","server":"`+ha.URL+`","enabled":true}`); code != http.StatusBadRequest {
		t.Errorf("switched on without a webhook: %d", code)
	}
	if code, m := post(t, ts.URL+"/opens1/notify", `{"service":"homeassistant","server":"`+ha.URL+`","token":"a/b","enabled":true}`); code != http.StatusOK || m["service"] != serviceHA {
		t.Fatalf("%d %v", code, m)
	}
	srv.notify.camera = func() ([]byte, error) { return []byte("JPG"), nil }
	srv.notices.add(Notice{Title: "The print stopped", Text: "Why.", Print: true})
	waitFor(t, "the message", func() bool { return count() == 1 })
	if m := got[0]; m["title"] != "The print stopped" || m["message"] != "Why." || m["problem"] != true || m["print"] != true {
		t.Errorf("%v", m)
	}
	if getLocalIP() != "" && !strings.Contains(toString(got[0]["image"]), notifyPicturePath+"?t=") {
		t.Errorf("no address of the picture: %v", got[0])
	}
	if res, err := http.Get(ts.URL + notifyPicturePath); err != nil {
		t.Error(err)
	} else {
		if b, _ := io.ReadAll(res.Body); string(b) != "JPG" {
			t.Errorf("the picture: %d %q", res.StatusCode, b)
		}
		res.Body.Close()
	}
	if code, m := post(t, ts.URL+"/opens1/notify/test", ""); code != http.StatusOK || count() != 2 {
		t.Errorf("a test message: %d %v", code, m)
	}

	// The whole address, as Home Assistant and its users pass it around.
	if _, m := post(t, ts.URL+"/opens1/notify", `{"server":" `+ha.URL+`/api/webhook/a%2Fb/ "}`); m["server"] != ha.URL || srv.notify.config().Token != "a/b" {
		t.Errorf("the whole address: %v, ID %q", m, srv.notify.config().Token)
	}
	if code, _ := post(t, ts.URL+"/opens1/notify", `{"server":"`+ha.URL+`/lovelace"}`); code != http.StatusBadRequest {
		t.Errorf("some other page of it: %d", code)
	}

	// The ID of a webhook must not go to an ntfy server as its token.
	if _, m := post(t, ts.URL+"/opens1/notify", `{"service":"ntfy","topic":"printer"}`); m["has_token"] != false || m["service"] != serviceNtfy {
		t.Errorf("after a change of the service: %v", m)
	}
	if code, _ := post(t, ts.URL+"/opens1/notify", `{"service":"pigeon"}`); code != http.StatusBadRequest {
		t.Errorf("an unknown service: %d", code)
	}

	for code, want := range map[int]string{200: "", 302: "another address", 404: "not Home Assistant", 405: "POST", 500: "500"} {
		if err := haAnswer(code, nil); (err == nil) != (want == "") || (err != nil && !strings.Contains(err.Error(), want)) {
			t.Errorf("%d: %v", code, err)
		}
	}
	if haAnswer(200, []byte("<html>")) == nil {
		t.Error("any web page passes for Home Assistant")
	}
}

// Settings saved before there was a choice are for ntfy.
func TestSettingsWithoutAServiceAreForNtfy(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "notify.json"), []byte(`{"enabled":true,"server":"http://192.168.1.20","topic":"printer","token":"tk_1"}`), 0o644)
	n := NewNotifier(dir)
	same := serviceNtfy
	if err := n.update(notifyPatch{Service: &same}); err != nil || n.config().Token != "tk_1" {
		t.Errorf("%v %+v", err, n.config())
	}
}

// ownCert makes a certificate nobody vouches for, as home servers have.
func ownCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), DNSNames: []string{"*.example.org"}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// A certificate is accepted when the user says so, only that one, and only for that server.
func TestAServerWithItsOwnCertificate(t *testing.T) {
	srv, _, ts := newTestServer(t, aceStatus(""))
	var mu sync.Mutex
	current, got := ownCert(t), 0
	ha := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { mu.Lock(); got++; mu.Unlock() }))
	ha.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		mu.Lock()
		defer mu.Unlock()
		return &tls.Config{Certificates: []tls.Certificate{current}}, nil
	}}
	ha.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	ha.StartTLS()
	defer ha.Close()
	set := func(body string) map[string]any {
		t.Helper()
		code, m := post(t, ts.URL+"/opens1/notify", body)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %v", body, code, m)
		}
		return m
	}
	test := func() string {
		t.Helper()
		mu.Lock()
		before := got
		mu.Unlock()
		code, m := post(t, ts.URL+"/opens1/notify/test", "")
		mu.Lock()
		defer mu.Unlock()
		if code == http.StatusOK && got == before+1 {
			return ""
		}
		if got != before {
			t.Error("refused, and the message with its ID went out all the same")
		}
		e, _ := m["error"].(map[string]any)
		return toString(e["message"])
	}

	if m := set(`{"service":"homeassistant","server":"` + ha.URL + `","token":"x","enabled":true}`); m["own_cert"] != false {
		t.Errorf("accepted without being asked: %v", m)
	}
	if e := test(); !strings.Contains(e, "own certificate") {
		t.Errorf("not accepted yet: %q", e)
	}
	if _, m := post(t, ts.URL+"/opens1/notify/test", ""); m["ask_for_own_cert"] != true {
		t.Errorf("the page does not know that it can be accepted: %v", m)
	}
	if m := set(`{"own_cert":true}`); m["own_cert"] != true {
		t.Errorf("%v", m)
	}
	if e := test(); e != "" {
		t.Errorf("accepted: %q", e)
	}
	if c := NewNotifier(filepath.Dir(srv.notify.path)).config(); c.Cert == "" || c.Cert != srv.notify.config().Cert {
		t.Error("forgotten after a restart")
	}

	// Another certificate: somebody in between, or a new one. Saving something else is no consent.
	mu.Lock()
	current = ownCert(t)
	mu.Unlock()
	set(`{"own_cert":true,"problems_only":true}`)
	if e := test(); !strings.Contains(e, "another certificate") {
		t.Errorf("another certificate: %q", e)
	}
	set(`{"own_cert":false}`)
	set(`{"own_cert":true}`)
	if e := test(); e != "" {
		t.Errorf("accepted anew: %q", e)
	}

	// It counts for this server only.
	if m := set(`{"server":"https://192.168.77.7","token":"x"}`); m["own_cert"] != false {
		t.Error("the certificate went along to another server")
	}
	if m := set(`{"server":"http://192.168.77.7","token":"x","own_cert":true}`); m["own_cert"] != false {
		t.Error("a certificate without https")
	}
	ha.Close()
	if code, _ := post(t, ts.URL+"/opens1/notify", `{"server":"`+ha.URL+`","own_cert":true}`); code != http.StatusBadRequest {
		t.Errorf("a server that is away has no certificate to accept: %d", code)
	}
}

// The help shows the ID that is in the form: two that differ are what goes wrong most easily.
func TestTheHelpAndTheFormHaveTheSameWebhook(t *testing.T) {
	app := webSource(t, "app.js")
	runJS(t, `
const els = {};
const document = { getElementById: id => els[id] ??= { value: '', textContent: '', showModal() {} } };
let notifySaved = {};
const printerIP = '192.168.1.50';
`+jsFunction(t, app, "function openNotifyHelp() {")+jsFunction(t, app, "function newWebhookId() {")+jsFunction(t, app, "function showWebhookId() {")+`
const el = id => document.getElementById(id);
const need = (ok, what) => { if (!ok) throw new Error(what + ': ' + JSON.stringify(els)); };
el('notifyService').value = 'ntfy';
openNotifyHelp();
need(el('notifyToken').value === '' && el('notifyHelpHA').hidden && !el('notifyHelpNtfy').hidden, 'ntfy');
el('notifyService').value = 'homeassistant';
openNotifyHelp();
const first = el('notifyToken').value;
need(el('notifyHelpCamera').textContent === 'camera.192_168_1_50' && el('notifyHelpPicture').textContent === 'http://192.168.1.50/opens1/notify/picture.jpg', 'the camera');
need(/^open-s1-[0-9a-f]{32}$/.test(first) && el('notifyHelpId').textContent === first && !el('notifyHelpHA').hidden, 'a new one');
openNotifyHelp();
need(el('notifyToken').value === first, 'replaced on the second look');
el('notifyToken').value = '';
notifySaved = { has_token: true, service: 'homeassistant' };
openNotifyHelp();
need(el('notifyToken').value === '' && el('notifyHelpId').textContent === 'the-id-you-saved', 'a saved one was replaced');
newWebhookId();
need(el('notifyToken').value !== first && el('notifyHelpId').textContent === el('notifyToken').value, 'on request');
`)
}

// Home Assistant asks for a picture when its camera is set up and after a restart of the printer.
func TestThereIsAPictureBeforeTheFirstMessage(t *testing.T) {
	srv, _, ts := newTestServer(t, aceStatus(""))
	get := func() (int, string) {
		t.Helper()
		res, err := http.Get(ts.URL + notifyPicturePath)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, _ := get(); code != http.StatusServiceUnavailable {
		t.Errorf("without a camera: %d", code)
	}
	srv.notify.camera = func() ([]byte, error) { return []byte("NOW"), nil }
	if code, b := get(); code != http.StatusOK || b != "NOW" {
		t.Errorf("before the first message: %d %q", code, b)
	}
	srv.notify.shown = []byte("SENT")
	if _, b := get(); b != "SENT" {
		t.Errorf("not the picture that was sent: %q", b)
	}
}

func TestTheHelpAndTheGuideHaveTheSameAutomation(t *testing.T) {
	_, rest, ok := strings.Cut(webSource(t, "index.html"), `<pre id="notifyHelpYaml">`)
	help, _, _ := strings.Cut(rest, "</pre>")
	help = strings.NewReplacer(`<span id="notifyHelpId"></span>`, "choose-a-long-random-id", `<span id="notifyHelpCamera"></span>`, "camera.192_168_1_50").Replace(help)
	b, err := os.ReadFile("docs/INSTALL.md")
	guide := strings.ReplaceAll(string(b), "\r\n", "\n")
	if err != nil || !ok || !strings.Contains(guide, "```yaml\n"+strings.TrimSpace(html.UnescapeString(help))+"\n```") {
		t.Errorf("they differ (%v)", err)
	}
}
