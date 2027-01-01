package main

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func getMap(t *testing.T, u string) map[string]any {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if json.Unmarshal(b, &out) != nil {
		t.Fatalf("%s: %s", u, b)
	}
	return out
}

func TestWhatIsPrintedIsTakenOffTheSpool(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"}, [2]string{"empty", ""}))
	now := time.Now()
	look := func(ps map[string]any, hub map[string]any) {
		setPrintState(srv, eng, ps, nil)
		if hub != nil {
			eng.mu.Lock()
			for k, v := range hub {
				eng.setLocked("filament_hub", k, v)
			}
			eng.mu.Unlock()
			srv.klipper.pollOnce()
		}
		now = now.Add(time.Second)
		srv.tickSpools(now)
	}
	left := func(key string) float64 {
		g, ok := srv.spools.left(key)
		if !ok {
			return -1
		}
		return g
	}
	for _, bad := range []string{`{"slot":"zero","left":5}`, `{"slot":"99","left":5}`, `{"slot":"0","left":-5}`, `{"slot":"0","left":99999}`} {
		if code, _ := post(t, ts.URL+"/opens1/ace/spools", bad); code != 400 {
			t.Errorf("%s was taken", bad)
		}
	}
	if code, m := post(t, ts.URL+"/opens1/ace/spools", `{"slot":"0","left":500}`); code != 200 || toFloat(m["left"].(map[string]any)["0"]) != 500 {
		t.Fatalf("%d %v", code, m)
	}
	post(t, ts.URL+"/opens1/ace/spools", `{"slot":"1","left":100}`)

	look(map[string]any{"state": "printing", "filename": "a.gcode", "filament_used": 10000.0}, nil)
	want := 500 - gramsOf(10000, "PLA")
	if math.Abs(left("0")-want) > 0.01 || want > 471 || want < 469 {
		t.Errorf("10 m of PLA: %g left, want %g", left("0"), want)
	}
	look(map[string]any{"state": "printing", "filename": "a.gcode", "filament_used": 9999.8}, nil) // a retraction
	if math.Abs(left("0")-want) > 0.01 {
		t.Error("a retraction was counted")
	}
	// The change to slot 2: for a while nothing is loaded.
	look(map[string]any{"state": "printing", "filename": "a.gcode", "filament_used": 10000.0}, map[string]any{"current_filament": ""})
	look(map[string]any{"state": "printing", "filename": "a.gcode", "filament_used": 12000.0}, map[string]any{"current_filament": "0-1"})
	if math.Abs(left("0")-want) > 0.01 {
		t.Error("slot 1 pays for slot 2")
	}
	if got := 100 - gramsOf(2000+purgeAtLoad, "ABS"); math.Abs(left("1")-got) > 0.01 {
		t.Errorf("slot 2: %g, want %g", left("1"), got)
	}
	look(map[string]any{"state": "complete", "filename": "a.gcode", "filament_used": 13000.0}, nil)
	done := 100 - gramsOf(3000+purgeAtLoad, "ABS")
	if math.Abs(left("1")-done) > 0.01 {
		t.Errorf("the end of the print: %g, want %g", left("1"), done)
	}
	for i := 0; i < 5; i++ {
		look(map[string]any{"state": "complete", "filename": "a.gcode", "filament_used": 13000.0}, nil)
	}
	if math.Abs(left("1")-done) > 0.01 {
		t.Error("a print that is over is counted again")
	}

	// Open S1 starts anew: nothing is lost and nothing counts twice.
	srv.spools = newSpoolBook(filepath.Dir(srv.spools.path))
	look(map[string]any{"state": "complete", "filename": "a.gcode", "filament_used": 13000.0}, nil)
	if math.Abs(left("1")-done) > 0.01 || math.Abs(left("0")-want) > 0.01 {
		t.Errorf("after a restart %g and %g", left("0"), left("1"))
	}
	// The same file once more.
	look(map[string]any{"state": "printing", "filename": "a.gcode", "filament_used": 1000.0}, nil)
	if math.Abs(left("1")-(done-gramsOf(1000, "ABS"))) > 0.01 {
		t.Errorf("the second print of a file: %g", left("1"))
	}

	// The spool on the holder.
	post(t, ts.URL+"/opens1/ace/spools", `{"slot":"ext","left":50}`)
	look(map[string]any{"state": "printing", "filename": "b.gcode", "filament_used": 100000.0}, map[string]any{"ext_spool": 1})
	if left("ext") != 0 {
		t.Errorf("less than nothing: %g", left("ext"))
	}
}

