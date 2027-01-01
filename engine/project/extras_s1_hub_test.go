package project

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// the checksum of the request below, worked out apart from this program
const HUB_TEST_CRC = uint16(0x618d)

func TestHubFrameAndChecksum(t *testing.T) {
	payload := []byte(`{"id":1,"method":"get_status"}`)
	if crc := _calc_crc(payload); crc != HUB_TEST_CRC {
		t.Fatalf("checksum %#x, want %#x", crc, HUB_TEST_CRC)
	}
	frame := hub_frame(payload)
	if frame[0] != 0xFF || frame[1] != 0xAA || frame[len(frame)-1] != 0xFE {
		t.Fatalf("frame marks wrong: % x", frame)
	}
	if int(frame[2])|int(frame[3])<<8 != len(payload) {
		t.Fatalf("length bytes wrong: % x", frame[:4])
	}
	if frame[len(frame)-3] != byte(HUB_TEST_CRC&0xff) || frame[len(frame)-2] != byte(HUB_TEST_CRC>>8) {
		t.Fatalf("checksum bytes wrong: % x", frame[len(frame)-3:])
	}

	got, rest := hub_take_frames(frame)
	if len(got) != 1 || !bytes.Equal(got[0], payload) || len(rest) != 0 {
		t.Fatalf("one frame: got %q rest % x", got, rest)
	}
}

func TestHubTakeFramesInPieces(t *testing.T) {
	a := hub_frame([]byte(`{"id":7,"code":0,"msg":"success","result":{"status":"ready"}}`))
	b := hub_frame([]byte(`{"id":8,"code":0}`))

	// two answers in one read, noise in front
	got, rest := hub_take_frames(append(append([]byte{0x00, 0xFF, 0x13}, a...), b...))
	if len(got) != 2 || len(rest) != 0 {
		t.Fatalf("two frames with noise: %d frames, rest % x", len(got), rest)
	}

	// one answer that arrives byte by byte
	var buf []byte
	count := 0
	for _, c := range a {
		var frames [][]byte
		frames, buf = hub_take_frames(append(buf, c))
		count += len(frames)
	}
	if count != 1 || len(buf) != 0 {
		t.Fatalf("byte by byte: %d frames, rest % x", count, buf)
	}

	// a damaged answer is dropped and the next one still read
	bad := append([]byte(nil), a...)
	bad[10] ^= 0x55
	got, _ = hub_take_frames(append(bad, b...))
	if len(got) != 1 || !bytes.Contains(got[0], []byte(`"id":8`)) {
		t.Fatalf("damaged frame: got %q", got)
	}

	// a length that cannot be right does not swallow what follows
	got, _ = hub_take_frames(append([]byte{0xFF, 0xAA, 0xFF, 0xFF}, b...))
	if len(got) != 1 {
		t.Fatalf("absurd length: got %d frames", len(got))
	}
}

func hub_paths(ports []hub_port) string {
	names := []string{}
	for _, port := range ports {
		names = append(names, filepath.Base(port.path))
	}
	return strings.Join(names, " ")
}

func TestHubFindPorts(t *testing.T) {
	dir := t.TempDir()
	touch := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	find := func() ([]hub_port, string) { return hub_find_ports(nil, dir, "", "usb-ANYCUBIC_ACE") }
	if ports, other := hub_find_ports(nil, filepath.Join(dir, "missing"), "", "usb-ANYCUBIC_ACE"); len(ports) != 0 || other != "" {
		t.Fatalf("no folder: %v %q", ports, other)
	}
	touch("usb-Klipper_stm32f103xe_12345-if00")
	if ports, other := find(); len(ports) != 0 || other != "" {
		t.Fatalf("only a chip: %v %q", ports, other)
	}
	touch("usb-1a86_USB_Single_Serial_5A7C-if00")
	if ports, other := find(); len(ports) != 0 || other == "" {
		t.Fatalf("second generation must not be opened: %v other %q", ports, other)
	}
	touch("usb-ANYCUBIC_ACE_1-if00")
	if ports, other := find(); hub_paths(ports) != "usb-ANYCUBIC_ACE_1-if00" || other != "" {
		t.Fatalf("first generation: %v other %q", ports, other)
	}
	touch("usb-ANYCUBIC_ACE_2-if00")
	if ports, _ := find(); hub_paths(ports) != "usb-ANYCUBIC_ACE_1-if00 usb-ANYCUBIC_ACE_2-if00" {
		t.Fatalf("two: %v", ports)
	}
	if ports, _ := hub_find_ports([]string{"", "/dev/ttyACM3"}, dir, "", "usb-ANYCUBIC_ACE"); hub_paths(ports) != "ttyACM3" {
		t.Fatalf("fixed port: %v", ports)
	}
}

