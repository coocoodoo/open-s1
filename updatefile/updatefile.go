// Package updatefile is the file that tells a printer about a new version of Open S1: update.json
// in a release on GitHub. It is signed. The key that signs stays on the computer the releases are
// made on, and a printer takes nothing that was not signed with it, so somebody who can write to
// the release page alone cannot put a program on anybody's printer.
package updatefile

import (
	"crypto/ed25519"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Name of the file in a release.
const Name = "update.json"

// MaxBundle is more than an update will ever have.
const MaxBundle = 64 << 20

//go:embed key.pub
var pubText string

// PublicKey is the one releases of this repository are signed for. Whoever publishes a version of
// their own makes their own key: see tools/signupdate.
func PublicKey() (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubText))
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("updatefile/key.pub is not a key")
	}
	return b, nil
}

// Change is what one version brought.
type Change struct {
	Version string `json:"version"`
	Date    string `json:"date"`
	Text    string `json:"text"`
}

// Release is a version that can be installed.
type Release struct {
	Version string   `json:"version"`
	Date    string   `json:"date"`
	File    string   `json:"file"` // the bundle, in the same release
	Size    int64    `json:"size"`
	SHA256  string   `json:"sha256"`
	Changes []Change `json:"changes"` // newest first
}

type sealed struct {
	Release   string `json:"release"` // exactly the text that was signed
	Signature string `json:"signature"`
}

const purpose = "Open S1 update, format 1\n" // a signature for something else is not one for this

// Seal signs a release.
func Seal(r Release, key ed25519.PrivateKey) ([]byte, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	text, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	sig := ed25519.Sign(key, append([]byte(purpose), text...))
	return json.MarshalIndent(sealed{string(text), base64.StdEncoding.EncodeToString(sig)}, "", "  ")
}

// ErrSignature is a file that was not signed with the right key, or was changed afterwards.
var ErrSignature = errors.New("the update is not signed by Open S1")

// Open reads a release and refuses one without a good signature.
func Open(data []byte, pub ed25519.PublicKey) (Release, error) {
	var s sealed
	if json.Unmarshal(data, &s) != nil || len(pub) != ed25519.PublicKeySize {
		return Release{}, ErrSignature
	}
	sig, err := base64.StdEncoding.DecodeString(s.Signature)
	if err != nil || !ed25519.Verify(pub, append([]byte(purpose), s.Release...), sig) {
		return Release{}, ErrSignature
	}
	var r Release
	if err := json.Unmarshal([]byte(s.Release), &r); err != nil {
		return Release{}, err
	}
	return r, r.check()
}

func (r Release) check() error {
	if _, ok := parse(r.Version); !ok {
		return fmt.Errorf("%q is not a version", r.Version)
	}
	if want := "opens1_wifi_ota_v" + r.Version + ".tar.gz"; r.File != want {
		return fmt.Errorf("the update is named %q, not %q", r.File, want)
	}
	if b, err := hex.DecodeString(r.SHA256); err != nil || len(b) != 32 {
		return errors.New("the update has no checksum")
	}
	if r.Size <= 0 || r.Size > MaxBundle {
		return fmt.Errorf("the update has a size of %d", r.Size)
	}
	return nil
}

func parse(v string) (out [3]int, ok bool) {
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 9999 || strconv.Itoa(n) != p {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// Newer says whether version a comes after version b.
func Newer(a, b string) bool {
	x, ok1 := parse(a)
	y, ok2 := parse(b)
	if !ok1 || !ok2 {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

var (
	heading = regexp.MustCompile(`^## (\d+\.\d+(?:\.\d+)?) \(([0-9-]+)\)\s*$`)
	link    = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
)

// Changelog reads the newest versions out of CHANGELOG.md, as plain text with a line for each point.
func Changelog(md string, most int) []Change {
	var out []Change
	var lines []string
	flush := func() {
		if len(out) > 0 {
			out[len(out)-1].Text = strings.Join(lines, "\n")
		}
		lines = nil
	}
	for _, l := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n") {
		if m := heading.FindStringSubmatch(l); m != nil {
			flush()
			if len(out) == most {
				return out
			}
			out = append(out, Change{Version: m[1], Date: m[2]})
			continue
		}
		t := strings.TrimSpace(l)
		if len(out) == 0 || t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		t = link.ReplaceAllString(t, "$1")
		t = strings.NewReplacer("**", "", "`", "").Replace(t)
		switch {
		case strings.HasPrefix(t, "- "):
			lines = append(lines, "• "+t[2:])
		case len(lines) > 0: // a point goes on
			lines[len(lines)-1] += " " + t
		default:
			lines = append(lines, t)
		}
	}
	flush()
	return out
}
