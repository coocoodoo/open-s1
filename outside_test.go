package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// publicServer stands in for the server on the internet: it takes the printer's line, tells it an
// address, and passes on what the test asks for.
type publicServer struct {
	t      *testing.T
	ln     net.Listener
	mu     sync.Mutex
	conn   *ssh.ServerConn
	lines  int
	user   string
	bound  forwardRequest
	signer ssh.Signer
	say    string
	term   io.Writer
}

func newPublicServer(t *testing.T) *publicServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &publicServer{t: t, ln: ln, signer: newSigner(t), say: "Welcome, see https://admin.localhost.run/ and https://localhost.run/docs/\r\nab12cd.lhr.life tunneled with tls termination, https://ab12cd.lhr.life\r\n"}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close(); p.hangUp() })
	return p
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (p *publicServer) serve(c net.Conn) {
	p.mu.Lock()
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(p.signer)
	p.mu.Unlock()
	conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	p.mu.Lock()
	p.conn, p.user = conn, conn.User()
	p.lines++
	p.mu.Unlock()
	go func() {
		for r := range reqs {
			if r.Type == "tcpip-forward" {
				p.mu.Lock()
				_ = ssh.Unmarshal(r.Payload, &p.bound)
				p.mu.Unlock()
			}
			_ = r.Reply(true, nil)
		}
	}()
	for ch := range chans {
		if ch.ChannelType() != "session" {
			_ = ch.Reject(ssh.UnknownChannelType, "")
			continue
		}
		s, rs, _ := ch.Accept()
		go func() {
			for r := range rs {
				_ = r.Reply(true, nil)
				if r.Type == "shell" {
					p.mu.Lock()
					p.term = s
					_, _ = io.WriteString(s, p.say)
					p.mu.Unlock()
				}
			}
		}()
	}
}

func (p *publicServer) hangUp() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != nil {
		p.conn.Close()
	}
}

func (p *publicServer) count() int { p.mu.Lock(); defer p.mu.Unlock(); return p.lines }

type sshConn struct {
	ssh.Channel
}

func (sshConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (sshConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (sshConn) SetDeadline(time.Time) error      { return nil }
func (sshConn) SetReadDeadline(time.Time) error  { return nil }
func (sshConn) SetWriteDeadline(time.Time) error { return nil }

// client is a browser on the internet.
func (p *publicServer) client() *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		p.mu.Lock()
		conn, bound := p.conn, p.bound
		p.mu.Unlock()
		// It claims to be the printer itself. That must not open anything.
		ch, reqs, err := conn.OpenChannel("forwarded-tcpip", ssh.Marshal(&struct {
			Addr   string
			Port   uint32
			Origin string
			From   uint32
		}{bound.Addr, bound.Port, "127.0.0.1", 40000}))
		if err != nil {
			return nil, err
		}
		go ssh.DiscardRequests(reqs)
		return sshConn{ch}, nil
	}}}
}

func openDoor(t *testing.T) (*OpenS1Server, *fakeEngine, *publicServer, string) {
	t.Helper()
	srv, eng, home := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	p := newPublicServer(t)
	oldDial, oldAlive, oldWaits := outsideDialTCP, outsideAlive, outsideWaits
	outsideAlive, outsideWaits = 50*time.Millisecond, []time.Duration{20 * time.Millisecond}
	outsideDialTCP = func(_ context.Context, addr string) (net.Conn, error) {
		if addr != "localhost.run:22" && addr != "ssh.example.com:2222" {
			return nil, fmt.Errorf("who is %s?", addr)
		}
		return net.Dial("tcp", p.ln.Addr().String())
	}
	mux := http.NewServeMux()
	srv.registerAllRoutes(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "the page") })
	srv.outside.handler = mux
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { srv.outside.run(ctx); close(ended) }()
	t.Cleanup(func() {
		cancel()
		<-ended
		outsideDialTCP, outsideAlive, outsideWaits = oldDial, oldAlive, oldWaits
	})
	return srv, eng, p, home.URL
}

