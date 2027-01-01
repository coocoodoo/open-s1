package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// The printer's page from outside the home network, without a VPN and without a port that is open in
// the router. The printer calls a server on the internet over SSH and holds that line; whoever opens the
// address the server gives comes back through it.
//
// It is off until somebody switches it on, and it needs a password for the page. What
// comes in this way is never taken for somebody at home:
//
//   - only the password opens it, not the key for programs, and wrong ones share one set of tries
//   - the password, updates, the engine, the backup, printer.cfg, the PIN of the screen and this door
//     itself cannot be touched from outside
//
// The server in the middle can read what passes, because the encryption ends there. The page says so.

const (
	outsidePublic  = "localhost.run"
	outsideTimeout = 20 * time.Second
)

var (
	outsideAlive   = 30 * time.Second // between two signs of life
	outsideWaits   = []time.Duration{5 * time.Second, 15 * time.Second, time.Minute, 5 * time.Minute}
	outsideDialTCP = func(ctx context.Context, addr string) (net.Conn, error) {
		d := net.Dialer{Timeout: outsideTimeout}
		return d.DialContext(ctx, "tcp", addr)
	}
)

type outsideConfig struct {
	On      bool   `json:"on"`
	Server  string `json:"server,omitempty"`   // empty: the public one, else "name" or "name:port" of the user's own
	User    string `json:"user,omitempty"`     // on their own server
	Address string `json:"address,omitempty"`  // of the page on their own server, "https://printer.example.com"
	HostKey string `json:"host_key,omitempty"` // the server that was met the first time; another one is refused
	Private string `json:"private,omitempty"`  // the printer's own SSH key
}

type outsideDoor struct {
	srv     *OpenS1Server
	path    string
	handler http.Handler

	mu     sync.Mutex
	cfg    outsideConfig
	now    string // the address of the page while the line is up
	err    string
	change chan struct{} // the settings are new
	stop   context.CancelFunc
}

func newOutsideDoor(s *OpenS1Server, dir string) *outsideDoor {
	d := &outsideDoor{srv: s, path: filepath.Join(dir, "outside.json"), change: make(chan struct{}, 1)}
	loadSaved(d.path, &d.cfg)
	return d
}

func (d *outsideDoor) saveLocked() error {
	raw, err := json.MarshalIndent(d.cfg, "", " ")
	if err == nil {
		err = writeFileAtomic(d.path, raw)
	}
	if err != nil {
		log.Printf("[outside] not saved: %v", err)
	}
	return err
}

func (d *outsideDoor) config() outsideConfig {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg
}

func (d *outsideDoor) state() (address, problem string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.now, d.err
}

var reHostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?$`)
var reUserName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)

// signer is the printer's own key, made when it is needed for the first time.
func (d *outsideDoor) signer() (ssh.Signer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cfg.Private != "" {
		if s, err := ssh.ParsePrivateKey([]byte(d.cfg.Private)); err == nil {
			return s, nil
		}
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(key, "open-s1")
	if err != nil {
		return nil, err
	}
	d.cfg.Private = string(pem.EncodeToMemory(block))
	if err := d.saveLocked(); err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(key)
}

func (d *outsideDoor) publicKey() string {
	s, err := d.signer()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey()))) + " open-s1"
}

type outsidePatch struct {
	On         *bool   `json:"on"`
	Server     *string `json:"server"`
	User       *string `json:"user"`
	Address    *string `json:"address"`
	ForgetHost bool    `json:"forget_host"` // meet the server anew
}

func (d *outsideDoor) update(p outsidePatch) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.cfg
	if p.Server != nil {
		server := strings.TrimSpace(*p.Server)
		if strings.EqualFold(server, outsidePublic) {
			server = ""
		}
		if server != "" && !reHostName.MatchString(server) {
			return errors.New("the server looks like server.example.com or 203.0.113.7:22")
		}
		if server != c.Server {
			c.Server, c.HostKey = server, ""
		}
	}
	if p.User != nil {
		c.User = strings.TrimSpace(*p.User)
	}
	if p.Address != nil {
		c.Address = strings.TrimRight(strings.TrimSpace(*p.Address), "/")
		if c.Address != "" && !strings.Contains(c.Address, "://") {
			c.Address = "https://" + c.Address
		}
	}
	if p.ForgetHost {
		c.HostKey = ""
	}
	if p.On != nil {
		c.On = *p.On
	}
	if c.On {
		if !d.srv.auth.on() {
			return errors.New("set a password for the page first. Without one, anybody who finds the address could use your printer")
		}
		if c.Server != "" {
			if !reUserName.MatchString(c.User) {
				return errors.New("enter the user name on your server")
			}
			if u, err := url.Parse(c.Address); err != nil || u.Scheme != "https" && u.Scheme != "http" || u.Host == "" || u.Path != "" {
				return errors.New("enter the address your server shows the page at, like https://printer.example.com")
			}
		}
	}
	d.cfg = c
	if err := d.saveLocked(); err != nil {
		return errors.New("the settings could not be saved")
	}
	d.err = ""
	d.restartLocked()
	return nil
}

func (d *outsideDoor) restartLocked() {
	if d.stop != nil {
		d.stop()
	}
	select {
	case d.change <- struct{}{}:
	default:
	}
}

// closeNow is called when the password is taken away.
func (d *outsideDoor) closeNow() {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cfg.On {
		d.cfg.On = false
		_ = d.saveLocked()
	}
	d.restartLocked()
}

// run holds the line for as long as it is wanted.
func (d *outsideDoor) run(ctx context.Context) {
	for try := 0; ; {
		wait := time.Hour
		line, stop := context.WithCancel(ctx)
		password := d.srv.auth.on()
		d.mu.Lock()
		wanted := d.cfg.On && password
		if wanted { // together, or closing it in this moment would be missed
			d.stop = stop
		}
		d.mu.Unlock()
		if wanted {
			begun := time.Now()
			err := d.hold(line)
			ended := line.Err() != nil
			d.mu.Lock()
			d.now, d.stop = "", nil
			if err != nil && !ended {
				d.err = sentence(err.Error())
			}
			d.mu.Unlock()
			if ended {
				try = 0
				wait = time.Second
			} else {
				if time.Since(begun) > 10*time.Minute {
					try = 0
				}
				wait = outsideWaits[min(try, len(outsideWaits)-1)]
				try++
				log.Printf("[outside] the line is down (%v), next try in %s", err, wait)
			}
		}
		stop()
		select {
		case <-ctx.Done():
			return
		case <-d.change:
			try = 0
		case <-time.After(wait):
		}
	}
}

var errOtherHost = errors.New("the server shows another key than the first time. If you have set it up anew, press \"Accept the new server\"")

// hostKey takes the key of a server the first time and wants the same one ever after.
func (d *outsideDoor) hostKey(_ string, _ net.Addr, key ssh.PublicKey) error {
	got := ssh.FingerprintSHA256(key)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cfg.HostKey == "" {
		d.cfg.HostKey = got
		log.Printf("[outside] the server's key is %s", got)
		_ = d.saveLocked()
		return nil
	}
	if d.cfg.HostKey != got {
		return errOtherHost
	}
	return nil
}

type forwardRequest struct {
	Addr string
	Port uint32
}

// hold builds the line and serves what comes in through it. It returns when the line is down.
func (d *outsideDoor) hold(ctx context.Context) error {
	cfg := d.config()
	signer, err := d.signer()
	if err != nil {
		return err
	}
	server, user := cfg.Server, cfg.User
	if server == "" {
		server, user = outsidePublic, "nokey"
	}
	addr := server
	if _, _, err := net.SplitHostPort(server); err != nil {
		addr = net.JoinHostPort(server, "22")
	}
	raw, err := outsideDialTCP(ctx, addr)
	if err != nil {
		return fmt.Errorf("%s does not answer: %w", server, err)
	}
	defer raw.Close()
	unhook := context.AfterFunc(ctx, func() { raw.Close() })
	defer unhook()
	var met error
	_ = raw.SetDeadline(time.Now().Add(outsideTimeout))
	conn, chans, reqs, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{
		User: user,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer), ssh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
			return make([]string, len(questions)), nil // the public server only says hello this way
		})},
		HostKeyCallback: func(host string, a net.Addr, key ssh.PublicKey) error { met = d.hostKey(host, a, key); return met },
	})
	if met != nil {
		return met
	}
	if err != nil {
		if strings.Contains(err.Error(), "unable to authenticate") {
			return fmt.Errorf("%s does not let the printer in. Is its key there?", server)
		}
		return fmt.Errorf("%s: %w", server, err)
	}
	_ = raw.SetDeadline(time.Time{})
	client := ssh.NewClient(conn, chans, reqs)
	defer client.Close()

	incoming := client.HandleChannelOpen("forwarded-tcpip")
	if incoming == nil {
		return errors.New("the line cannot be used")
	}
	// The public server is asked for port 80 of a name it makes up. On an own server the web server
	// there passes the page on to this port.
	ask := forwardRequest{"localhost", 80}
	if cfg.Server != "" {
		ask.Port = ownServerPort
	}
	ok, _, err := client.SendRequest("tcpip-forward", true, ssh.Marshal(&ask))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s does not pass anything on to the printer", server)
	}
	address := cfg.Address
	if cfg.Server == "" { // it writes the address on the line, as to somebody at a terminal
		session, err := client.NewSession()
		if err != nil {
			return err
		}
		defer session.Close()
		out, err := session.StdoutPipe()
		if err == nil {
			err = session.Shell()
		}
		if err != nil {
			return err
		}
		found := make(chan string, 1)
		go readAddress(out, func(a string) {
			d.opened(ctx, a)
			select {
			case found <- a:
			default:
			}
		})
		select {
		case address = <-found:
		case <-time.After(outsideTimeout):
			return fmt.Errorf("%s did not say where the page is", server)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d.opened(ctx, address)

	doors := newPipeListener()
	defer doors.Close()
	hs := &http.Server{Handler: http.HandlerFunc(d.serve), ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10,
		ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = hs.Serve(doors) }()
	defer hs.Close()
	go func() {
		for ch := range incoming {
			c, r, err := ch.Accept()
			if err != nil {
				continue
			}
			go ssh.DiscardRequests(r)
			doors.take(c)
		}
	}()

	down := make(chan error, 1)
	go func() { down <- client.Wait() }()
	t := time.NewTicker(outsideAlive)
	defer t.Stop()
	for {
		select {
		case err := <-down:
			if err == nil {
				err = errors.New("the server ended the line")
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			if !d.srv.auth.on() {
				return errors.New("there is no password any more")
			}
			alive := make(chan error, 1)
			go func() { _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); alive <- err }()
			select {
			case err := <-alive:
				if err != nil {
					return err
				}
			case <-time.After(outsideTimeout):
				return errors.New("the server does not answer any more")
			}
		}
	}
}

const (
	ownServerPort = 8710
	outsideName   = "outside" // in place of an address: whoever comes in this way shares one set of tries
)

func (d *outsideDoor) opened(ctx context.Context, address string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ctx.Err() != nil || d.now == address {
		return
	}
	d.now, d.err = address, ""
	log.Printf("[outside] the page can be reached from outside")
}

var (
	rePageLine = regexp.MustCompile(`tunneled with tls termination, (https://[A-Za-z0-9.-]+)`)
	rePageAddr = regexp.MustCompile(`https://[A-Za-z0-9-]+\.(?:lhr\.[a-z]+|localhost\.run)\b`)
)

