package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// A password for the web page and everything behind it. Without one, whoever is on the network can
// heat and move the printer, as with every printer that runs Moonraker.
//
//	the web page    asks once in each browser and keeps a cookie
//	programs        such as OrcaSlicer send the key that Open S1 makes, as "X-Api-Key"
//	the touchscreen never asks: it can set the password, and take it away when it is forgotten
//
// Only the page itself, its pictures and the question for the password are open to everybody.
// The connection is plain http, as before: this keeps out people on the network who are curious,
// not somebody who records its traffic.

const (
	authRounds   = 40000
	authShortest = 6
	authLongest  = 128
	sessionLasts = 90 * 24 * time.Hour
	mostSessions = 40
	authTries    = 5
	authPause    = time.Minute
	sessionName  = "opens1_session"
)

// clockIsSet: the printer has no clock of its own. Until a browser tells it the time, it lives in the past.
var clockIsSet = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

type webAuth struct {
	mu    sync.Mutex
	slow  sync.Mutex // one password at a time: working one out keeps the printer's only core busy
	path  string
	fails map[string]*authFails // by address
	data  authData
}

type authData struct {
	Salt     string           `json:"salt,omitempty"`
	Hash     string           `json:"hash,omitempty"` // empty: there is no password
	Rounds   int              `json:"rounds,omitempty"`
	Key      string           `json:"key,omitempty"`      // for programs
	Sessions map[string]int64 `json:"sessions,omitempty"` // SHA-256 of the cookie -> good until, Unix seconds
}

type authFails struct {
	n     int
	until time.Time
}

func newWebAuth(dir string) *webAuth {
	a := &webAuth{path: filepath.Join(dir, "auth.json"), fails: map[string]*authFails{}}
	loadSaved(a.path, &a.data)
	if a.data.Sessions == nil {
		a.data.Sessions = map[string]int64{}
	}
	return a
}

func (a *webAuth) saveLocked() error {
	raw, err := json.Marshal(a.data)
	if err == nil {
		err = writeFileAtomic(a.path, raw)
	}
	if err != nil {
		log.Printf("[password] not saved: %v", err)
	}
	return err
}

func (a *webAuth) on() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.data.Hash != ""
}

func (a *webAuth) key() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.data.Key
}

