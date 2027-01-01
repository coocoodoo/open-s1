package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Messages to a phone, through an ntfy server or Home Assistant on the user's own network. Off
// until somebody enters a server. The printer only ever talks to local addresses: that is checked for the
// address a connection really goes to, so a name that leads to the internet is refused too.

// NotifyConfig is kept in a file of its own, not in settings.json: /opens1/settings gives all
// of that to whoever asks, and the token must not leave the printer.
type NotifyConfig struct {
	Enabled      bool   `json:"enabled"`
	Service      string `json:"service"`         // serviceNtfy or serviceHA
	Server       string `json:"server"`          // "http://192.168.1.20:2586"
	Topic        string `json:"topic"`           // ntfy only
	Token        string `json:"token,omitempty"` // ntfy: access token. Home Assistant: the ID of the webhook, which works like one
	ProblemsOnly bool   `json:"problems_only"`
	FirstLayer   bool   `json:"first_layer"`    // say when the first layer begins, also with ProblemsOnly
	Picture      bool   `json:"picture"`        // from the camera, with messages about a print
	Cert         string `json:"cert,omitempty"` // SHA-256 of a certificate nobody vouches for, which the user accepted for this server
}

const (
	serviceNtfy = "ntfy"
	serviceHA   = "homeassistant"

	haWebhookPath = "/api/webhook/"

	notifyPicturePath = "/opens1/notify/picture.jpg" // the last one that was sent; Home Assistant gets its address
)

const (
	notifyTimeout = 8 * time.Second
	notifyQueued  = 20 // messages that wait while the server does not answer; the oldest go first
)

type Notifier struct {
	camera func() ([]byte, error) // takes a picture; nil without a camera
	path   string
	retry  []time.Duration // waits before another try; shorter in tests

	saveMu sync.Mutex // one change of the settings at a time

	mu      sync.Mutex
	cfg     NotifyConfig
	queue   []Notice
	busy    bool
	lastErr string // why the last message did not arrive; empty when it did
	note    string // it arrived, but without its picture
	shown   []byte // the last picture, for notifyPicturePath
}

func NewNotifier(dir string) *Notifier {
	n := &Notifier{
		path:  filepath.Join(dir, "notify.json"),
		cfg:   NotifyConfig{FirstLayer: true, Picture: true},
		retry: []time.Duration{5 * time.Second, 30 * time.Second},
	}
	loadSaved(n.path, &n.cfg)
	if n.cfg.Service != serviceHA {
		n.cfg.Service = serviceNtfy
	}
	return n
}

var errNotLocal = errors.New("this server is not on your own network. Open S1 sends messages to local addresses only")

func localAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}

// localOnly looks at an address after its name was resolved and before anything is sent to it.
func localOnly(_, address string, _ syscall.RawConn) error {
	if ap, err := netip.ParseAddrPort(address); err != nil || !localAddr(ap.Addr()) {
		return errNotLocal
	}
	return nil
}

var notifyDialer = net.Dialer{Timeout: notifyTimeout, Control: localOnly}

// notifyClient talks to one server. cert is the certificate that was accepted for it, or empty for
// the usual check.
func notifyClient(cert string) *http.Client {
	tr := &http.Transport{
		DisableKeepAlives: true, // a message now and then; no connection stays open for it
		DialContext:       notifyDialer.DialContext,
	}
	if cert != "" {
		tr.TLSClientConfig = &tls.Config{
			InsecureSkipVerify: true, // in place of the usual check, which it cannot pass: exactly this certificate
			VerifyConnection: func(cs tls.ConnectionState) error {
				if certSum(cs) != cert {
					return errOtherCert
				}
				return nil
			},
		}
	}
	return &http.Client{
		Timeout:   notifyTimeout,
		Transport: tr,
		// The token goes to the server that was entered and to no other.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var (
	errOtherCert  = errors.New("the server shows another certificate than the one you accepted. If you renewed it, take the tick away, save, and accept the new one")
	errNoOwnCheck = errors.New("nobody the printer knows vouches for the certificate of this server. If it is your own server, tick \"Accept this server's own certificate\"")
)

func certSum(cs tls.ConnectionState) string {
	if len(cs.PeerCertificates) == 0 {
		return ""
	}
	sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
	return hex.EncodeToString(sum[:])
}

// serverCert asks a server for its certificate. Nothing is sent to it.
func serverCert(server string) (string, error) {
	u, err := url.Parse(server)
	if err != nil {
		return "", err
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	d := tls.Dialer{NetDialer: &notifyDialer, Config: &tls.Config{ServerName: u.Hostname(), InsecureSkipVerify: true}} // only looks at it
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if errors.Is(err, errNotLocal) {
		return "", errNotLocal
	}
	if err != nil {
		return "", fmt.Errorf("the certificate of the server could not be read: %w", err)
	}
	defer conn.Close()
	return certSum(conn.(*tls.Conn).ConnectionState()), nil
}

// notifyServer checks an address as the user typed it.
func notifyServer(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}
	if !strings.Contains(text, "://") {
		text = "http://" + text
	}
	u, err := url.Parse(text)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return "", errors.New("the server address is not valid. It looks like http://192.168.1.20:2586")
	}
	if strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("enter only the server address, like http://192.168.1.20:2586, without anything behind it")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !localAddr(ip) {
		return "", errNotLocal
	}
	return u.Scheme + "://" + u.Host, nil
}