// pageAddress finds the address in a line of what the public server writes. Its own pages are
// mentioned there as well.
func pageAddress(line string) string {
	if m := rePageLine.FindStringSubmatch(line); m != nil {
		return m[1]
	}
	for _, a := range rePageAddr.FindAllString(line, -1) {
		switch strings.TrimPrefix(a, "https://") {
		case "admin.localhost.run", "www.localhost.run", "docs.localhost.run":
			continue
		}
		return a
	}
	return ""
}

// readAddress reads for as long as the line is up: the address changes now and then.
func readAddress(r io.Reader, found func(string)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), 256<<10)
	for sc.Scan() {
		if a := pageAddress(sc.Text()); a != "" {
			found(a)
		}
	}
	_, _ = io.Copy(io.Discard, r)
}

// =============================================================================
// What comes in
// =============================================================================

type outsideMark struct{}

// fromOutside says that a request came through this door.
func fromOutside(r *http.Request) bool { return r.Context().Value(outsideMark{}) != nil }

// Nothing of this is for a request from outside. A path that ends in "/" stands for all below it.
var homeOnly = []string{
	"/opens1/auth/password", "/opens1/ota/", "/opens1/update", "/opens1/engine/", "/opens1/backup", "/opens1/restore-stock",
	"/opens1/config", "/opens1/outside", "/opens1/screen", "/opens1/screen.png", "/opens1/screen/", "/opens1/wifi/", "/opens1/notify", "/opens1/notify/",
	"/websocket", "/opens1/logs", "/opens1/mdns", "/opens1/privacy", "/machine/", "/printer/restart", "/printer/firmware_restart",
}

