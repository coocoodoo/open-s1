package project

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func testPrinterConfig() *PrinterConfig {
	return &PrinterConfig{
		comment_r: regexp.MustCompile("[#;].*$"),
		value_r:   regexp.MustCompile("[^A-Za-z0-9_].*$"),
	}
}

func TestMutablePathFollowsTheEnvironment(t *testing.T) {
	t.Setenv("MUTABLE_CONFIG_FILE", "")
	t.Setenv("USE_MUTABLE_CONFIG", "")
	if got := mutable_config_path("/a/printer.cfg"); got != "" {
		t.Fatalf("without the switch the engine must keep Klipper's way, got %q", got)
	}
	t.Setenv("USE_MUTABLE_CONFIG", "0")
	if got := mutable_config_path("/a/printer.cfg"); got != "" {
		t.Fatalf("0 must mean off, got %q", got)
	}
	t.Setenv("USE_MUTABLE_CONFIG", "1")
	if got := filepath.ToSlash(mutable_config_path("/a/printer.cfg")); got != "/a/printer_mutable.cfg" {
		t.Fatalf("got %q", got)
	}
	t.Setenv("MUTABLE_CONFIG_FILE", "/b/own.cfg")
	if got := mutable_config_path("/a/printer.cfg"); got != "/b/own.cfg" {
		t.Fatalf("a named file must win, got %q", got)
	}
}