func TestTheWayFromOutside(t *testing.T) {
	srv, _, p, home := openDoor(t)
	if code, m := post(t, home+"/opens1/outside", `{"on":true}`); code != 409 || !strings.Contains(fmt.Sprint(m), "password") {
		t.Fatalf("opened without a password: %d %v", code, m)
	}
	if err := srv.auth.set("correct horse"); err != nil {
		t.Fatal(err)
	}
	if code, m := post(t, home+"/opens1/outside", `{"on":true}`); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	const at = "https://ab12cd.lhr.life"
	waitFor(t, "the address", func() bool { a, _ := srv.outside.state(); return a == at })
	if p.user != "nokey" || p.bound.Port != 80 {
		t.Errorf("user %q, port %d", p.user, p.bound.Port)
	}

	c := p.client()
	cookie := ""
	ask := func(method, path, origin, body string, head ...string) (int, string, http.Header) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://ab12cd.lhr.life"+path, strings.NewReader(body))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if cookie != "" {
			req.Header.Set("Cookie", sessionName+"="+cookie)
		}
		for i := 0; i+1 < len(head); i += 2 {
			req.Header.Set(head[i], head[i+1])
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b), res.Header
	}
	if code, b, _ := ask("GET", "/", "", ""); code != 200 || b != "the page" {
		t.Errorf("the page: %d %q", code, b)
	}
	if code, _, _ := ask("GET", "/opens1/state", "", ""); code != 401 {
		t.Errorf("the printer's state without the password: %d", code)
	}
	if code, _, _ := ask("GET", "/opens1/state", "", "", "X-Api-Key", srv.auth.key()); code != 401 {
		t.Errorf("the key for programs opens it: %d", code)
	}
	if code, _, _ := ask("POST", "/opens1/auth/login", "https://evil.example.com", `{"password":"correct horse"}`); code != 403 {
		t.Errorf("another website logs in: %d", code)
	}
	if code, _, _ := ask("POST", "/opens1/auth/login", "", `{"password":"correct horse"}`); code != 403 {
		t.Errorf("a request that does not say where it comes from: %d", code)
	}
	if code, _, _ := ask("POST", "/opens1/auth/login", at, `{"password":"wrong"}`); code != 403 {
		t.Errorf("a wrong password: %d", code)
	}
	code, _, h := ask("POST", "/opens1/auth/login", at, `{"password":"correct horse"}`)
	set := h.Get("Set-Cookie")
	if code != 200 || !strings.Contains(set, "Secure") || !strings.Contains(set, "HttpOnly") {
		t.Fatalf("login %d, cookie %q", code, set)
	}
	cookie, _, _ = strings.Cut(strings.TrimPrefix(set, sessionName+"="), ";")
	if code, b, _ := ask("GET", "/opens1/state", "", ""); code != 200 || !strings.Contains(b, "{") {
		t.Errorf("with the password: %d", code)
	}
	if code, _, _ := ask("POST", "/opens1/settings", at, `{"timelapse_enabled":true,"update_mode":"auto","failure_ai":"http://192.168.1.9"}`); code != 200 || !srv.settings.Get().TimelapseEnabled ||
		srv.settings.Get().UpdateMode != updatesOff || srv.settings.Get().FailureAI != "" {
		t.Errorf("a setting: %d", code)
	}
	if code, _, _ := ask("POST", "/opens1/settings", "http://192.168.1.5", `{"timelapse_enabled":false}`); code != 403 {
		t.Errorf("a page that says it is at home: %d", code)
	}
	if code, b, _ := ask("GET", "/opens1/auth", "", ""); code != 200 || strings.Contains(b, srv.auth.key()) || !strings.Contains(b, `"outside":true`) {
		t.Errorf("%d %s", code, b)
	}
	if code, b, _ := ask("GET", "/opens1/outside", "", ""); code != 200 || strings.Contains(b, "server") {
		t.Errorf("%d %s", code, b)
	}
	for _, path := range []string{"/opens1/auth/password", "/opens1/backup", "/opens1/config", "/opens1/ota/bundle", "/opens1/ota/token", "/opens1/engine/use", "/opens1/update",
		"/opens1/outside", "/opens1/screen/lock", "/opens1/screen/tap", "/opens1/wifi/connect", "/opens1/notify", "/machine/reboot", "/opens1/restore-stock", "/printer/firmware_restart"} {
		if code, b, _ := ask("POST", path, at, `{}`); code != 403 || !strings.Contains(b, "at home") {
			t.Errorf("POST %s from outside: %d %s", path, code, b)
		}
	}
	for _, path := range []string{"/opens1/backup", "/opens1/config", "/opens1/logs", "/websocket", "/opens1/notify", "/opens1/ota/token", "/opens1/screen.png"} {
		if code, _, _ := ask("GET", path, "", ""); code != 403 {
			t.Errorf("GET %s from outside: %d", path, code)
		}
	}
	// A way round by spelling the path in another way.
	for _, path := range []string{"/opens1//config", "/opens1/./config", "/opens1/x/../config", "//opens1/config", "/opens1/config/"} {
		if code, b, _ := ask("GET", path, "", ""); code == 200 && b != "the page" {
			t.Errorf("GET %s: %d %.80s", path, code, b)
		}
	}

	// Guessing ends after a few tries, whatever address it claims to come from.
	old := cookie
	cookie = ""
	last := ""
	for i := 0; i < authTries+1; i++ {
		_, last, _ = ask("POST", "/opens1/auth/login", at, `{"password":"guess"}`, "X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i))
	}
	if !strings.Contains(last, "too many") && !strings.Contains(last, "Too many") {
		t.Errorf("guessing goes on: %s", last)
	}
	if code, _ := post(t, home+"/opens1/auth/login", `{"password":"correct horse"}`); code != 200 {
		t.Errorf("somebody outside locks out those at home: %d", code)
	}
	cookie = old

	// The line breaks: the printer calls again, and the address may be another one.
	p.mu.Lock()
	p.say = "zz99.lhr.life tunneled with tls termination, https://zz99.lhr.life\r\n"
	p.mu.Unlock()
	p.hangUp()
	waitFor(t, "the new address", func() bool { a, _ := srv.outside.state(); return a == "https://zz99.lhr.life" })
	if p.count() < 2 {
		t.Error("no second line")
	}
	// While the line is up the server can change it as well.
	p.mu.Lock()
	_, _ = io.WriteString(p.term, "yy88.lhr.life tunneled with tls termination, https://yy88.lhr.life\r\n")
	p.mu.Unlock()
	waitFor(t, "the changed address", func() bool { a, _ := srv.outside.state(); return a == "https://yy88.lhr.life" })

	// No password any more: the door closes for good.
	if code, m := post(t, home+"/opens1/auth/password", `{"old":"correct horse","new":""}`); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	waitFor(t, "the end of the line", func() bool { a, _ := srv.outside.state(); return a == "" })
	if srv.outside.config().On {
		t.Error("it would open again with the next password")
	}
}

