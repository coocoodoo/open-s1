package main

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestGhostTestGcode(t *testing.T) {
	for _, c := range []struct {
		kind   string
		nozzle float64
	}{{"PLA", 0.2}, {"PLA", 0.4}, {"PLA", 0.6}, {"ABS", 0.6}, {"PETG", 0.8}} {
		h, w := firstLayerFor(c.nozzle), math.Round(c.nozzle*1.1*100)/100
		code := GhostTestGcode(GhostTest{Type: c.kind, Nozzle: c.nozzle, Temp: 220, Accels: ghostAccels}, 60)
		full := filepath.Join(t.TempDir(), "x.gcode")
		_ = os.WriteFile(full, []byte(code), 0644)
		a, err := AnalyzeGcode(full, []string{"SET_VELOCITY_LIMIT"})
		if err != nil || len(a.Ignored) > 0 || a.NozzleTemp != 220 || a.BedTemp != 60 || len(a.Tools) != 1 || a.FlowTest {
			t.Fatalf("%v %+v", err, a)
		}
		var x, y, z, f, accel, plastic, seconds float64
		accels := map[int]float64{} // at which height the printer accelerates how hard
		outer := map[int]float64{}  // how far out the wall stands, per layer
		body := code[strings.Index(code, "G1 Z0.5 F600"):strings.LastIndex(code, "G92 E0")]
		for _, l := range strings.Split(body, "\n") {
			if v, ok := strings.CutPrefix(l, "SET_VELOCITY_LIMIT ACCEL="); ok {
				accel, _ = strconv.ParseFloat(strings.Fields(v)[0], 64)
			}
			if !strings.HasPrefix(l, "G1 ") {
				continue
			}
			nx, ny, e := x, y, 0.0
			for _, m := range reMove.FindAllStringSubmatch(l, -1) {
				v, _ := strconv.ParseFloat(m[2], 64)
				switch m[1] {
				case "X":
					nx = v
				case "Y":
					ny = v
				case "Z":
					z = v
				case "E":
					e = v
				}
			}
			if i := strings.LastIndex(l, " F"); i > 0 {
				f, _ = strconv.ParseFloat(l[i+2:], 64)
				f /= 60
			}
			d := math.Hypot(nx-x, ny-y)
			if d > 0 && accel > 0 {
				reach := math.Min(f, math.Sqrt(accel*d))
				seconds += d/reach + reach/accel
			}
			if e > 0 && d > 0 {
				plastic += e
				if per := e / d * filamentArea; per > w*h || per < w*h*0.75 {
					t.Fatalf("%.3f mm2 in a line of %.2f x %.2f", per, w, h)
				}
				if nx != x && ny != y {
					t.Fatalf("not along an axis: %s", l)
				}
				if per := f * w * h; per > 15.01 || f > 120 {
					t.Fatalf("%s: %.0f mm/s, %.1f mm3/s", c.kind, f, per)
				}
				layer := int(math.Round(z / h))
				accels[layer] = accel
				outer[layer] = math.Max(outer[layer], math.Max(math.Abs(nx-125), math.Abs(ny-125))+w/2)
			}
			x, y = nx, ny
		}
		each := int(math.Round(ghostSection / h))
		if len(accels) != each*7 || z < 26 || z > 30 {
			t.Fatalf("%d layers up to %.1f mm", len(accels), z)
		}
		for layer := 1; layer <= each*7; layer++ {
			section := (layer - 1) / each
			if accels[layer] != float64(ghostAccels[section]) {
				t.Errorf("layer %d belongs to section %d, but accelerates with %v", layer, section+1, accels[layer])
			}
			want := ghostSize / 2
			switch {
			case layer == 1:
				want = 0 // the brim, looked at below
			case (layer-1)%each == 0:
				want -= ghostGroove
			}
			if want > 0 && math.Abs(outer[layer]-want) > 0.002 {
				t.Errorf("layer %d stands %.3f mm out, want %.3f", layer, outer[layer], want)
			}
		}
		if b := outer[1] - ghostSize/2; b < 4*w*0.8 || b > 6*w {
			t.Errorf("the brim is %.1f mm wide", b)
		}
		grams := plastic * filamentArea / 1000 * 1.24
		t.Logf("%s %.1f: %.0f min, %.1f g, %.0f mm/s", c.kind, c.nozzle, seconds/60, grams, ghostSpeed(c.kind, w, h))
		if c.kind == "PLA" && c.nozzle == 0.6 && (seconds/60 > 16 || grams > 11.5) {
			t.Errorf("the pages promise 15 minutes and 11 g, it is %.1f min and %.1f g", seconds/60, grams)
		}
	}
}

