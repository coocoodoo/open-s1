package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAFilamentIsFoundHoweverItIsSpelled(t *testing.T) {
	for in, want := range map[string]string{"PLA SILK": "PLA Silk", "pla-silk": "PLA Silk", " PLA  Silk ": "PLA Silk", "petg": "PETG",
		"PLA HIGH SPEED": "PLA High Speed", "abs-gf": "ABS-GF", "PLA+": "PLA+", "PA-cf": "PA-CF", "Moon dust": "Moon dust", "": ""} {
		if k, g := kindOf(in); k.Name != want || (g >= 0) != (want != "" && want != "Moon dust") {
			t.Errorf("%q is %q (group %d), want %q", in, k.Name, g, want)
		}
	}
	// What OrcaSlicer prints it with. A material of our own goes to the one it is based on.
	for in, want := range map[string]string{"PLA SILK": "PLA Silk", "PLA Wood": "PLA", "PLA Sparkle": "PLA", "ABS-GF": "ABS", "PETG-GF": "PETG", "Moon dust": ""} {
		if k := orcaKind(in); k.Orca != want || (k.OrcaID == "") != (want == "") {
			t.Errorf("%q becomes %+v, want Generic %s", in, k, want)
		}
	}
	seen := map[string]string{}
	for _, g := range filamentGroups {
		if len(g.Kinds) > 8 {
			t.Errorf("%s: more than fit on the touchscreen", g.Name)
		}
		for _, k := range g.Kinds {
			if id, ok := seen[k.Orca]; len(k.OrcaID) != 8 || ok && id != k.OrcaID {
				t.Errorf("%s: id %q", k.Name, k.OrcaID)
			}
			seen[k.Orca] = k.OrcaID
		}
	}
	if len(filamentColors) != 24 {
		t.Errorf("%d colours, the touchscreen has room for 24", len(filamentColors))
	}
}

// With a 0.6 mm nozzle the slots point at the presets in profiles/0.6_nozzle, else at the ones that
// OrcaSlicer brings along.
func TestTheSlotsPointAtPresetsThatAreThere(t *testing.T) {
	for _, g := range filamentGroups {
		for _, k := range g.Kinds {
			if name, id := orcaPreset(k.Name, 0.4); name != "Generic "+k.Orca || id != k.OrcaID {
				t.Errorf("%s, 0.4 mm: %s %s", k.Name, name, id)
			}
			name, id := orcaPreset(k.Name, 0.6)
			if strings.HasPrefix(name, "Generic ") {
				continue // there is none of our own
			}
			b, err := os.ReadFile("profiles/0.6_nozzle/" + name + ".json")
			var p map[string]any
			if err != nil || json.Unmarshal(b, &p) != nil || p["filament_id"] != id || p["inherits"] != "" || p["name"] != name {
				t.Errorf("%s: %s is not the preset %s (%v)", k.Name, name, id, err)
			}
		}
	}
	if name, id := orcaPreset("Moon dust", 0.6); name != "" || id != "" {
		t.Errorf("%s %s", name, id)
	}
}

func TestShortMaterialNamesStandAlone(t *testing.T) {
	for kind, want := range map[string]float64{"PLA": 220, "PLA Sparkle": 220, "PLA Silk": 230, "Silk PLA": 230, "PA": 270, "PA6-CF": 270, "PAHT-CF": 270,
		"PC": 270, "PCTG": 250, "PETG-CF": 240, "ABS-GF": 255, "TPU95A": 215, "": 220} {
		if got, _ := usualTemps(kind); got != want {
			t.Errorf("%s: %.0f°C, want %.0f", kind, got, want)
		}
	}
}