func TestAnotherServerThanTheFirstTime(t *testing.T) {
	srv, _, p, _ := openDoor(t)
	on, off := true, false
	if err := srv.auth.set("correct horse"); err != nil {
		t.Fatal(err)
	}
	if err := srv.outside.update(outsidePatch{On: &on}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the address", func() bool { a, _ := srv.outside.state(); return a != "" })
	p.mu.Lock()
	p.signer = newSigner(t)
	p.mu.Unlock()
	p.hangUp()
	waitFor(t, "the refusal", func() bool { a, why := srv.outside.state(); return a == "" && strings.Contains(why, "another key") })
	if err := srv.outside.update(outsidePatch{ForgetHost: true}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new server", func() bool { a, _ := srv.outside.state(); return a != "" })
	if err := srv.outside.update(outsidePatch{On: &off}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the end", func() bool { a, _ := srv.outside.state(); return a == "" })
}

func TestAnOwnServerOutside(t *testing.T) {
	srv, _, p, _ := openDoor(t)
	if err := srv.auth.set("correct horse"); err != nil {
		t.Fatal(err)
	}
	on := true
	text := func(s string) *string { return &s }
	for _, bad := range []outsidePatch{
		{On: &on, Server: text("ssh.example.com:2222")},
		{On: &on, Server: text("ssh.example.com:2222"), User: text("me; rm"), Address: text("https://p.example.com")},
		{On: &on, Server: text("ssh.example.com:2222"), User: text("me"), Address: text("ftp://p.example.com")},
		{On: &on, Server: text("-oProxyCommand=x"), User: text("me"), Address: text("https://p.example.com")},
	} {
		if srv.outside.update(bad) == nil {
			t.Errorf("taken: %+v", bad)
		}
	}
	if err := srv.outside.update(outsidePatch{On: &on, Server: text("ssh.example.com:2222"), User: text("me"), Address: text("p.example.com/")}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the line", func() bool { a, _ := srv.outside.state(); return a == "https://p.example.com" })
	if p.user != "me" || p.bound.Port != ownServerPort {
		t.Errorf("user %q, port %d", p.user, p.bound.Port)
	}
	if key := srv.outside.publicKey(); !strings.HasPrefix(key, "ssh-ed25519 ") {
		t.Errorf("key %q", key)
	}
}

func TestTheAddressIsFoundInTheText(t *testing.T) {
	for line, want := range map[string]string{
		"b2.lhr.life tunneled with tls termination, https://b2.lhr.life":              "https://b2.lhr.life",
		"your url is https://0a1b2c3d.localhost.run":                                  "https://0a1b2c3d.localhost.run",
		"To set up and manage custom domains go to https://admin.localhost.run/":      "",
		"More details on custom domains at https://localhost.run/docs/custom-domains": "",
		"https://twitter.com/localhost_run":                                           "",
	} {
		if got := pageAddress(line); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}

// readQR reads a code without errors in it, as a phone does: the format, the mask, then the bytes.
func readQR(q *qrCode) (string, error) {
	n := q.size
	word := 0
	for i := 0; i <= 5; i++ {
		if q.at(8, i) {
			word |= 1 << i
		}
	}
	for i, p := range [][2]int{{8, 7}, {8, 8}, {7, 8}} {
		if q.at(p[0], p[1]) {
			word |= 1 << (6 + i)
		}
	}
	for i := 9; i < 15; i++ {
		if q.at(14-i, 8) {
			word |= 1 << i
		}
	}
	word ^= 0x5412
	if word>>13 != 0 {
		return "", fmt.Errorf("level %d", word>>13)
	}
	c := &qrCode{size: n, black: append([]bool(nil), q.black...), fixed: q.fixed}
	c.mask(word >> 10 & 7)
	version := (n - 17) / 4
	b := qrBlocks[version-1]
	blocks := b[1] + b[3]
	total := b[1]*b[2] + b[3]*b[4]
	var bits []bool
	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for v := 0; v < n; v++ {
			y := v
			if (right+1)&2 == 0 {
				y = n - 1 - v
			}
			for x := right; x > right-2; x-- {
				if !c.fixed[y*n+x] {
					bits = append(bits, c.at(x, y))
				}
			}
		}
	}
	stream := make([]byte, len(bits)/8)
	for i := range stream {
		for k := 0; k < 8; k++ {
			if bits[i*8+k] {
				stream[i] |= 0x80 >> k
			}
		}
	}
	parts := make([][]byte, blocks)
	at := 0
	for i := 0; i < max(b[2], b[4]); i++ {
		for k := range parts {
			long := b[2]
			if k >= b[1] {
				long = b[4]
			}
			if i < long {
				parts[k] = append(parts[k], stream[at])
				at++
			}
		}
	}
	if at != total {
		return "", fmt.Errorf("%d bytes, not %d", at, total)
	}
	for i := 0; i < b[0]; i++ {
		for k := range parts {
			parts[k] = append(parts[k], stream[at])
			at++
		}
	}
	var data []byte
	for _, p := range parts {
		for i := 0; i < b[0]; i++ { // every block divides without a rest
			var sum byte
			for _, v := range p {
				sum = qrMul(sum, qrExp[i]) ^ v
			}
			if sum != 0 {
				return "", fmt.Errorf("the correction bytes do not fit")
			}
		}
		data = append(data, p[:len(p)-b[0]]...)
	}
	r := bufio.NewReader(strings.NewReader(string(data)))
	pos := 0
	take := func(k int) (v int) {
		for ; k > 0; k-- {
			v = v<<1 | int(data[pos/8]>>(7-pos%8)&1)
			pos++
		}
		return v
	}
	_ = r
	if kind := take(4); kind != 4 {
		return "", fmt.Errorf("kind %d", kind)
	}
	size := 8
	if version >= 10 {
		size = 16
	}
	out := make([]byte, take(size))
	for i := range out {
		out[i] = byte(take(8))
	}
	return string(out), nil
}

func TestQRCodes(t *testing.T) {
	for n := 1; n <= 213; n++ {
		text := ("http://192.168.1.50/" + strings.Repeat("aB3-._", 40))[:n]
		q, err := makeQR(text)
		if err != nil {
			t.Fatalf("%d letters: %v", n, err)
		}
		if got, err := readQR(q); err != nil || got != text {
			t.Fatalf("%d letters: %q, %v", n, got, err)
		}
	}
	if _, err := makeQR(strings.Repeat("a", 214)); err == nil {
		t.Error("too long")
	}
	// This picture was read by a program that is not ours.
	q, _ := makeQR("http://192.168.1.50")
	sum := sha256.Sum256([]byte(q.svg()))
	if got := hex.EncodeToString(sum[:6]); got != qrSeen {
		t.Errorf("the picture has changed: %s", got)
	}
	_, _, home := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}))
	for text, want := range map[string]int{"http://192.168.1.50": 200, "javascript:alert(1)": 400, "": 400} {
		res, err := http.Get(home.URL + "/opens1/qr.svg?text=" + url.QueryEscape(text))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("%q: %d", text, res.StatusCode)
		}
	}
}

const qrSeen = "a37e09340c8e"
