package updatefile

import (
	"crypto/ed25519"
	"strings"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"1.4.0", "1.3.0", true}, {"1.10.0", "1.9.9", true}, {"2.0.0", "1.99.0", true}, {"1.4.0", "1.4.0", false}, {"1.3.9", "1.4.0", false}, {"1.4", "1.3.9", true}, {"x", "1.0.0", false}, {"1.5.0-rc", "1.4.0", false}, {"01.5.0", "1.4.0", false}} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("%s newer than %s: %v", c.a, c.b, got)
		}
	}
}

func TestSealAndOpen(t *testing.T) {
	pub, key, _ := ed25519.GenerateKey(nil)
	good := Release{Version: "1.4.0", File: "opens1_wifi_ota_v1.4.0.tar.gz", Size: 5, SHA256: strings.Repeat("ab", 32), Changes: []Change{{"1.4.0", "2026-12-30", "• <b> & \"é\""}}}
	b, err := Seal(good, key)
	if err != nil {
		t.Fatal(err)
	}
	if r, err := Open(b, pub); err != nil || r.Changes[0].Text != good.Changes[0].Text {
		t.Errorf("%+v %v", r, err)
	}
	for _, bad := range []string{"", "{}", "null", string(b[:len(b)-9]), strings.Replace(string(b), "1.4.0", "1.5.0", 1)} {
		if _, err := Open([]byte(bad), pub); err == nil {
			t.Errorf("opened %.40q", bad)
		}
	}
	for _, change := range []func(*Release){func(r *Release) { r.File = "../../x" }, func(r *Release) { r.Size = MaxBundle + 1 }, func(r *Release) { r.SHA256 = "ab" }, func(r *Release) { r.Version = "new" }} {
		r := good
		change(&r)
		if _, err := Seal(r, key); err == nil {
			t.Errorf("sealed %+v", r)
		}
	}
}

func TestChangelog(t *testing.T) {
	md := "# Changelog\n\n## 1.4.0 (2027-01-01)\n\n- **New.** A [link](x.md) and\n  `more`.\n  - Below it.\n\n## 1.3.0 (2026-12-30)\n\nPlain words.\n\n## 1.2.0 (2026-12-29)\n\n- Old.\n"
	c := Changelog(md, 2)
	if len(c) != 2 || c[0].Text != "• New. A link and more.\n• Below it." || c[1].Text != "Plain words." || c[1].Date != "2026-12-30" {
		t.Errorf("%+v", c)
	}
}