var reNotifyTopic = regexp.MustCompile(`^[-_A-Za-z0-9]{1,64}$`) // the names ntfy accepts

func (c NotifyConfig) check() error {
	switch {
	case c.Service != serviceNtfy && c.Service != serviceHA:
		return errors.New("messages go to ntfy or to Home Assistant")
	case c.Topic != "" && !reNotifyTopic.MatchString(c.Topic):
		return errors.New("a topic has up to 64 letters, digits, - and _")
	case strings.ContainsFunc(c.Token, func(r rune) bool { return r <= ' ' || r > '~' }):
		return errors.New("the token has characters that do not belong in it")
	}
	return nil
}

func (c NotifyConfig) complete() error {
	switch {
	case c.Server == "" && c.Service == serviceHA:
		return errors.New("enter the address of Home Assistant first")
	case c.Server == "":
		return errors.New("enter the address of your ntfy server first")
	case c.Service == serviceHA && c.Token == "":
		return errors.New("enter the ID of the webhook first")
	case c.Service == serviceNtfy && c.Topic == "":
		return errors.New("enter a topic first")
	}
	return nil
}

func (n *Notifier) config() NotifyConfig {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cfg
}

// notifyPatch is a change of the settings. What is left out stays as it is.
type notifyPatch struct {
	Enabled      *bool   `json:"enabled"`
	Service      *string `json:"service"`
	Server       *string `json:"server"`
	Topic        *string `json:"topic"`
	Token        *string `json:"token"`
	ProblemsOnly *bool   `json:"problems_only"`
	FirstLayer   *bool   `json:"first_layer"`
	Picture      *bool   `json:"picture"`
	OwnCert      *bool   `json:"own_cert"` // accept the certificate the server shows now
}

func (n *Notifier) update(p notifyPatch) error {
	n.saveMu.Lock()
	defer n.saveMu.Unlock()
	c := n.config()
	if p.Service != nil && *p.Service != c.Service {
		c.Service, c.Token = *p.Service, "" // a token of ntfy is no webhook, and the other way round
	}
	if p.Server != nil {
		text := *p.Server
		if server, id, ok := strings.Cut(text, haWebhookPath); ok && c.Service == serviceHA { // the whole address of the webhook
			if id, err := url.PathUnescape(strings.Trim(id, "/ ")); err == nil && id != "" {
				text, p.Token = server, &id
			}
		}
		server, err := notifyServer(text)
		if err != nil {
			return err
		}
		if server != c.Server {
			c.Token, c.Cert = "", "" // they belong to the server from before, and the token must not be sent to another
		}
		c.Server = server
	}
	if p.Topic != nil {
		c.Topic = strings.TrimSpace(*p.Topic)
	}
	if p.Token != nil {
		c.Token = strings.TrimSpace(*p.Token)
	}
	if p.ProblemsOnly != nil {
		c.ProblemsOnly = *p.ProblemsOnly
	}
	if p.FirstLayer != nil {
		c.FirstLayer = *p.FirstLayer
	}
	if p.Picture != nil {
		c.Picture = *p.Picture
	}
	if p.Enabled != nil {
		c.Enabled = *p.Enabled
	}
	if err := c.check(); err != nil {
		return err
	}
	if p.OwnCert != nil {
		switch https := strings.HasPrefix(c.Server, "https:"); {
		case !*p.OwnCert || !https:
			c.Cert = ""
		case c.Cert == "": // one that was accepted stays, or saving anything else would accept a new one unseen
			cert, err := serverCert(c.Server)
			if err != nil {
				return err
			}
			c.Cert = cert
		}
	}
	if c.Enabled {
		if err := c.complete(); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err == nil {
		err = writeFileAtomic(n.path, b)
	}
	if err != nil {
		return fmt.Errorf("the settings could not be saved: %w", err)
	}
	n.mu.Lock()
	n.cfg, n.lastErr, n.note = c, "", ""
	n.mu.Unlock()
	return nil
}

// push hands a message over and returns at once: a server that does not answer must not hold up
// whoever has something to say, least of all a print.
func (n *Notifier) push(m Notice) {
	n.pushIf(m, func(c NotifyConfig) bool { return !m.OK || !c.ProblemsOnly })
}

func (n *Notifier) pushIf(m Notice, wanted func(NotifyConfig) bool) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.cfg.Enabled || !wanted(n.cfg) {
		return
	}
	n.queue = append(n.queue, m)
	if len(n.queue) > notifyQueued {
		n.queue = n.queue[len(n.queue)-notifyQueued:]
	}
	if !n.busy {
		n.busy = true
		go n.work()
	}
}