func TestSettingWhatIsInASlot(t *testing.T) {
	_, eng, ts := newTestServer(t, aceStatus("0-0", [2]string{"ready", "PLA"}, [2]string{"ready", "ABS"}, [2]string{"empty", ""}))
	code, m := post(t, ts.URL+"/opens1/ace/slot/info", `{"index":1,"type":"pla silk","color":[255,127,181]}`)
	p := eng.lastParams("filament_hub/set_filament_info")
	if code != 200 || p["type"] != "PLA Silk" || p["index"] != 1.0 || m["preset"] != "PLA Silk @OpenS1 0.6" {
		t.Fatalf("%d %v, the engine got %v", code, m, p)
	}
	// Only the colour, or only the material: the other one stays.
	post(t, ts.URL+"/opens1/ace/slot/info", `{"index":1,"color":[1,2,3]}`)
	if p := eng.lastParams("filament_hub/set_filament_info"); p["type"] != "PLA Silk" {
		t.Errorf("a new colour changed the material: %v", p)
	}
	post(t, ts.URL+"/opens1/ace/slot/info", `{"index":1,"type":"PETG"}`)
	if c, _ := eng.lastParams("filament_hub/set_filament_info")["color"].(map[string]any); c["R"] != 1.0 {
		t.Errorf("a new material changed the colour: %v", c)
	}
	for body, why := range map[string]string{
		`{"index":3,"type":"PLA"}`: "a slot that is not there", `{"index":7,"type":"PLA"}`: "slot 8", `{"index":1,"type":"PLA\n!"}`: "a name with signs",
		`{"index":1,"type":"PLA","color":[1,2,900]}`: "an impossible colour", `{"index":1,"tag":true}`: "a spool without a tag", `{`: "nonsense",
	} {
		if code, _ := post(t, ts.URL+"/opens1/ace/slot/info", body); code < 400 {
			t.Errorf("%s was accepted", why)
		}
	}
}

func TestTheTagOfASpoolCountsAgain(t *testing.T) {
	st := aceStatus("", [2]string{"ready", "PLA"})
	st["filament_hub"].(map[string]any)["filament_hubs"].([]any)[0].(map[string]any)["slots"].([]any)[0].(map[string]any)["rfid"] = 2
	_, eng, ts := newTestServer(t, st)
	if code, m := post(t, ts.URL+"/opens1/ace/slot/info", `{"index":0,"tag":true}`); code != 200 || eng.lastParams("filament_hub/filament_recognition")["index"] != 0.0 {
		t.Errorf("%d %v", code, m)
	}
}

// OrcaSlicer 2.5.5 reads the slots the way this test does (MoonrakerPrinterAgent.cpp).
func TestOrcaSlicerReadsTheSlots(t *testing.T) {
	st := aceStatus("", [2]string{"ready", "PLA"}, [2]string{"ready", "PLA SILK"}, [2]string{"empty", "PETG"}, [2]string{"ready", "ABS-GF"})
	_, _, ts := newTestServer(t, st)
	get := func(path string) (int, map[string]any) {
		res, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("%s: %s", path, b)
		}
		return res.StatusCode, m
	}
	code, m := get("/server/database/item?namespace=lane_data")
	res, _ := m["result"].(map[string]any)
	lanes, _ := res["value"].(map[string]any)
	if code != 200 || len(lanes) != 4 {
		t.Fatalf("%d %v", code, m)
	}
	for name, want := range map[string][4]string{
		"lane1": {"0", "PLA", "POS1PLA", "#FFFFFF"}, "lane2": {"1", "PLA", "POS1PLS", "#FFFFFF"},
		"lane3": {"2", "", "", ""}, "lane4": {"3", "ABS", "POS1ABS", "#FFFFFF"},
	} {
		l, _ := lanes[name].(map[string]any)
		id, _ := l["filament_id"].(string)
		if got := [4]string{l["lane"].(string), l["material"].(string), id, l["color"].(string)}; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if code, m := get("/server/database/item?namespace=lane_data&key=lane2"); code != 200 || !strings.Contains(toString(m["result"].(map[string]any)["key"]), "lane2") {
		t.Errorf("one lane: %d %v", code, m)
	}
	if code, _ := get("/server/database/item?namespace=mainsail"); code != 404 {
		t.Errorf("a part of the database that is not there: %d", code)
	}
	if _, m := get("/server/database/list"); len(m["result"].(map[string]any)["namespaces"].([]any)) != 1 {
		t.Errorf("%v", m)
	}

	// Without an ACE there is nothing to synchronise.
	_, _, ts = newTestServer(t, map[string]any{"print_stats": map[string]any{"state": "standby"}})
	if code, _ := get("/server/database/item?namespace=lane_data"); code != 404 {
		t.Errorf("no ACE: %d", code)
	}
}