func onlyAtHome(path string) bool {
	for _, p := range homeOnly {
		if path == p || strings.HasSuffix(p, "/") && strings.HasPrefix(path, p) {
			return true
		}
	}
	return false
}

func (d *outsideDoor) serve(w http.ResponseWriter, r *http.Request) {
	s := d.srv
	r = r.WithContext(context.WithValue(r.Context(), outsideMark{}, true))
	r.RemoteAddr = outsideName
	address, _ := d.state()
	home, err := url.Parse(address)
	if !s.auth.on() || address == "" || err != nil {
		http.Error(w, "closed", http.StatusForbidden)
		return
	}
	h := w.Header()
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	// Another website must not be able to use the browser of somebody who is logged in here.
	readOnly := r.Method == http.MethodGet || r.Method == http.MethodHead
	if origin := r.Header.Get("Origin"); origin != "" || !readOnly || r.URL.Path == "/websocket" {
		if u, err := url.Parse(origin); err != nil || !strings.EqualFold(u.Host, home.Host) {
			http.Error(w, "blocked: this request came from another website", http.StatusForbidden)
			return
		}
	}
	r.Header.Del("Origin") // it has been looked at; the rules for the home network do not know this name
	if onlyAtHome(r.URL.Path) && !(readOnly && r.URL.Path == "/opens1/outside") {
		s.writeError(w, http.StatusForbidden, "This can only be done at home, on the printer's own network.")
		return
	}
	corsMiddleware(s.requirePassword(s.noteUse(d.handler))).ServeHTTP(w, r)
}

// pipeListener hands the ways through the line to the web server. The server needs connections it
// can set a time limit on, which those of the SSH line are not, so there is a pipe in between.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
	room  chan struct{}
}

const outsideMost = 24 // ways at the same time; the printer is small

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{}), room: make(chan struct{}, outsideMost)}
}

func (l *pipeListener) take(ch io.ReadWriteCloser) {
	select {
	case l.room <- struct{}{}:
	default:
		ch.Close()
		return
	}
	mine, theirs := net.Pipe()
	var end sync.Once
	stop := func() { end.Do(func() { ch.Close(); mine.Close(); <-l.room }) }
	go func() { _, _ = io.Copy(ch, mine); stop() }()
	go func() { _, _ = io.Copy(mine, ch); stop() }()
	go func() {
		select {
		case l.conns <- theirs:
		case <-l.done:
			theirs.Close()
			stop()
		}
	}()
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "outside", Net: "pipe"} }

func (d *outsideDoor) report() map[string]any {
	c := d.config()
	address, problem := d.state()
	return map[string]any{"on": c.On, "address": address, "problem": problem, "server": c.Server, "user": c.User, "own_address": c.Address,
		"public": outsidePublic, "password": d.srv.auth.on(), "port": ownServerPort, "met": c.HostKey}
}

func (s *OpenS1Server) registerOutsideRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/outside", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var p outsidePatch
			if json.NewDecoder(r.Body).Decode(&p) != nil {
				s.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			if err := s.outside.update(p); err != nil {
				s.writeError(w, http.StatusConflict, sentence(err.Error()))
				return
			}
		}
		out := s.outside.report()
		if fromOutside(r) { // the page only has to know that it is seen from there
			out = map[string]any{"outside": true}
		} else if s.outside.config().Server != "" {
			out["key"] = s.outside.publicKey()
		}
		w.Header().Set("Cache-Control", "no-store")
		s.writeJSON(w, http.StatusOK, out)
	})
	// The address as a picture that a phone's camera reads.
	mux.HandleFunc("/opens1/qr.svg", func(w http.ResponseWriter, r *http.Request) {
		text := r.URL.Query().Get("text")
		if u, err := url.Parse(text); err != nil || u.Scheme != "http" && u.Scheme != "https" || len(text) > 150 {
			s.writeError(w, http.StatusBadRequest, "only for the address of a page")
			return
		}
		q, err := makeQR(text)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = io.WriteString(w, q.svg())
	})
}