func (n *Notifier) work() {
	for {
		n.mu.Lock()
		if len(n.queue) == 0 {
			n.busy = false
			n.mu.Unlock()
			return
		}
		m := n.queue[0]
		n.queue = n.queue[1:]
		n.mu.Unlock()
		n.deliver(m)
	}
}

// deliver tries again when the server cannot be reached: the Wi-Fi may be away for a moment. An
// answer that says no stays no.
func (n *Notifier) deliver(m Notice) {
	picture := n.picture(m)
	for try := 0; ; try++ {
		c := n.config() // it may have been changed or switched off in the meantime
		if !c.Enabled {
			return
		}
		again, err := n.send(c, m, picture)
		if err == nil {
			return
		}
		if !again || try >= len(n.retry) {
			log.Printf("[notify] %q was not delivered: %v", m.Title, err)
			return
		}
		time.Sleep(n.retry[try])
	}
}

// picture shows how the print looks now, for a message about one. A camera that does not answer
// must not keep the message back.
func (n *Notifier) picture(m Notice) []byte {
	if c := n.config(); !m.Print || !c.Enabled || !c.Picture || n.camera == nil {
		return nil
	}
	jpg, err := n.camera()
	if err != nil {
		log.Printf("[notify] %q goes without a picture: %v", m.Title, err)
		return nil
	}
	return jpg
}

// send delivers one message. again says whether another try may help.
func (n *Notifier) send(c NotifyConfig, m Notice, picture []byte) (again bool, err error) {
	note := ""
	defer func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.cfg != c { // about settings that are gone
			return
		}
		n.lastErr, n.note = "", note
		if err != nil {
			n.lastErr = sentence(err.Error())
		}
	}()
	if err := c.complete(); err != nil {
		return false, err
	}
	code, again, err := n.post(c, m, picture)
	if picture != nil && c.Service != serviceHA && (code == http.StatusBadRequest || code == http.StatusRequestEntityTooLarge || code == http.StatusTooManyRequests) {
		// Not every server is set up for pictures, or it has no room left. The words count.
		log.Printf("[notify] %q goes without its picture: %v", m.Title, err)
		if _, again, err = n.post(c, m, nil); err == nil {
			note = "Your ntfy server did not take the picture, only the text. The install guide says how to set it up for pictures."
		}
	}
	return again, err
}