func TestASpoolThatRanOutIsForgotten(t *testing.T) {
	srv, eng, _ := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"}))
	setPrintState(srv, eng, map[string]any{"state": "standby"}, nil)
	_ = srv.spools.set("0", 40)
	_ = srv.spools.set("1", 700)
	eng.mu.Lock()
	eng.changeSlotLocked(0, map[string]any{"status": "empty"})
	eng.changeSlotLocked(1, map[string]any{"status": "empty"})
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	for i := 0; i < 2; i++ {
		srv.tickSpools(time.Now())
	}
	if _, known := srv.spools.left("0"); !known {
		t.Error("forgotten at the first look: the ACE may just be reading it")
	}
	for i := 0; i < 3; i++ {
		srv.tickSpools(time.Now())
	}
	if _, known := srv.spools.left("0"); known {
		t.Error("the empty spool still has an amount, and the next one would inherit it")
	}
	if g, _ := srv.spools.left("1"); g != 700 {
		t.Error("a full spool was taken out for drying, and its amount is gone")
	}
}

func TestAPrintThatNeedsMoreThanThereIs(t *testing.T) {
	srv, eng, ts := newTestServer(t, aceStatus("", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"}, [2]string{"ready", "PLA"}))
	body := "G9111 bedTemp=60 extruderTemp=220\nT0\nG1 X10 Y10 E2 F600\n; filament used [g] = 85.20\n; filament_type = PLA\n; filament_colour = #FFFFFF\n"
	if err := os.WriteFile(filepath.Join(srv.gcodeDir, "big.gcode"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	check := func() string {
		m := getMap(t, ts.URL+"/opens1/print/check?filename="+url.QueryEscape("big.gcode"))
		list, _ := m["short"].([]any)
		var out []string
		for _, v := range list {
			out = append(out, toString(v))
		}
		return strings.Join(out, " ")
	}
	if got := check(); got != "" {
		t.Errorf("nobody said what is on the spool, and the page says %q", got)
	}
	m := getMap(t, ts.URL+"/opens1/print/check?filename=big.gcode")
	slot := int(toFloat(m["mapping"].(map[string]any)["0"]))
	_ = srv.spools.set(strconv.Itoa(slot), 200)
	if got := check(); got != "" {
		t.Errorf("200 g are enough: %q", got)
	}
	_ = srv.spools.set(strconv.Itoa(slot), 40)
	if got := check(); !strings.Contains(got, "about 40 g left") || !strings.Contains(got, "needs 85 g") || strings.Contains(got, "goes on") {
		t.Errorf("the page says %q", got)
	}
	eng.mu.Lock()
	eng.setLocked("filament_hub", "auto_refill", 1)
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	if got := check(); !strings.Contains(got, "goes on with slot") {
		t.Errorf("two slots have the same filament, and the page says %q", got)
	}
	waitFor(t, "the touchscreen's warning", func() bool { return strings.Contains(srv.spoolWarning("big.gcode"), "needs 85 g") })

	a := &GcodeAnalysis{FilamentGrams: []float64{3, 7}, Tools: []int{3, 1}}
	if a.needs(1) != 3 || a.needs(3) != 7 || a.needs(0) != 3 {
		t.Errorf("two filaments in use: %g %g", a.needs(1), a.needs(3))
	}
	a = &GcodeAnalysis{FilamentGrams: []float64{3, 0, 0, 7}, Tools: []int{0, 3}}
	if a.needs(0) != 3 || a.needs(3) != 7 || a.needs(9) != 0 {
		t.Error("a list of all filaments")
	}
}
