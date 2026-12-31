package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
)

// What is in each slot: the list of materials and colours to choose from on the touchscreen and
// the web page, saving the choice in the motion engine, and telling OrcaSlicer about it.

// filamentKind is one material. Orca names the "Generic" preset of OrcaSlicer it is printed with,
// and OrcaID is that preset's id in OrcaSlicer's own filament library.
type filamentKind struct {
	Name   string
	Orca   string
	OrcaID string
}

// ownPresets are the ids of the filament presets in profiles/0.6_nozzle (tools/make_profiles.py),
// by the preset of OrcaSlicer they are made from: "PLA Silk @OpenS1 0.6". OrcaSlicer takes its
// "Generic" ones by itself when they were not imported.
var ownPresets = map[string]string{
	"PLA": "POS1PLA", "PLA Matte": "POS1PLA", "PLA High Speed": "POS1PLH", "PLA Silk": "POS1PLS",
	"PETG": "POS1PET", "PETG HF": "POS1PET", "ABS": "POS1ABS", "ASA": "POS1ASA", "TPU": "POS1TPU",
}

type filamentGroup struct {
	Name  string
	Kinds []filamentKind
}

// The spelling is that of OrcaSlicer and of the engine ("PLA Silk"): both compare the names.
var filamentGroups = []filamentGroup{
	{"PLA", []filamentKind{
		{"PLA", "PLA", "OFDSrzZ8"},
		{"PLA+", "PLA", "OFDSrzZ8"},
		{"PLA Silk", "PLA Silk", "OFesA6rF"},
		{"PLA Matte", "PLA Matte", "OFmY0l6t"},
		{"PLA High Speed", "PLA High Speed", "OFmpMwxS"},
		{"PLA-CF", "PLA-CF", "OFWbdGsC"},
		{"PLA Wood", "PLA", "OFDSrzZ8"},
		{"PLA Glow", "PLA", "OFDSrzZ8"},
	}},
	{"PETG", []filamentKind{
		{"PETG", "PETG", "OFYPdQJh"},
		{"PETG HF", "PETG HF", "OF7lOgYF"},
		{"PETG-CF", "PETG-CF", "OFoYSJKi"},
		{"PETG-GF", "PETG", "OFYPdQJh"},
		{"PCTG", "PCTG", "OFu1evlr"},
	}},
	{"ABS, ASA", []filamentKind{
		{"ABS", "ABS", "OFY9muEs"},
		{"ABS-GF", "ABS", "OFY9muEs"},
		{"ABS-CF", "ABS", "OFY9muEs"},
		{"ASA", "ASA", "OFLPAxz3"},
		{"ASA-GF", "ASA", "OFLPAxz3"},
		{"ASA-CF", "ASA", "OFLPAxz3"},
	}},
	{"Other", []filamentKind{
		{"TPU", "TPU", "OFgbpcy9"},
		{"PA", "PA", "OFg8ndtj"},
		{"PA-CF", "PA-CF", "OFQLcbps"},
		{"PC", "PC", "OFLakOUI"},
		{"PP", "PP", "OF1UNk9P"},
		{"PVA", "PVA", "OFDvXujf"},
		{"HIPS", "HIPS", "OFsFon5l"},
	}},
}

type filamentColor struct {
	Name string `json:"name"`
	RGB  [3]int `json:"rgb"`
}

// Eight to a row on the touchscreen.
var filamentColors = []filamentColor{
	{"White", [3]int{255, 255, 255}}, {"Ivory", [3]int{243, 233, 210}}, {"Silver", [3]int{200, 203, 208}}, {"Grey", [3]int{138, 143, 152}},
	{"Black", [3]int{33, 39, 33}}, {"Brown", [3]int{122, 75, 42}}, {"Beige", [3]int{201, 162, 122}}, {"Gold", [3]int{212, 166, 58}},
	{"Red", [3]int{224, 32, 43}}, {"Orange", [3]int{255, 122, 26}}, {"Yellow", [3]int{255, 210, 31}}, {"Lime", [3]int{155, 214, 28}},
	{"Green", [3]int{0, 187, 49}}, {"Teal", [3]int{0, 169, 157}}, {"Light blue", [3]int{53, 182, 242}}, {"Blue", [3]int{31, 91, 216}},
	{"Navy", [3]int{27, 42, 107}}, {"Purple", [3]int{122, 63, 196}}, {"Lavender", [3]int{183, 154, 232}}, {"Magenta", [3]int{214, 32, 143}},
	{"Pink", [3]int{255, 127, 181}}, {"Peach", [3]int{255, 177, 153}}, {"Copper", [3]int{184, 104, 60}}, {"Dark green", [3]int{20, 92, 54}},
}

// kindOf finds a material by name, however it is spelled: the ACE writes some in capital letters,
// and OrcaSlicer some with a dash. group is -1 for one that is not in the list.
func kindOf(name string) (k filamentKind, group int) {
	same := func(s string) string {
		return strings.ReplaceAll(strings.ToUpper(strings.Join(strings.Fields(s), " ")), "-", " ")
	}
	want := same(name)
	for i, g := range filamentGroups {
		for _, k := range g.Kinds {
			if same(k.Name) == want {
				return k, i
			}
		}
	}
	return filamentKind{Name: strings.TrimSpace(name)}, -1
}