func (n *Notifier) post(c NotifyConfig, m Notice, picture []byte) (code int, again bool, err error) {
	request, answer := ntfyRequest, ntfyAnswer
	if c.Service == serviceHA {
		request, answer = haRequest, haAnswer
		if picture != nil {
			n.mu.Lock()
			n.shown = picture // before the address of it is out
			n.mu.Unlock()
		}
	}
	req, err := request(c, m, picture)
	if err != nil {
		return 0, false, err
	}
	resp, err := notifyClient(c.Cert).Do(req)
	var untrusted *tls.CertificateVerificationError
	switch {
	case errors.Is(err, errNotLocal):
		return 0, false, errNotLocal
	case errors.Is(err, errOtherCert):
		return 0, false, errOtherCert
	case errors.As(err, &untrusted):
		return 0, false, errNoOwnCheck
	case err != nil:
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the address in front, which the user knows
		}
		return 0, true, fmt.Errorf("the server cannot be reached: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	return resp.StatusCode, resp.StatusCode >= 500, answer(resp.StatusCode, body)
}

// ntfyRequest sends JSON to the root of the server, not text to the topic: there the title would
// be a header, and headers have no room for "°C" or the names of files. A picture is the body
// itself, and what belongs to it goes into the address.
func ntfyRequest(c NotifyConfig, m Notice, picture []byte) (*http.Request, error) {
	tag, priority := "white_check_mark", 3
	if !m.OK {
		tag, priority = "warning", 4 // high: it may need somebody
	}
	click := ""
	if ip := getLocalIP(); ip != "" {
		click = "http://" + ip // a tap on the message opens the web page
	}
	method, to, kind := http.MethodPost, c.Server+"/", "application/json"
	body, err := json.Marshal(map[string]any{"topic": c.Topic, "title": m.Title, "message": m.Text, "tags": []string{tag}, "priority": priority, "click": click})
	if picture != nil {
		q := url.Values{"title": {m.Title}, "message": {m.Text}, "tags": {tag}, "priority": {strconv.Itoa(priority)}, "click": {click}, "filename": {"printer.jpg"}}
		method, to, kind, body = http.MethodPut, c.Server+"/"+c.Topic+"?"+q.Encode(), "image/jpeg", picture
	}
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(method, to, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", kind)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return req, nil
}

var errMovedOn = errors.New("the server sends the printer on to another address. Enter that address instead")

func ntfyAnswer(code int, body []byte) error {
	var a struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &a)
	switch {
	case code == http.StatusOK && a.ID != "":
		return nil
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return errors.New("the server refused the message. Check the token and who may write to the topic")
	case code >= 300 && code < 400:
		return errMovedOn
	case code == http.StatusOK:
		return errors.New("something answers at this address, but it is not an ntfy server")
	case a.Error != "":
		return fmt.Errorf("the server refused the message: %s (%d)", a.Error, code)
	}
	return fmt.Errorf("the server answered with error %d", code)
}

// haRequest starts the automations in Home Assistant that wait for this webhook. What becomes of
// the message is decided there.
func haRequest(c NotifyConfig, m Notice, picture []byte) (*http.Request, error) {
	msg := map[string]any{"title": m.Title, "message": m.Text, "problem": !m.OK, "print": m.Print}
	if ip := getLocalIP(); ip != "" {
		msg["url"] = "http://" + ip
		if picture != nil { // an automation has no use for a picture itself, only for its address. The time keeps an older one out
			msg["image"] = fmt.Sprintf("http://%s%s?t=%d&pass=%s", ip, notifyPicturePath, time.Now().UnixMilli(), picturePass)
		}
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, c.Server+haWebhookPath+url.PathEscape(c.Token), bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// haAnswer: Home Assistant says 200 and nothing else, on purpose also when it does not know the
// webhook. So a wrong ID cannot be told from here; the web page says so after a test.
func haAnswer(code int, body []byte) error {
	switch {
	case code == http.StatusOK && len(bytes.TrimSpace(body)) == 0:
		return nil
	case code >= 300 && code < 400:
		return errMovedOn
	case code == http.StatusOK || code == http.StatusNotFound:
		return errors.New("something answers at this address, but it is not Home Assistant")
	case code == http.StatusMethodNotAllowed:
		return errors.New("the webhook does not accept POST. Allow it in the settings of the trigger")
	}
	return fmt.Errorf("Home Assistant answered with error %d", code)
}

// =============================================================================
// A print that waits for somebody
// =============================================================================

const (
	pauseSettled = 5               // seconds in "paused" before it counts; a change of spool may pass through it
	pauseTakes   = 2 * time.Minute // a pause that was asked for comes after the moves that are planned already
)

type pauseWatch struct {
	mu      sync.Mutex
	running bool // the print was seen running since the last pause
	paused  int  // seconds
}

// tickPause runs once a second. A print that pauses by itself, because the filament ran out for
// example, waits until somebody comes. It gets no message on the screens, which show it anyway,
// but it goes to the phone. Whoever pressed Pause knows.
func (s *OpenS1Server) tickPause(now time.Time) {
	ps, _ := s.klipper.GetStatusSnapshot()["print_stats"].(map[string]any)
	file := toString(ps["filename"])
	w := &s.pause
	w.mu.Lock()
	defer w.mu.Unlock()
	switch state := s.activePrintState(); {
	case state == "" || ownJob(file):
		w.running, w.paused = false, 0
	case state == "printing":
		w.running, w.paused = true, 0
	case state == "paused" && w.running:
		if w.paused++; w.paused < pauseSettled {
			return
		}
		w.running = false // once for each pause
		if asked := s.klipper.pauseAsked.Swap(0); asked != 0 && now.Sub(time.Unix(0, asked)) < pauseTakes {
			return
		}
		why := sentence(explainEngineText(toString(ps["message"])))
		s.notify.push(Notice{Title: "The print is paused", Text: strings.TrimSpace(plainName(file) + " waits for you. " + why), Print: true})
	}
}

// =============================================================================
// The first layer begins
// =============================================================================

type firstLayerWatch struct {
	mu      sync.Mutex
	waiting bool // for the first layer of the next print
}

// tickFirstLayer runs once a second. Heating, cleaning the nozzle and measuring the bed take
// minutes, and nobody wants to wait next to the printer for the one thing worth watching.
func (s *OpenS1Server) tickFirstLayer() {
	st := s.klipper.GetStatusSnapshot()
	if len(st) == 0 {
		return // not connected yet
	}
	ps, _ := st["print_stats"].(map[string]any)
	sd, _ := st["virtual_sdcard"].(map[string]any)
	file, state := toString(ps["filename"]), s.activePrintState()
	w := &s.firstLayer
	w.mu.Lock()
	defer w.mu.Unlock()
	if state == "" || ownJob(file) {
		w.waiting = true
		return
	}
	if !w.waiting || state != "printing" { // told already, or Open S1 was started in the middle of the print
		return
	}
	layer, layers := toFloat(sd["current_layer"]), toFloat(sd["total_layer"])
	started, exact := s.partStarted(ps, sd)
	switch {
	case layer > 1: // continued after a power cut, for example
		w.waiting = false
	case started && (layer == 1 || layers == 0 && exact): // without layer marks in the file the engine counts none
		w.waiting = false
		s.notify.pushIf(Notice{Title: "The first layer begins", Text: plainName(file) + " is being printed now. A good moment to have a look.", OK: true, Print: true},
			func(c NotifyConfig) bool { return c.FirstLayer })
	}
}

// =============================================================================
// Web page
// =============================================================================

func (n *Notifier) status() map[string]any {
	n.mu.Lock()
	defer n.mu.Unlock()
	return map[string]any{
		"enabled": n.cfg.Enabled, "service": n.cfg.Service, "server": n.cfg.Server, "topic": n.cfg.Topic, "has_token": n.cfg.Token != "",
		"problems_only": n.cfg.ProblemsOnly, "first_layer": n.cfg.FirstLayer, "picture": n.cfg.Picture, "own_cert": n.cfg.Cert != "",
		"last_error": n.lastErr, "note": n.note,
	}
}

func (s *OpenS1Server) registerNotifyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/notify", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
		case http.MethodPost:
			var p notifyPatch
			if json.NewDecoder(r.Body).Decode(&p) != nil {
				s.writeError(w, http.StatusBadRequest, "invalid JSON")
				return
			}
			if err := s.notify.update(p); err != nil {
				s.writeError(w, http.StatusBadRequest, sentence(err.Error()))
				return
			}
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "GET or POST required")
			return
		}
		s.writeJSON(w, http.StatusOK, s.notify.status())
	})

	mux.HandleFunc(notifyPicturePath, func(w http.ResponseWriter, r *http.Request) {
		s.notify.mu.Lock()
		jpg := s.notify.shown
		s.notify.mu.Unlock()
		if jpg == nil && s.notify.camera != nil {
			jpg, _ = s.notify.camera() // none was sent since the start, but a camera in Home Assistant wants to see one
		}
		if jpg == nil {
			http.Error(w, "the camera gives no picture", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(jpg)
	})

	// A test message goes out at once, also while messages are switched off, and says how it went.
	mux.HandleFunc("/opens1/notify/test", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		c, m := s.notify.config(), Notice{Title: "Test from Open S1", Text: "Messages from the printer arrive here.", OK: true}
		var picture []byte
		if c.Picture && s.notify.camera != nil && c.complete() == nil {
			picture, _ = s.notify.camera()
		}
		if _, err := s.notify.send(c, m, picture); err != nil {
			s.writeJSON(w, http.StatusBadGateway, map[string]any{
				"error":            map[string]any{"code": http.StatusBadGateway, "message": sentence(err.Error())},
				"ask_for_own_cert": errors.Is(err, errNoOwnCheck), // the page offers to accept it
			})
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "picture": picture != nil, "note": s.notify.status()["note"]})
	})
}