func TestAFileFromSynchronisedFilamentsTakesTheirSlots(t *testing.T) {
	green, pink, dark := [3]int{0, 187, 49}, [3]int{255, 127, 181}, [3]int{33, 39, 33}
	slots := []AceSlot{{Index: 0, Status: "ready", Type: "PLA", Color: green, Loaded: true}, {Index: 1, Status: "ready", Type: "PLA Silk", Color: pink},
		{Index: 2, Status: "ready", Type: "ABS-GF", Color: dark}, {Index: 3, Status: "ready", Type: "PETG", Color: dark}}
	head := func(colour, name, kind string) *GcodeAnalysis {
		a := &GcodeAnalysis{Tools: []int{0}}
		for _, l := range []string{"; filament_colour = " + colour, "; filament_settings_id = " + name, "; filament_type = " + kind} {
			a.readComment(l)
		}
		return a
	}
	for _, c := range []struct {
		why  string
		a    *GcodeAnalysis
		want int
	}{
		{"silk, and its colour", head("#FF7FB5", `"Generic PLA Silk @System"`, "PLA"), 1},
		{"its colour, with a preset of the user", head("#FF7FB5", `"PLA @OpenS1 0.6"`, "PLA"), 1},
		{"silk in any colour", head("#26A69A", `"PLA Silk @OpenS1 0.6"`, "PLA"), 1},
		{"plain PLA in any colour", head("#26A69A", `"PLA @OpenS1 0.6"`, "PLA"), 0},
		{"the colour of another material", head("#212721", `"ABS @OpenS1 0.6"`, "ABS"), 2},
	} {
		m, err := MapToolsToSlots(c.a, slots, nil)
		if err != nil || m[0] != c.want {
			t.Errorf("%s: slot %d, want %d (%v)", c.why, m[0]+1, c.want+1, err)
		}
	}
	// All four at once, in the order of the slots.
	all := head("#00BB31;#FF7FB5;#212721;#212721", `"PLA";"Generic PLA Silk @System";"Generic ABS @System";"PETG"`, "PLA;PLA;ABS;PETG")
	all.Tools = []int{0, 1, 2, 3}
	m, err := MapToolsToSlots(all, slots, nil)
	for i := range 4 {
		if err != nil || m[i] != i {
			t.Fatalf("%v %v", m, err)
		}
	}
}