// orcaKind is the preset of OrcaSlicer for any material: the one of its base for a material that is
// not in the list, and no id for one that nobody knows.
func orcaKind(name string) filamentKind {
	if k, g := kindOf(name); g >= 0 {
		return k
	}
	base, g := kindOf(baseMaterial(name))
	if g < 0 {
		return filamentKind{Name: strings.TrimSpace(name)}
	}
	return filamentKind{Name: strings.TrimSpace(name), Orca: base.Orca, OrcaID: base.OrcaID}
}

// orcaPreset is the preset that OrcaSlicer takes when it synchronises its filaments, and its id.
func orcaPreset(kind string, nozzle float64) (name, id string) {
	k := orcaKind(kind)
	if own := ownPresets[k.Orca]; own != "" && math.Abs(nozzle-0.6) < 0.01 {
		base := map[string]string{"PLA Matte": "PLA", "PETG HF": "PETG"}[k.Orca]
		return nonEmpty(base, k.Orca) + " @OpenS1 0.6", own
	}
	if k.Orca == "" {
		return "", ""
	}
	return "Generic " + k.Orca, k.OrcaID
}

func nozzleOf(st map[string]any) float64 {
	ext, _ := st["extruder"].(map[string]any)
	return toFloat(ext["Nozzle_diameter"])
}

// finish is how the surface of a filament looks when that is what somebody buys it for. It prints
// like the plain one, but it is not what the file was made for.
func finish(name string) string {
	up := strings.ToUpper(name)
	for _, f := range []string{"SILK", "MATTE"} {
		if strings.Contains(up, f) {
			return f
		}
	}
	return ""
}

// colorName is the nearest colour of the list.
func colorName(c [3]int) string {
	best, name := 1e9, ""
	for _, p := range filamentColors {
		if d := colorDistance(c, p.RGB); d < best {
			best, name = d, p.Name
		}
	}
	return name
}

// tint makes a colour lighter (up) or darker, a step at a time.
func tint(c [3]int, up bool) [3]int {
	for i, v := range c {
		if up {
			c[i] = min(255, v+max(6, (255-v)/6))
		} else {
			c[i] = max(0, v-max(6, v/6))
		}
	}
	return c
}

// setSlotFilament tells the engine what is in a slot, and remembers it for the other engine.
func (s *OpenS1Server) setSlotFilament(slot int, kind string, color [3]int) error {
	k, _ := kindOf(kind)
	if k.Name == "" {
		return errors.New("choose a material")
	}
	if len(k.Name) > 24 {
		return errors.New("the name of the material is too long")
	}
	for _, r := range k.Name {
		if !strings.ContainsRune(" +-_/.", r) && (r > 'z' || r < '0' || (r > '9' && r < 'A') || (r > 'Z' && r < 'a')) {
			return errors.New("the name of the material can only have letters, numbers and + - _ / .")
		}
	}
	for _, v := range color {
		if v < 0 || v > 255 {
			return errors.New("that is not a colour")
		}
	}
	if _, ok := findSlot(s.klipper.GetStatusSnapshot(), slot); !ok {
		return fmt.Errorf("there is no slot %d", slot+1)
	}
	if err := s.sendSlot(slot, k.Name, color); err != nil {
		return err
	}
	s.slots.note(slot, slotNote{Type: k.Name, Color: color}, s.whichEngine())
	s.klipper.pollOnce() // so that every screen shows it at once
	return nil
}

func (s *OpenS1Server) sendSlot(slot int, kind string, color [3]int) error {
	_, err := s.klipper.Call("filament_hub/set_filament_info", map[string]any{
		"id": slot / 4, "index": slot % 4, "type": kind,
		"color": map[string]int{"R": color[0], "G": color[1], "B": color[2]},
	}, 5*time.Second)
	if err != nil {
		return errors.New(ExplainEngineError(err))
	}
	return nil
}

func (s *OpenS1Server) sendSpoolTag(slot int) error {
	_, err := s.klipper.Call("filament_hub/filament_recognition", map[string]any{"id": slot / 4, "index": slot % 4}, 5*time.Second)
	if err != nil {
		return errors.New(ExplainEngineError(err))
	}
	return nil
}

// useSpoolTag forgets what was entered for a slot. What the ACE reads from the tag of the spool counts again.
func (s *OpenS1Server) useSpoolTag(slot int) error {
	sl, ok := findSlot(s.klipper.GetStatusSnapshot(), slot)
	if !ok {
		return fmt.Errorf("there is no slot %d", slot+1)
	}
	if !sl.Tagged {
		return fmt.Errorf("the spool in slot %d has no tag that the ACE can read", slot+1)
	}
	if err := s.sendSpoolTag(slot); err != nil {
		return err
	}
	s.slots.note(slot, slotNote{Tag: true}, s.whichEngine())
	s.klipper.pollOnce()
	return nil
}