func TestMutableValuesBecomeConfigText(t *testing.T) {
	cases := []struct {
		in   interface{}
		want string
	}{
		{"0.05", "0.05"},
		{0.05, "0.05"},
		{float64(7), "7"},
		{true, "True"},
		{nil, ""},
		{[]interface{}{1.0, 2.5}, "1, 2.5"},
		{[]interface{}{[]interface{}{0.1, -0.2}, []interface{}{0.3, 0.4}}, "\n0.1, -0.2\n0.3, 0.4"},
	}
	for _, c := range cases {
		if got := mutable_value_text(c.in); got != c.want {
			t.Errorf("mutable_value_text(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestMutableFileIsReadSavedAndReadAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "printer_mutable.cfg")
	start := `{
  "probe": {"z_offset": 0.05},
  "bed_mesh default": {"version": 1, "x_count": 2, "y_count": 2,
     "points": [[0.1, -0.2], [0.3, 0.4]], "algo": "bicubic"},
  "something else": {"keep": {"nested": [1, 2]}}
}`
	if err := os.WriteFile(path, []byte(start), 0644); err != nil {
		t.Fatal(err)
	}
	m, err := load_mutable_config(path)
	if err != nil {
		t.Fatal(err)
	}
	text := m.config_text()
	for _, want := range []string{
		"[probe]\nz_offset = 0.05\n",
		"[bed_mesh default]\n",
		"points =\n  0.1, -0.2\n  0.3, 0.4\n",
		"x_count = 2\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("config text lacks %q:\n%s", want, text)
		}
	}

	m.set("probe", "z_offset", "0.070")
	m.set("bed_mesh adaptive", "points", "\n  0.5, 0.6\n  0.7, 0.8")
	if !m.remove_section("bed_mesh default") {
		t.Error("removing a section that exists must say so")
	}
	if m.remove_section("bed_mesh default") {
		t.Error("removing it twice must not")
	}
	if err := m.save(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error("the temporary file must be gone after a save")
	}

	again, err := load_mutable_config(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := mutable_value_text(again.doc["probe"]["z_offset"]); got != "0.070" {
		t.Errorf("z_offset after reload: %q", got)
	}
	if _, ok := again.doc["bed_mesh default"]; ok {
		t.Error("the removed section came back")
	}
	if _, ok := again.doc["something else"]["keep"].(map[string]interface{}); !ok {
		t.Error("an entry the engine does not know must survive a save unchanged")
	}
	if got := again.config_text(); !strings.Contains(got, "points =\n  0.5, 0.6\n  0.7, 0.8\n") {
		t.Errorf("a saved multi-line value must read back as one:\n%s", got)
	}
}

func TestMutableFileInConfigSyntaxStaysInConfigSyntax(t *testing.T) {
	path := filepath.Join(t.TempDir(), "printer_mutable.cfg")
	start := "[probe]\nz_offset: 0.05\n\n[bed_mesh default]\npoints:\n  0.1, 0.2\n  0.3, 0.4\nx_count = 2\n"
	if err := os.WriteFile(path, []byte(start), 0644); err != nil {
		t.Fatal(err)
	}
	m, err := load_mutable_config(path)
	if err != nil {
		t.Fatal(err)
	}
	if !m.as_text {
		t.Fatal("a file that is not JSON must be taken as config text")
	}
	if got := m.doc["bed_mesh default"]["points"]; got != "\n0.1, 0.2\n0.3, 0.4" {
		t.Errorf("points: %q", got)
	}
	m.set("probe", "z_offset", "0.1")
	if err := m.save(); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
		t.Errorf("the file was rewritten as JSON:\n%s", raw)
	}
	if !strings.Contains(string(raw), "z_offset = 0.1\n") {
		t.Errorf("saved value missing:\n%s", raw)
	}
}

func TestMissingAndBrokenMutableFiles(t *testing.T) {
	dir := t.TempDir()
	m, err := load_mutable_config(filepath.Join(dir, "none.cfg"))
	if err != nil || len(m.doc) != 0 {
		t.Fatalf("a missing file is an empty one: %v %v", m, err)
	}
	broken := filepath.Join(dir, "broken.cfg")
	os.WriteFile(broken, []byte(`{"probe": {"z_offset": 0.05`), 0644)
	if _, err := load_mutable_config(broken); err == nil {
		t.Fatal("a cut-off file must be an error, not an empty calibration")
	}
}

// A saved value must win over the same option in printer.cfg, whether the
// config writes "option: value" or "option = value".
func TestMutableValueWinsOverTheConfigFile(t *testing.T) {
	pc := testPrinterConfig()
	regular := "[probe]\npin:PB15\nz_offset:0\nspeed = 4.0\n\n[bed_mesh]\nprobe_count: 7,7\n"
	saved := pc._build_config_wrapper("[probe]\nz_offset = 0.05\nspeed = 5\n", "printer.cfg")
	out := pc._strip_duplicates(regular, saved)
	for _, want := range []string{"#z_offset:0\n", "#speed = 4.0\n", "\npin:PB15\n", "\nprobe_count: 7,7\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("after stripping, the config lacks %q:\n%s", want, out)
		}
	}
	merged := pc._build_config_wrapper(out+"\n[probe]\nz_offset = 0.05\nspeed = 5\n", "printer.cfg")
	probe := merged.Getsection("probe")
	if got := probe.Getfloat("z_offset", 0., 0, 0, 0, 0, false); got != 0.05 {
		t.Errorf("z_offset = %v, want the saved 0.05", got)
	}
	if got := probe.Getfloat("speed", 0., 0, 0, 0, 0, false); got != 5 {
		t.Errorf("speed = %v, want the saved 5", got)
	}
}

// The stock program saves a bed map as one text with its rows divided by line ends and the first
// row right after the name. All rows must reach the config reader.
func TestAValueOfSeveralLinesKeepsAllItsLines(t *testing.T) {
	m := &mutableConfig{doc: map[string]map[string]interface{}{
		"bed_mesh default": {"points": "0.1, 0.2\n0.3, 0.4\n0.5, 0.6", "x_count": "2"},
	}}
	want := "[bed_mesh default]\npoints =\n  0.1, 0.2\n  0.3, 0.4\n  0.5, 0.6\nx_count = 2\n\n"
	if got := m.config_text(); got != want {
		t.Fatalf("config text is\n%q\nwant\n%q", got, want)
	}
}