func TestSettingASlotOnTheTouchscreen(t *testing.T) {
	a, eng := touchFixture(t)
	setPrintState(a.srv, eng, map[string]any{"state": "standby"}, nil)
	tap := func(id string) {
		t.Helper()
		a.render()
		for i := len(a.buttons) - 1; i >= 0; i-- {
			if b := a.buttons[i]; b.ID == id {
				x, y := b.Rect.X+b.Rect.W/2, b.Rect.Y+b.Rect.H/2
				a.handleTouch(TouchEvent{X: x, Y: y, Down: true})
				a.handleTouch(TouchEvent{X: x, Y: y})
				a.render()
				return
			}
		}
		t.Fatalf("no button %s on %s/%s", id, a.tab, a.sub)
	}
	a.show("filament")
	tap("a_e1")
	if a.sub != "slot" || a.edit == nil || a.edit.slot != 1 || a.edit.kind != "ABS" || a.edit.group != 2 {
		t.Fatalf("%s %+v", a.sub, a.edit)
	}
	// A group at the top chooses its plain material, and the one from before comes back with its group.
	for _, c := range []struct{ id, kind string }{{"s_g1", "PETG"}, {"s_g3", ""}, {"s_g2", "ABS"}, {"s_g0", "PLA"}} {
		if tap(c.id); a.edit.kind != c.kind {
			t.Fatalf("%s chose %q, want %q", c.id, a.edit.kind, c.kind)
		}
	}
	tap("s_k2")
	tap("s_c20")
	tap("s_save")
	waitFor(t, "the engine to be told", func() bool { return eng.lastParams("filament_hub/set_filament_info") != nil })
	p := eng.lastParams("filament_hub/set_filament_info")
	if c, _ := p["color"].(map[string]any); p["type"] != "PLA Silk" || p["index"] != 1.0 || c["R"] != 255.0 || c["G"] != 127.0 || c["B"] != 181.0 {
		t.Errorf("%v", p)
	}
	if a.sub != "" || a.edit != nil {
		t.Errorf("still on the page: %s", a.sub)
	}
	// Leaving without saving changes nothing.
	eng.mu.Lock()
	eng.calls = nil
	eng.mu.Unlock()
	tap("a_e0")
	tap("s_c0")
	tap("s_dark")
	if a.edit.color != tint([3]int{255, 255, 255}, false) {
		t.Errorf("darker: %v", a.edit.color)
	}
	tap("back")
	time.Sleep(50 * time.Millisecond)
	if p := eng.lastParams("filament_hub/set_filament_info"); p != nil || a.edit != nil {
		t.Errorf("saved by leaving the page: %v", p)
	}
	// The chosen spool again is the same as its pencil; an empty slot has nothing to change.
	tap("a_0")
	if a.sub != "slot" {
		t.Error("the second tap on a spool does not open it")
	}
	tap("back")
	tap("a_e3")
	if a.sub == "slot" {
		t.Error("an empty slot can be changed")
	}
}

func TestTheSlotPageFitsAndEveryNameCanBeRead(t *testing.T) {
	a, _ := touchFixture(t)
	for g, group := range filamentGroups {
		a.show("filament/slot")
		a.edit.group = g
		a.render()
		for _, b := range a.buttons {
			if r := b.Rect; strings.HasPrefix(b.ID, "s_") && (r.X < pageX || r.X+r.W > pageR || r.Y+r.H > 480 || r.W < 44 || r.H < 44) {
				t.Errorf("%s: %+v", b.ID, r)
			}
		}
		for _, k := range group.Kinds {
			if w, _ := a.canvas.MeasureTTF(FontSMBold, k.Name); w > 118 {
				t.Errorf("%s is %d wide", k.Name, w)
			}
		}
	}
}

// The real ACE says 720 minutes in all and 37985 seconds left.
func TestTheDryerCountsInMinutes(t *testing.T) {
	kc := &KlipperClient{status: map[string]any{}}
	show := func(status string, whole, left float64) string {
		kc.mergeStatus(map[string]any{"filament_hub": map[string]any{"filament_hubs": []any{map[string]any{"id": 0, "slots": []any{},
			"dryer_status": map[string]any{"status": status, "target_temp": 55.0, "duration": whole, "remain_time": left}}}}})
		_, _, hub := hubState(kc.GetStatusSnapshot())
		text, _ := dryerText(hub)
		return text
	}
	for _, c := range []struct {
		status      string
		whole, left float64
		want        string
	}{
		{"drying", 720, 37985, "55°C, 10h 34m left"},
		{"drying", 720, 600, "55°C, 10m left"}, // fewer than the 720, and still seconds
		{"drying", 720, 30, "55°C, 1m left"},
		{"stop", 0, 0, "Dryer off"},
		{"drying", 240, 200, "55°C, 3h 20m left"}, // one that counts in minutes
	} {
		if got := show(c.status, c.whole, c.left); got != c.want {
			t.Errorf("%v of %v: %s, want %s", c.left, c.whole, got, c.want)
		}
	}
}