// laneData is the slots as OrcaSlicer asks for them when it synchronises its filaments with the
// printer (namespace "lane_data" of Moonraker's database). An empty slot has no material.
//
// The material must be the plain type of the preset, "PLA" for silk and "ABS" for ABS-GF: with a part
// on the plate OrcaSlicer looks for the slot of each filament by type and colour, and finds none for a
// type that no preset has. What makes it silk is filament_id.
func laneData(st map[string]any) map[string]any {
	slots, _, _ := hubState(st)
	lanes := map[string]any{}
	for _, sl := range slots {
		lane := map[string]any{"lane": fmt.Sprint(sl.Index), "material": "", "color": ""}
		if sl.Status != "" && sl.Status != "empty" && sl.Type != "" {
			plain, _, _ := strings.Cut(orcaKind(sl.Type).Orca, " ")
			lane["material"] = nonEmpty(plain, sl.Type)
			lane["color"] = fmt.Sprintf("#%02X%02X%02X", sl.Color[0]&255, sl.Color[1]&255, sl.Color[2]&255)
			if _, id := orcaPreset(sl.Type, nozzleOf(st)); id != "" {
				lane["filament_id"] = id
			}
		}
		lanes[fmt.Sprintf("lane%d", sl.Index+1)] = lane
	}
	return lanes
}

// databaseItem answers for the only part of Moonraker's database that there is.
func (s *OpenS1Server) databaseItem(namespace, key string) (map[string]any, error) {
	if namespace == "lane_data" {
		lanes := laneData(s.klipper.GetStatusSnapshot())
		if key == "" && len(lanes) > 0 {
			return map[string]any{"namespace": namespace, "key": nil, "value": lanes}, nil
		}
		if lane, ok := lanes[key]; ok {
			return map[string]any{"namespace": namespace, "key": key, "value": lane}, nil
		}
		if len(lanes) > 0 {
			return nil, fmt.Errorf("Key '%s' in namespace 'lane_data' not found", key)
		}
	}
	return nil, fmt.Errorf("Namespace '%s' not found", namespace)
}

func (s *OpenS1Server) databaseNamespaces() []string {
	if len(laneData(s.klipper.GetStatusSnapshot())) > 0 {
		return []string{"lane_data"}
	}
	return []string{}
}

func (s *OpenS1Server) registerFilamentRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/server/database/list", func(w http.ResponseWriter, r *http.Request) {
		s.writeMoonraker(w, map[string]any{"namespaces": s.databaseNamespaces(), "backups": []string{}})
	})
	mux.HandleFunc("/server/database/item", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "the slots are set on the printer or its web page")
			return
		}
		item, err := s.databaseItem(r.URL.Query().Get("namespace"), r.URL.Query().Get("key"))
		if err != nil {
			s.writeError(w, http.StatusNotFound, err.Error())
			return
		}
		s.writeMoonraker(w, item)
	})
	// The materials and colours to choose from.
	mux.HandleFunc("/opens1/ace/kinds", func(w http.ResponseWriter, r *http.Request) {
		nozzle := nozzleOf(s.klipper.GetStatusSnapshot())
		groups := make([]any, 0, len(filamentGroups))
		for _, g := range filamentGroups {
			kinds := make([]any, 0, len(g.Kinds))
			for _, k := range g.Kinds {
				preset, _ := orcaPreset(k.Name, nozzle)
				kinds = append(kinds, map[string]string{"name": k.Name, "preset": preset})
			}
			groups = append(groups, map[string]any{"name": g.Name, "kinds": kinds})
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"groups": groups, "colors": filamentColors})
	})
	// What is in a slot: {"index":1,"type":"PLA Silk","color":[255,127,181]}. What is left out stays
	// as it is. {"index":1,"tag":true} goes back to what the ACE reads from the spool.
	mux.HandleFunc("/opens1/ace/slot/info", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "POST required")
			return
		}
		var body struct {
			ID    int    `json:"id"`
			Index int    `json:"index"`
			Type  string `json:"type"`
			Color []int  `json:"color"`
			Tag   bool   `json:"tag"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if body.Index < 0 || body.Index > 3 || body.ID < 0 {
			s.writeError(w, http.StatusBadRequest, "slot index must be 0..3")
			return
		}
		slot := body.ID*4 + body.Index
		now, ok := findSlot(s.klipper.GetStatusSnapshot(), slot)
		if !ok {
			s.writeError(w, http.StatusConflict, fmt.Sprintf("there is no slot %d: is the ACE Pro connected?", slot+1))
			return
		}
		var err error
		if body.Tag {
			err = s.useSpoolTag(slot)
		} else {
			color := now.Color
			if len(body.Color) >= 3 {
				color = [3]int{body.Color[0], body.Color[1], body.Color[2]}
			}
			err = s.setSlotFilament(slot, nonEmpty(strings.TrimSpace(body.Type), now.Type), color)
		}
		if err != nil {
			s.writeError(w, http.StatusConflict, err.Error())
			return
		}
		st := s.klipper.GetStatusSnapshot()
		now, _ = findSlot(st, slot)
		preset, _ := orcaPreset(now.Type, nozzleOf(st))
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "slot": now, "preset": preset})
	})
}