// picturePass is the part nobody can guess in the address of a single picture that a program without the key has to load:
// Home Assistant for a message, or the server that looks for failures.
// It is new at every start.
var picturePass = hex.EncodeToString(randomBytes(12))

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails, see its documentation
	return b
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func sameText(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func passwordHash(password, salt string, rounds int) (string, error) {
	raw, err := hex.DecodeString(salt)
	if err != nil {
		return "", err
	}
	k, err := pbkdf2.Key(sha256.New, password, raw, rounds, 32)
	return hex.EncodeToString(k), err
}

// set changes the password; an empty one takes it away. Every browser has to log in again.
func (a *webAuth) set(password string) error {
	a.slow.Lock()
	defer a.slow.Unlock()
	next := authData{Sessions: map[string]int64{}}
	if password != "" {
		if n := utf8.RuneCountInString(password); n < authShortest || len(password) > authLongest {
			return fmt.Errorf("the password needs %d to %d letters, digits or signs", authShortest, authLongest)
		}
		next.Salt, next.Rounds = hex.EncodeToString(randomBytes(16)), authRounds
		hash, err := passwordHash(password, next.Salt, next.Rounds)
		if err != nil {
			return err
		}
		next.Hash = hash
		next.Key = strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(randomBytes(12)))
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if next.Hash != "" && a.data.Key != "" {
		next.Key = a.data.Key // OrcaSlicer keeps working after a change of the password
	}
	old := a.data
	a.data, a.fails = next, map[string]*authFails{}
	if err := a.saveLocked(); err != nil {
		a.data = old
		return errors.New("the password could not be saved")
	}
	return nil
}

// check says whether the password is right. Wrong ones have to wait after a few tries.
func (a *webAuth) check(password, from string) error {
	a.mu.Lock()
	f := a.fails[from]
	if f != nil && time.Now().Before(f.until) {
		wait := time.Until(f.until).Round(time.Second)
		a.mu.Unlock()
		return fmt.Errorf("too many wrong passwords. Try again in %s", wait)
	}
	data := a.data
	a.mu.Unlock()
	if data.Hash == "" {
		return nil
	}
	if len(password) <= authLongest {
		a.slow.Lock()
		hash, err := passwordHash(password, data.Salt, data.Rounds)
		a.slow.Unlock()
		if err == nil && sameText(hash, data.Hash) {
			a.mu.Lock()
			delete(a.fails, from)
			a.mu.Unlock()
			return nil
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if f = a.fails[from]; f == nil {
		if len(a.fails) > 200 {
			a.fails = map[string]*authFails{}
		}
		f = &authFails{}
		a.fails[from] = f
	}
	if f.n++; f.n >= authTries {
		pause := authPause
		if from == outsideName { // the whole world may be guessing there
			pause *= 10
		}
		f.n, f.until = 0, time.Now().Add(pause)
		log.Printf("[password] %d wrong ones from %s", authTries, from)
	}
	return errors.New("that is not the password")
}

func (a *webAuth) newSession() (string, error) {
	token := hex.EncodeToString(randomBytes(32))
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if now.Before(clockIsSet) {
		now = clockIsSet // the login must not end when the browser sets the clock a moment later
	}
	for k, until := range a.data.Sessions {
		if now.Unix() > until {
			delete(a.data.Sessions, k)
		}
	}
	for len(a.data.Sessions) >= mostSessions { // the one that ends first makes room
		oldest, at := "", int64(0)
		for k, until := range a.data.Sessions {
			if oldest == "" || until < at {
				oldest, at = k, until
			}
		}
		delete(a.data.Sessions, oldest)
	}
	a.data.Sessions[sha256Hex(token)] = now.Add(sessionLasts).Unix()
	return token, a.saveLocked()
}

func (a *webAuth) sessionGood(token string) bool {
	if token == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	until, ok := a.data.Sessions[sha256Hex(token)]
	return ok && time.Now().Unix() <= until
}

// fromPrinter: the printer's own programs do not need the password. A variable for the tests, where
// every request comes from this computer.
var fromPrinter = func(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func remoteHost(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// pagePart says whether a path is a part of the web page itself, which has to load before it can
// ask for the password. Everything that is not a file built into this program stays closed.
func pagePart(path string) bool {
	if path == "/" {
		return true
	}
	clean := strings.TrimPrefix(path, "/")
	if !fs.ValidPath(clean) {
		return false
	}
	if icon, ok := strings.CutPrefix(clean, "icons/"); ok {
		st, err := fs.Stat(uiAssetsFS, "assets/icons/"+icon)
		return err == nil && !st.IsDir()
	}
	st, err := fs.Stat(webFS, "web/"+clean)
	return err == nil && !st.IsDir()
}

// allows is the question for every request that comes in.
func (a *webAuth) allows(r *http.Request) bool {
	out := fromOutside(r)
	if !out && (!a.on() || fromPrinter(r)) {
		return true
	}
	if out && !a.on() {
		return false
	}
	path := r.URL.Path
	if path == "/opens1/auth" || path == "/opens1/auth/login" {
		return true
	}
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) && pagePart(path) {
		return true
	}
	if (path == notifyPicturePath || path == failurePicturePath) && sameText(r.URL.Query().Get("pass"), picturePass) {
		return true
	}
	key := a.key()
	if out {
		key = "" // from outside only the password counts
	}
	given := []string{r.Header.Get("X-Api-Key"), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}
	if strings.HasPrefix(path, "/webcam") { // camera programs only take an address
		given = append(given, r.URL.Query().Get("key"))
	}
	for _, g := range given {
		if g != "" && key != "" && sameText(sha256Hex(strings.TrimSpace(g)), sha256Hex(key)) {
			return true
		}
	}
	c, err := r.Cookie(sessionName)
	return err == nil && a.sessionGood(c.Value)
}

func (s *OpenS1Server) requirePassword(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.auth == nil || s.auth.allows(r) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("X-OpenS1-Password", "needed")
		s.writeError(w, http.StatusUnauthorized, "This printer has a password. Log in on its web page, or give this program the key from there.")
	})
}

func setSession(w http.ResponseWriter, r *http.Request, token string, lasts time.Duration) {
	http.SetCookie(w, &http.Cookie{Name: sessionName, Value: token, Path: "/", MaxAge: int(lasts.Seconds()), HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: fromOutside(r)})
}

func (s *OpenS1Server) registerAuthRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/opens1/auth", func(w http.ResponseWriter, r *http.Request) {
		known := false
		if s.auth.on() {
			probe := r.Clone(r.Context())
			probe.URL.Path = "/opens1/state" // may this browser see what the printer does?
			known = s.auth.allows(probe)
		}
		out := map[string]any{"password": s.auth.on(), "in": known || !s.auth.on(), "shortest": authShortest}
		if known && !fromOutside(r) {
			out["key"] = s.auth.key()
		}
		if fromOutside(r) {
			out["outside"] = true
		}
		w.Header().Set("Cache-Control", "no-store")
		s.writeJSON(w, http.StatusOK, out)
	})
	read := func(w http.ResponseWriter, r *http.Request, into any) bool {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return false
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(into) != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return false
		}
		return true
	}
	mux.HandleFunc("/opens1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Password string `json:"password"`
		}
		if !read(w, r, &body) {
			return
		}
		if err := s.auth.check(body.Password, remoteHost(r)); err != nil {
			s.writeError(w, http.StatusForbidden, capital(err.Error())+".")
			return
		}
		if s.auth.on() {
			token, err := s.auth.newSession()
			if err != nil {
				s.writeError(w, http.StatusInternalServerError, "The printer could not save the login.")
				return
			}
			setSession(w, r, token, sessionLasts)
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("/opens1/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		if c, err := r.Cookie(sessionName); err == nil {
			s.auth.mu.Lock()
			delete(s.auth.data.Sessions, sha256Hex(c.Value))
			_ = s.auth.saveLocked()
			s.auth.mu.Unlock()
		}
		setSession(w, r, "", -time.Second)
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	// Sets, changes or takes away the password. The old one is asked for again, so that a browser
	// that was left open is not enough.
	mux.HandleFunc("/opens1/auth/password", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Old string `json:"old"`
			New string `json:"new"`
		}
		if !read(w, r, &body) {
			return
		}
		if err := s.auth.check(body.Old, remoteHost(r)); err != nil {
			s.writeError(w, http.StatusForbidden, capital(err.Error())+".")
			return
		}
		if err := s.auth.set(body.New); err != nil {
			s.writeError(w, http.StatusBadRequest, capital(err.Error())+".")
			return
		}
		if body.New == "" {
			s.outside.closeNow()
		}
		out := map[string]any{"ok": true, "password": body.New != ""}
		if body.New != "" { // this browser stays in
			if token, err := s.auth.newSession(); err == nil {
				setSession(w, r, token, sessionLasts)
			}
			out["key"] = s.auth.key()
		}
		log.Printf("[password] %s", map[bool]string{true: "set", false: "taken away"}[body.New != ""])
		s.writeJSON(w, http.StatusOK, out)
	})
}