// Two ACEs with the same name: the folder of names has room for one of them.
func TestHubFindPortsWithOneName(t *testing.T) {
	root := t.TempDir()
	names, sys, dev := filepath.Join(root, "by-id"), filepath.Join(root, "tty"), filepath.Join(root, "dev")
	for _, dir := range []string{names, sys, dev} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	plug := func(tty string, place string, name string) {
		device := filepath.Join(root, "devices", place)
		port := filepath.Join(device, filepath.Base(place)+":1.0")
		if err := os.MkdirAll(port, 0755); err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{"idVendor": "28e9\n", "idProduct": "018a\n", "manufacturer": "ANYCUBIC\n", "product": name + "\n"} {
			if err := os.WriteFile(filepath.Join(device, name), []byte(text), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(sys, tty), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(port, filepath.Join(sys, tty, "device")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dev, tty), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	plug("ttyACM0", "1-1/1-1.2/1-1.2.4", "ACE")      // behind the other one
	plug("ttyACM1", "1-1/1-1.2/1-1.2.1", "Toolhead") // something else with the same USB chip
	plug("ttyACM2", "1-1/1-1.3", "ACE")
	if err := os.Symlink(filepath.Join(dev, "ttyACM0"), filepath.Join(names, "usb-ANYCUBIC_ACE_1-if00")); err != nil {
		t.Fatal(err)
	}
	ports, _ := hub_find_ports(nil, names, sys, "usb-ANYCUBIC_ACE")
	if len(ports) != 2 || ports[0].place != "1-1.3" || ports[0].path != "/dev/ttyACM2" || ports[1].place != "1-1.2.4" {
		t.Fatalf("ports %v", ports)
	}
}

func TestHubNumbersOfTheAces(t *testing.T) {
	a, b, c := hub_port{"/a", "1-1.2"}, hub_port{"/b", "1-1.3"}, hub_port{"/c", "1-1.2.1"}
	show := func(m map[int]hub_port) string {
		out := ""
		for n := 0; n < hub_boxes; n++ {
			if p, ok := m[n]; ok {
				out += fmt.Sprintf("%d%s ", n, p.path)
			}
		}
		return strings.TrimSpace(out)
	}
	for _, x := range []struct {
		what  string
		ports []hub_port
		known map[string]int
		taken map[int]bool
		want  string
	}{
		{"the first time", []hub_port{a, b}, nil, nil, "0/a 1/b"},
		{"as they were", []hub_port{a, b}, map[string]int{"1-1.3": 0, "1-1.2": 1}, nil, "0/b 1/a"},
		{"the second one alone", []hub_port{b}, map[string]int{"1-1.2": 0, "1-1.3": 1}, nil, "1/b"},
		{"moved to another socket", []hub_port{c}, map[string]int{"1-1.2": 0}, nil, "0/c"},
		{"one more", []hub_port{c}, map[string]int{"1-1.2": 0}, map[int]bool{0: true}, "1/c"},
		{"a record that makes no sense", []hub_port{a, b}, map[string]int{"1-1.2": 9, "1-1.3": -1}, nil, "0/a 1/b"},
		{"two on one number", []hub_port{a, b}, map[string]int{"1-1.2": 1, "1-1.3": 1}, nil, "0/b 1/a"},
		{"no room", []hub_port{a}, nil, map[int]bool{0: true, 1: true, 2: true, 3: true}, ""},
	} {
		if got := show(hub_number_ports(x.ports, x.known, x.taken)); got != x.want {
			t.Errorf("%s: %q, want %q", x.what, got, x.want)
		}
	}
}

func TestHubPlacesAreKept(t *testing.T) {
	own := filepath.Join(t.TempDir(), "ams_config.cfg")
	hub := &S1Hub{settings: map[string]interface{}{}, own_settings: own}
	hub.note_place("1-1.2", 0)
	hub.note_place("1-1.3", 1)
	hub.note_place("1-1.4", 1) // the second one moved
	again := &S1Hub{settings: hub_load_settings(own, "")}
	if got := again.places(); len(got) != 2 || got["1-1.2"] != 0 || got["1-1.4"] != 1 {
		t.Fatalf("places %v", got)
	}
}

func TestHubSlotsOfTwoAces(t *testing.T) {
	hub := &S1Hub{settings: map[string]interface{}{}, cur_slot: -1}
	fill := func(n int, kinds ...string) {
		all := []interface{}{}
		for i, kind := range kinds {
			status := "ready"
			if kind == "" {
				status = "empty"
			}
			all = append(all, map[string]interface{}{"index": float64(i), "status": status, "type": kind, "color": []interface{}{1., 2., 3.}})
		}
		hub.boxes[n] = &hub_box{hub: hub, number: n, status: map[string]interface{}{"slots": all}}
	}
	fill(0, "PLA", "", "ABS", "PETG")
	fill(1, "TPU", "PLA", "", "ASA")
	hub.settings["filaments"] = map[string]interface{}{"5": map[string]interface{}{"type": "PLA Silk"}}
	if got := fmt.Sprint(hub.slots()); got != "[0 1 2 3 4 5 6 7]" {
		t.Fatalf("slots %s", got)
	}
	for slot, want := range map[int]string{0: "PLA", 2: "ABS", 4: "TPU", 5: "PLA Silk", 7: "ASA", 8: "", -1: ""} {
		if kind, _ := hub.slot_look(slot); kind != want {
			t.Errorf("slot %d holds %q, want %q", slot, kind, want)
		}
	}
	for slot, want := range map[int]string{0: "", 7: "", 8: hub_err_no_hub, 16: hub_err_hub_id, -1: hub_err_hub_id} {
		if got := hub.check_slot(slot); got != want {
			t.Errorf("slot %d: %q, want %q", slot, got, want)
		}
	}
	if !hub.slot_empty(1) || !hub.slot_empty(6) || !hub.slot_empty(9) || hub.slot_empty(4) {
		t.Error("empty slots")
	}
	if !hub.has_slots(5, map[int]int{0: 1}) || hub.has_slots(5, map[int]int{0: 8}) || hub.has_slots(12, nil) {
		t.Error("which ACEs a print needs")
	}
	hub.filament_present, hub.settings["filament_index"] = 1, 5.
	hub.recall_current(0)
	if hub.cur_slot != -1 {
		t.Error("the first ACE does not know about slot 6")
	}
	hub.recall_current(1)
	if hub.cur_slot != 5 {
		t.Errorf("slot %d is in the head", hub.cur_slot)
	}
	// The ACE whose filament is in the tube is gone: nothing may say that it was pulled back.
	hub.boxes[1] = nil
	if got := hub.unwind_to_safe(5); got != hub_err_disconnected {
		t.Errorf("pulled back by an ACE that is gone: %q", got)
	}
}

func TestHubSlotName(t *testing.T) {
	for slot, want := range map[int]string{0: "0-0", 1: "0-1", 11: "2-3", 4: "1-0", -1: ""} {
		if got := hub_slot_name(slot); got != want {
			t.Errorf("hub_slot_name(%d) = %q, want %q", slot, got, want)
		}
	}
}

func TestHubPurgeLength(t *testing.T) {
	area := math.Pi * 1.75 * 1.75 / 4
	red, blue, black, white := []int{255, 0, 0}, []int{0, 0, 255}, []int{0, 0, 0}, []int{255, 255, 255}

	if got := hub_purge_length(false, nil, red, 107, 800, 1.5, 1.75); got != 150 {
		t.Errorf("unknown colour: %v, want 150", got)
	}
	if got := hub_purge_length(true, red, nil, 107, 800, 1.5, 1.75); got != 150 {
		t.Errorf("no new colour: %v, want 150", got)
	}
	same := hub_purge_length(true, red, red, 107, 800, 1.5, 1.75)
	if want := math.Round(107 * 1.5 / area); same != want {
		t.Errorf("same colour: %v, want %v", same, want)
	}
	far := hub_purge_length(true, black, white, 107, 800, 1.5, 1.75)
	if want := math.Round(800 * 1.5 / area); far != want {
		t.Errorf("black to white: %v, want %v", far, want)
	}
	mid := hub_purge_length(true, red, blue, 107, 800, 1.5, 1.75)
	if !(same < mid && mid < far) {
		t.Errorf("red to blue %v should lie between %v and %v", mid, same, far)
	}
	if got := hub_purge_length(true, black, white, 107, 800, 0, 1.75); got != math.Round(800/area) {
		t.Errorf("no multiplier counts as 1: %v", got)
	}
}

func TestHubSettingsFile(t *testing.T) {
	dir := t.TempDir()
	own, stock := filepath.Join(dir, "ams_config.cfg"), filepath.Join(dir, "stock.cfg")
	stock_text := []byte(`{"auto_refill": true, "flush_multiplier": 1.2, "filament_index": 2, "filaments": {"1": {"type": "PETG", "color": [1, 2, 3]}}}`)
	if err := os.WriteFile(stock, stock_text, 0644); err != nil {
		t.Fatal(err)
	}

	if doc := hub_load_settings(own, filepath.Join(dir, "none")); len(doc) != 0 {
		t.Fatalf("nothing to read: %v", doc)
	}
	doc := hub_load_settings(own, stock)
	if hub_num(doc["flush_multiplier"]) != 1.2 || hub_num(doc["auto_refill"]) != 1 || hub_num(doc["filament_index"]) != 2 {
		t.Fatalf("stock file not read: %v", doc)
	}
	filaments, _ := doc["filaments"].(map[string]interface{})
	entry, _ := filaments["1"].(map[string]interface{})
	if c := hub_colour(entry["color"]); len(c) != 3 || c[2] != 3 {
		t.Fatalf("slot colour: %v", entry)
	}

	doc["flush_multiplier"] = 2.0
	if err := hub_save_settings(own, doc); err != nil {
		t.Fatal(err)
	}
	if now, _ := os.ReadFile(stock); !bytes.Equal(now, stock_text) {
		t.Fatalf("the stock file was written to")
	}
	if again := hub_load_settings(own, stock); hub_num(again["flush_multiplier"]) != 2.0 {
		t.Fatalf("own file does not win: %v", again)
	}
	if _, err := os.Stat(own + ".new"); err == nil {
		t.Fatalf("temporary file left behind")
	}

	// an own file that is damaged falls back to the stock one
	os.WriteFile(own, []byte("{not json"), 0644)
	if again := hub_load_settings(own, stock); hub_num(again["flush_multiplier"]) != 1.2 {
		t.Fatalf("damaged own file: %v", again)
	}
}

func TestHubColourAndNumber(t *testing.T) {
	var v interface{}
	json.Unmarshal([]byte(`{"a": [10, 20, 30], "b": {"R": 1, "G": 2, "B": 3}, "c": [1, 2], "d": "x"}`), &v)
	m := v.(map[string]interface{})
	if c := hub_colour(m["a"]); len(c) != 3 || c[0] != 10 || c[2] != 30 {
		t.Errorf("list colour: %v", c)
	}
	if c := hub_colour(m["b"]); len(c) != 3 || c[0] != 1 || c[2] != 3 {
		t.Errorf("letter colour: %v", c)
	}
	if hub_colour(m["c"]) != nil || hub_colour(m["d"]) != nil || hub_colour(nil) != nil {
		t.Errorf("not a colour should give nil")
	}
	if hub_num(true) != 1 || hub_num(false) != 0 || hub_num("2.5") != 2.5 || hub_num(3) != 3 || hub_num(nil) != 0 {
		t.Errorf("hub_num")
	}
}

func TestHubPrintFileHelpers(t *testing.T) {
	dir := t.TempDir()
	gcode := filepath.Join(dir, "two.gcode")
	text := "; a file\nG28\nM109 S215\nT0\nG1 X10 Y20 E1 F1800\n; T9 in a comment\nT1 ; change\nG1 Z0.4 F600\nG1 X33.5 E2\nG1 Y44 E3\n"
	os.WriteFile(gcode, []byte(text), 0644)
	plain := filepath.Join(dir, "plain.gcode")
	os.WriteFile(plain, []byte("G28\nG1 X1 Y2 E1\n; T1 only in a comment\nM117 T1 as text\n"), 0644)

	if !hub_file_has_t(gcode) {
		t.Errorf("T lines not found")
	}
	if hub_file_has_t(plain) {
		t.Errorf("T found in a file that has none")
	}
	if hub_file_has_t(filepath.Join(dir, "missing.gcode")) {
		t.Errorf("missing file")
	}

	// from just behind "T1 ; change": the next move that names X or Y
	pos := int64(bytes.Index([]byte(text), []byte("G1 Z0.4")))
	x, y, has_x, has_y := hub_next_xy(gcode, pos)
	if !has_x || has_y || x != 33.5 || y != 0 {
		t.Errorf("next move: x %v (%v) y %v (%v)", x, has_x, y, has_y)
	}
	if _, _, has_x, has_y := hub_next_xy(gcode, int64(len(text))); has_x || has_y {
		t.Errorf("end of file should give nothing")
	}

	// the slot choice a front end writes next to the file
	if hub_read_mapping(gcode) != nil {
		t.Errorf("no .acm file should give nil")
	}
	acm := `{"use_ams": true, "ams_box_mapping": [
	  {"paint_index": 0, "paint_color": [1,2,3], "material_type": "PLA", "ams_index": 1, "ams_color": [1,2,3]},
	  {"paint_index": 1, "paint_color": [4,5,6], "material_type": "PLA", "ams_index": 0, "ams_color": [4,5,6]}]}`
	os.WriteFile(filepath.Join(dir, "two.acm"), []byte(acm), 0644)
	m := hub_read_mapping(gcode)
	if len(m) != 2 || m[0] != 1 || m[1] != 0 {
		t.Errorf("mapping: %v", m)
	}
	os.WriteFile(filepath.Join(dir, "plain.acm"), []byte("{broken"), 0644)
	if hub_read_mapping(plain) != nil {
		t.Errorf("a broken .acm file should give nil")
	}
}