func TestGhostTestPrintAndChoice(t *testing.T) {
	srv, eng, url := newCalServer(t)
	srv.settings.Update(func(c *OpenS1Settings) { c.AutoFlow = false })
	if code, m := post(t, url+"/opens1/ghosttest", `{"slot":3}`); code != 409 {
		t.Errorf("an empty slot was accepted: %d %v", code, m)
	}
	setHub(srv, eng, "", 0)
	eng.mu.Lock()
	hub := eng.status["filament_hub"].(map[string]any)["filament_hubs"].([]any)[0].(map[string]any)["slots"].([]any)[0].(map[string]any)
	kind := hub["type"]
	hub["type"] = "TPU"
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	if code, m := post(t, url+"/opens1/ghosttest", `{"slot":0}`); code != 409 || !strings.Contains(toString(m["error"].(map[string]any)["message"]), "too slowly") {
		t.Errorf("TPU was accepted: %d %v", code, m)
	}
	eng.mu.Lock()
	hub["type"] = kind
	eng.mu.Unlock()
	srv.klipper.pollOnce()
	srv.notices.add(Notice{Title: "Print finished", Text: "the last one", OK: true, Print: true})
	srv.notices.add(Notice{Title: "Flow calibration finished", OK: true})
	if code, m := post(t, url+"/opens1/ghosttest", `{"slot":0}`); code != 200 {
		t.Fatalf("%d %v", code, m)
	}
	if n := srv.notices.next(false); n == nil || n.Title != "Flow calibration finished" {
		t.Errorf("shown while the next print starts: %+v", n)
	} else {
		srv.notices.confirm(n.ID)
	}
	waitFor(t, "print start", func() bool {
		return strings.Contains(eng.sent(), `SDCARD_PRINT_FILE FILENAME="Ghosting test PLA.gcode"`)
	})
	waitFor(t, "preparation to end", func() bool { return srv.prep.snapshot()["active"] != true })
	b, _ := os.ReadFile(filepath.Join(eng.gcodeDir, "Ghosting test PLA.gcode"))
	if !strings.Contains(string(b), endWaitMark) {
		t.Error("the filament is not unloaded in pieces after the test")
	}

	srv.printEnded("complete", "Ghosting test PLA.gcode", "", 900)
	n := srv.notices.next(true)
	if n == nil || n.Page != "ghosttest" {
		t.Fatalf("%+v", n)
	}
	srv.notices.confirm(n.ID)
	for _, bad := range []string{`{"pad":0}`, `{"pad":8}`} {
		if code, _ := post(t, url+"/opens1/ghosttest/result", bad); code != 409 {
			t.Errorf("%s was accepted", bad)
		}
	}
	if code, m := post(t, url+"/opens1/ghosttest/result", `{"pad":4}`); code != 200 || m["accel"] != 3000.0 {
		t.Fatalf("%d %v", code, m)
	}
	if n := srv.notices.next(true); n == nil || !n.OK || !strings.Contains(n.Title, "3000") || !strings.Contains(n.Text, "Outer wall: 3000") || strings.Contains(n.Text, "belts") {
		t.Errorf("%+v", n)
	}
	if srv.ghostTest() != nil || srv.outerAccel() != 3000 || NewCalMemory(filepath.Dir(srv.settings.path)).data.OuterAccel != 3000 {
		t.Error("the choice was not saved")
	}
	srv.cal.update(func(d *calData) { d.Ghost = &GhostTest{Accels: ghostAccels, File: "Ghosting test PLA.gcode"} })
	if accel, err := srv.ChooseGhostSection(1); accel != 1000 || err != nil {
		t.Error(accel, err)
	}
	srv.cal.update(func(d *calData) { d.Ghost = &GhostTest{File: "Ghosting test PLA.gcode"} })
	if srv.printEnded("cancelled", "Ghosting test PLA.gcode", "", 3); srv.ghostTest() != nil {
		t.Error("a cancelled test asks for the best section")
	}
	if code, _ := post(t, url+"/opens1/ghosttest/result", `{"pad":3}`); code != 409 {
		t.Error("there is nothing to choose any more")
	}
}

func TestCalibrationButtonsOpenTheirPages(t *testing.T) {
	a, _ := touchFixture(t)
	for id, page := range map[string]string{"cal_1": "flowcal", "cal_2": "layertest", "cal_3": "flowtest", "cal_4": "filaments", "cal_7": "ghosttest"} {
		a.show("settings/calibration")
		for _, b := range a.buttons {
			if b.ID == id {
				b.Action()
				break
			}
		}
		if a.tab != "settings" || a.sub != page {
			t.Errorf("%s opens %s/%s, want %s", id, a.tab, a.sub, page)
		}
	}
}
