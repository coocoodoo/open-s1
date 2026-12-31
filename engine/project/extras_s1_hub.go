/*
# The filament hub (ACE Pro) of the Kobra S1, as its stock program runs it.
#
# Copyright (C) 2026  Open S1 contributors
#
# This file may be distributed under the terms of the GNU GPLv3 license.
*/
package project

// The stock program for the Kobra S1 drives the ACE Pro through a part of
// its own, [filament_hub], which the published source leaves out (it has a
// simpler [ace] instead).  Print files and front ends made for this printer
// use the stock names, so this file rebuilds that part, written from how the
// printer behaves:
//
//	status object  filament_hub
//	web requests   filament_hub/info, filament_info, set_filament_info,
//	               filament_recognition, start_drying, stop_drying,
//	               get_config, set_config
//	commands       FEED_FILAMENT, UNWIND_FILAMENT, UNWIND_ALL_FILAMENT,
//	               CUT_FILAMENT, EXTRUDE_FILAMENT, CLEAN_PIPE,
//	               SET_CURRENT_FILAMENT, ACE_STATUS, ACE_INFO,
//	               TEST_HUB ACTION=14|15, T0..T15
//
// It talks to the ACE over the wire format of extras_ace_commun.go.
//
// Not in this version; each of these refuses or is skipped with one line,
// never done half-way: runout and automatic refill, slot recalibration, the
// stuck and tangle checks, switching RFID, flow calibration inside a change,
// the slicer's flush table, a second-generation ACE, TEST_HUB actions other
// than 14 and 15, filament_hub/popup and filament_hub/set_feed_check.
//
// The hub's saved settings are read from the stock program's file
// (config_file) when this program has none yet, and are only ever written
// to ams_config.cfg in the folder this program is started in.

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"k3c/common/constants"
	"k3c/common/logger"
	"k3c/common/utils/object"
)

// Numbers the stock program has fixed in its code.
const (
	hub_cut_run_current   = 1.8   // A, least X/Y run current while cutting
	hub_cut_hold_current  = 1.0   // A, least X/Y hold current while cutting
	hub_min_temp          = 170.0 // the nozzle must be hotter than this to move filament
	hub_purge_step        = 150.0 // mm, a purge is done in steps of at most this
	hub_purge_piece       = 10.0  // mm, one extruder move of a purge
	hub_purge_step_wait   = 2.0   // s, wait before each purge step
	hub_unwind_push_len   = 4.0   // mm, push after the cut in UNWIND_FILAMENT
	hub_unwind_push_speed = 5.0   // mm/s
	hub_pull_step         = 5.0   // mm, extruder step back while the ACE pulls
	hub_pull_speed        = 5.0   // mm/s
	hub_pull_ace_speed    = 4     // mm/s, ACE speed while the extruder still holds the filament
	hub_pull_passes       = 20    // extruder steps back at most
	hub_load_speed        = 5.0   // mm/s, extruder and ACE once the head sees the filament
	hub_change_lift       = 0.6   // mm, Z lift for a change inside a print
	hub_feed_timeouts     = 3     // feed tries before "feed filament timeout"
	hub_unwind_tries      = 2     // unwind tries before "unwind filament timeout"
	hub_retry_pullback    = 80    // mm, pull back between feed tries
	hub_probe_pull        = 30    // mm, pull to find out whose filament is in the tube
	hub_start_temp        = 210.0 // the nozzle is heated to this to load at a print start
	hub_clean_temp        = 220.0 // CLEAN_PIPE heats to this
	hub_clean_length      = 4000. // mm, CLEAN_PIPE pushes at most this much
	hub_tools             = 16    // T0 .. T15

	hub_request_timeout = 1.0 // s, wait for one answer of the ACE
	hub_request_sends   = 3   // times a request is sent
	hub_poll_time       = 1.0 // s between status polls
	hub_rescan_time     = 2.0 // s between looks for the ACE's port
	hub_max_payload     = 8192
)

// The stock program's error numbers and words; front ends look for the words.
const (
	hub_err_slot         = "10011700 invalid filament id"
	hub_err_hub_id       = "10011701 invalid filament hub id"
	hub_err_no_hub       = "10011702 filament hub not exist"
	hub_err_unknown_head = "10011703 unknown filament in extruder"
	hub_err_dry_temp     = "10011704 invalid filament hub temp"
	hub_err_dry_time     = "10011705 invalid filament hub duration"
	hub_err_type         = "10011707 invalid filament hub type"
	hub_err_response     = "10011708 wait filament hub response timeout"
	hub_err_feed         = "10011710 feed filament timeout"
	hub_err_unwind       = "10011711 unwind filament timeout"
	hub_err_ready        = "10011712 wait ready timeout"
	hub_err_action       = "10011713 wait action timeout"
	hub_err_cold         = "10011715 Extruder must heat up first"
	hub_err_empty        = "10011717 Filament hub is empty"
	hub_err_disconnected = "10011722 Filament hub disconnected"
	hub_err_unknown_trk  = "10011725 unknown filament in tracker"
	hub_err_cutter       = "10011900 Cutter signal error"
	hub_err_parse        = "10011901 The device cannot parse the file"
	hub_err_home         = "10011600 Must home axis first"
	hub_err_stopped      = "print stopped"
)

// ---- parts that need no printer --------------------------------------------

// hub_frame wraps a request for the wire.
func hub_frame(payload []byte) []byte {
	crc := _calc_crc(payload)
	out := []byte{FRAME_START_1, FRAME_START_2, byte(len(payload)), byte(len(payload) >> 8)}
	out = append(out, payload...)
	return append(out, byte(crc), byte(crc>>8), FRAME_END)
}

// hub_take_frames cuts the whole, sound frames out of what has arrived and
// gives back what has to wait for more bytes.
func hub_take_frames(buf []byte) (payloads [][]byte, rest []byte) {
	for {
		start := -1
		for i := 0; i+1 < len(buf); i++ {
			if buf[i] == FRAME_START_1 && buf[i+1] == FRAME_START_2 {
				start = i
				break
			}
		}
		if start < 0 {
			if n := len(buf); n > 0 && buf[n-1] == FRAME_START_1 {
				return payloads, []byte{FRAME_START_1}
			}
			return payloads, nil
		}
		buf = buf[start:]
		if len(buf) < 4 {
			return payloads, buf
		}
		size := int(buf[2]) | int(buf[3])<<8
		if size > hub_max_payload {
			buf = buf[2:]
			continue
		}
		total := 4 + size + 3
		if len(buf) < total {
			return payloads, buf
		}
		payload := buf[4 : 4+size]
		crc := uint16(buf[4+size]) | uint16(buf[5+size])<<8
		if buf[total-1] == FRAME_END && crc == _calc_crc(payload) {
			payloads = append(payloads, append([]byte(nil), payload...))
			buf = buf[total:]
		} else {
			buf = buf[2:]
		}
	}
}

// hub_pick_port names the port of a first-generation ACE: the fixed one, or
// the first entry of dir that starts with prefix.  "other" is an entry that
// looks like a second-generation ACE, which this program cannot talk to.
func hub_pick_port(fixed string, dir string, prefix string) (port string, other string) {
	if fixed != "" {
		return fixed, ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", ""
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		if strings.HasPrefix(name, prefix) || strings.HasPrefix(name, "usb-ANYCUBIC_AMS") {
			return filepath.Join(dir, name), ""
		}
	}
	for _, name := range names {
		if strings.Contains(name, "usb-1a86_USB_Single_Serial") || strings.Contains(name, "usb-wch.cn_") {
			other = filepath.Join(dir, name)
		}
	}
	return "", other
}

// hub_slot_name is how the status names a loaded slot: "<ace>-<index>", or
// "" when nothing is known to be loaded.
func hub_slot_name(ace int, index int) string {
	if ace < 0 || index < 0 {
		return ""
	}
	return fmt.Sprintf("%d-%d", ace, index)
}

// hub_purge_length says how much filament to push out after a load.
//
// This is a simple rule of this program, not the stock one (which uses the
// slicer's flush table or a formula that was not rebuilt): 150 mm when a
// colour is not known, else a volume between vmin and vmax that grows with
// how far the two colours are apart, times mult, as a length of filament.
func hub_purge_length(known bool, from []int, to []int, vmin float64, vmax float64, mult float64, diameter float64) float64 {
	if !known || len(from) < 3 || len(to) < 3 || diameter <= 0 {
		return hub_purge_step
	}
	sum := 0.
	for i := 0; i < 3; i++ {
		d := float64(from[i] - to[i])
		sum += d * d
	}
	apart := math.Sqrt(sum) / math.Sqrt(3*255*255)
	if mult <= 0 {
		mult = 1
	}
	if vmax < vmin {
		vmax = vmin
	}
	volume := (vmin + (vmax-vmin)*apart) * mult
	area := math.Pi * diameter * diameter / 4
	return math.Round(volume / area)
}

// hub_num reads a number out of decoded JSON, whatever kind it came as.
func hub_num(v interface{}) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case bool:
		if t {
			return 1
		}
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f
	}
	return 0
}

// hub_colour reads [r, g, b] or {"R":, "G":, "B":}.
func hub_colour(v interface{}) []int {
	switch t := v.(type) {
	case []interface{}:
		if len(t) >= 3 {
			return []int{int(hub_num(t[0])), int(hub_num(t[1])), int(hub_num(t[2]))}
		}
	case []int:
		if len(t) >= 3 {
			return []int{t[0], t[1], t[2]}
		}
	case map[string]interface{}:
		_, r := t["R"]
		_, g := t["G"]
		_, b := t["B"]
		if r && g && b {
			return []int{int(hub_num(t["R"])), int(hub_num(t["G"])), int(hub_num(t["B"]))}
		}
	}
	return nil
}

// hub_load_settings reads the hub's saved settings: this program's own file
// if it is there, else the stock program's, else none.
func hub_load_settings(own string, stock string) map[string]interface{} {
	for _, path := range []string{own, stock} {
		if path == "" {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		doc := map[string]interface{}{}
		if json.Unmarshal(raw, &doc) == nil {
			return doc
		}
		logger.Errorf("filament hub: %s is not readable as settings", path)
	}
	return map[string]interface{}{}
}

// hub_save_settings writes the settings to this program's own file.
func hub_save_settings(own string, doc map[string]interface{}) error {
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	tmp := own + ".new"
	if err := os.WriteFile(tmp, raw, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, own)
}

// hub_read_mapping reads the slot choice a front end wrote next to a print
// file ("<name>.acm"): which slot each T number of the file stands for.
func hub_read_mapping(gcode_path string) map[int]int {
	raw, err := os.ReadFile(strings.TrimSuffix(gcode_path, filepath.Ext(gcode_path)) + ".acm")
	if err != nil {
		return nil
	}
	doc := struct {
		Mapping []struct {
			Paint *int `json:"paint_index"`
			Slot  *int `json:"ams_index"`
		} `json:"ams_box_mapping"`
	}{}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	mapping := map[int]int{}
	for _, item := range doc.Mapping {
		if item.Paint != nil && item.Slot != nil && *item.Paint >= 0 && *item.Slot >= 0 {
			mapping[*item.Paint] = *item.Slot
		}
	}
	if len(mapping) == 0 {
		return nil
	}
	return mapping
}

var hub_t_line = regexp.MustCompile(`(?m)^[ \t]*T[0-9]+[ \t]*(?:;.*)?\r?$`)

// hub_file_has_t tells whether a print file changes filament.
func hub_file_has_t(gcode_path string) bool {
	f, err := os.Open(gcode_path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 1<<20)
	keep := []byte{}
	for {
		n, err := f.Read(buf)
		if n > 0 {
			chunk := append(keep, buf[:n]...)
			if hub_t_line.Match(chunk) {
				return true
			}
			keep = nil
			if i := strings.LastIndexByte(string(chunk), '\n'); i >= 0 {
				keep = append(keep, chunk[i:]...)
			}
		}
		if err != nil {
			return false
		}
	}
}

var hub_axis_word = map[string]*regexp.Regexp{
	"X": regexp.MustCompile(`(?i)(?:^|\s)X(-?[0-9]*\.?[0-9]+)`),
	"Y": regexp.MustCompile(`(?i)(?:^|\s)Y(-?[0-9]*\.?[0-9]+)`),
}

// hub_next_xy finds where the file goes next from byte position pos: the X
// and Y of its first move that names one of them.
func hub_next_xy(gcode_path string, pos int64) (x float64, y float64, has_x bool, has_y bool) {
	f, err := os.Open(gcode_path)
	if err != nil {
		return
	}
	defer f.Close()
	buf := make([]byte, 16384)
	n, _ := f.ReadAt(buf, pos)
	lines := strings.Split(string(buf[:n]), "\n")
	if len(lines) > 1 {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		if i := strings.IndexByte(line, ';'); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		word := strings.ToUpper(fields[0])
		if word != "G0" && word != "G1" && word != "G00" && word != "G01" {
			if word == "G91" || word == "G28" || strings.HasPrefix(word, "T") {
				return 0, 0, false, false
			}
			continue
		}
		rest := strings.Join(fields[1:], " ")
		if m := hub_axis_word["X"].FindStringSubmatch(rest); m != nil {
			x, _ = strconv.ParseFloat(m[1], 64)
			has_x = true
		}
		if m := hub_axis_word["Y"].FindStringSubmatch(rest); m != nil {
			y, _ = strconv.ParseFloat(m[1], 64)
			has_y = true
		}
		if has_x || has_y {
			return
		}
	}
	return
}

// ---- the hub ---------------------------------------------------------------

type S1Hub struct {
	printer *Printer
	gcode   *GCodeDispatch
	reactor IReactor

	// where the ACE is
	fixed_port string
	prefix     string
	scan_dir   string
	baud       int

	// saved settings
	stock_settings string
	own_settings   string
	settings       map[string]interface{}

	// config
	cutter_position float64
	impact_speed    float64
	impact_x        float64
	impact_y        float64
	retract_before  float64
	springback      float64
	action_timeout  float64
	feed_speed      int
	unwind_speed    int
	feed_max_length float64
	unwind_length   float64
	load_push       float64
	pre_sweep_x     float64
	pre_sweep_y     float64
	sweep_x         float64
	sweep_y         float64
	throw_x         float64
	throw_y         float64
	shake_speed     float64
	sweep_speed     float64
	sweep_fan       float64
	sweep_retract   float64
	reprint_extrude float64
	throw_delay     float64
	flush_min       float64
	flush_max       float64
	flush_mult      float64
	tracker_enable  bool
	diameter        float64
	y_min           float64
	z_max           float64

	// the link
	com         *AceCommun
	fdh         *ReactorFileHandler
	rx          []byte
	next_id     int
	replies     map[int]map[string]interface{}
	poll_id     int
	info_id     int
	poll_misses int
	empty_reads int
	timer       *ReactorTimer
	ace_status  map[string]interface{}
	ace_info    map[string]interface{}
	said        map[string]bool

	// inputs
	filament_present int
	cutter_state     int
	cutter_edges     int
	tracker          *FilamentTracker

	// what is loaded, and the job
	cur_ace        int
	cur_index      int
	feed_assist    bool
	print_with_ace bool
	stop_print     bool
	ending         bool
	t_index        int
	mapping        map[int]int
	pending_slot   int
	last_error     string
}

func NewS1Hub(config *ConfigWrapper) *S1Hub {
	self := &S1Hub{}
	self.printer = config.Get_printer()
	self.reactor = self.printer.Get_reactor()
	self.gcode = self.printer.Lookup_object("gcode", object.Sentinel{}).(*GCodeDispatch)
	f := func(name string, fallback float64) float64 {
		return config.Getfloat(name, fallback, 0, 0, 0, 0, true)
	}
	s := func(name string) string {
		v, _ := config.Get(name, "", true).(string)
		return strings.TrimSpace(v)
	}

	self.fixed_port = s("serial")
	self.prefix = s("serial_prefix")
	if self.prefix == "" {
		self.prefix = "usb-ANYCUBIC_ACE"
	}
	self.scan_dir = os.Getenv("S1_ACE_SCAN_DIR")
	if self.scan_dir == "" {
		self.scan_dir = "/dev/serial/by-id"
	}
	self.baud = int(f("v1_baud", 115200))

	self.stock_settings = s("config_file")
	folder, err := os.Getwd()
	if err != nil {
		config_file, _ := self.printer.Get_start_args()["config_file"].(string)
		folder = filepath.Dir(config_file)
	}
	self.own_settings = filepath.Join(folder, "ams_config.cfg")
	if self.own_settings == self.stock_settings {
		self.stock_settings = ""
	}
	self.settings = hub_load_settings(self.own_settings, self.stock_settings)

	self.cutter_position = f("cutter_position", -19.)
	self.impact_speed = f("impact_speed", 5.)
	self.impact_x = f("impact_position_x", 0.)
	self.impact_y = f("impact_position_y", 0.)
	self.retract_before = f("retract_before_cut_leak", 1.)
	self.springback = f("retract_after_cut_springback", 1.)
	self.action_timeout = f("action_timeout", 240.)
	self.feed_speed = int(f("v1_feed_speed", 40.))
	self.unwind_speed = int(f("v1_unwind_speed", 40.))
	self.feed_max_length = f("feed_max_length", 2000.)
	self.unwind_length = f("unwind_length_after_triggered", 100.)
	self.load_push = f("feed_after_force_extrude_len", 50.)
	self.pre_sweep_x = f("pre_sweep_position_x", 254.)
	self.pre_sweep_y = f("pre_sweep_position_y", 254.)
	self.sweep_x = f("sweep_position_x", 274.)
	self.sweep_y = f("sweep_position_y", 274.)
	self.throw_x = f("throw_position_x", 254.)
	self.throw_y = f("throw_position_y", 254.)
	self.shake_speed = f("shake_filament_speed", 100.)
	self.sweep_speed = f("sweep_speed", 5.)
	self.sweep_fan = f("sweep_fan_speed", 0.)
	self.sweep_retract = f("sweep_retract_len", 0.4)
	self.reprint_extrude = f("sweep_reprint_extrude_len", 0.)
	self.throw_delay = f("delay_before_throw", 0.)
	self.flush_min = f("flush_volume_min", 107.)
	self.flush_max = f("flush_volume_max", 800.)
	self.flush_mult = f("flush_multiplier", 1.)
	self.tracker_enable = config.Getboolean("filament_tracker_enable", false, true)

	self.diameter = 1.75
	if config.Has_section("extruder") {
		self.diameter = config.Getsection("extruder").Getfloat("filament_diameter", 1.75, 0, 0, 0, 0, false)
	}
	self.y_min, self.z_max = 0., 250.
	if config.Has_section("stepper_y") {
		self.y_min = config.Getsection("stepper_y").Getfloat("position_min", 0., 0, 0, 0, 0, false)
	}
	if config.Has_section("stepper_z") {
		self.z_max = config.Getsection("stepper_z").Getfloat("position_max", 250., 0, 0, 0, 0, false)
	}

	self.replies = map[int]map[string]interface{}{}
	self.said = map[string]bool{}
	self.poll_id, self.info_id = -1, -1
	self.cur_ace, self.cur_index = -1, -1
	self.t_index, self.pending_slot = -1, -1

	// The two switches of the head are plain buttons.  The cutter's switch
	// only counts its changes: nothing ever stops a move on it.
	buttons := self.printer.Load_object(config, "buttons", object.Sentinel{}).(*PrinterButtons)
	if pin := s("switch_pin"); pin != "" {
		buttons.Register_buttons([]string{pin}, self.note_filament_present)
	}
	if pin := s("cutter_pin"); pin != "" {
		buttons.Register_buttons([]string{pin}, self.note_cutter_state)
	}

	g := self.gcode
	g.Register_command("FEED_FILAMENT", self.Cmd_FEED_FILAMENT, false, "Load a slot of the ACE into the head")
	g.Register_command("UNWIND_FILAMENT", self.Cmd_UNWIND_FILAMENT, false, "Take the loaded slot out of the head")
	g.Register_command("UNWIND_ALL_FILAMENT", self.Cmd_UNWIND_ALL_FILAMENT, false, "Take out whatever is in the head or on the way to it")
	g.Register_command("CUT_FILAMENT", self.Cmd_CUT_FILAMENT, false, "Cut the filament in the head")
	g.Register_command("EXTRUDE_FILAMENT", self.Cmd_EXTRUDE_FILAMENT, false, "Push filament out over the waste chute")
	g.Register_command("CLEAN_PIPE", self.Cmd_CLEAN_PIPE, false, "Push the rest of a spool out through the nozzle")
	g.Register_command("SET_CURRENT_FILAMENT", self.Cmd_SET_CURRENT_FILAMENT, false, "Say which slot is in the head")
	g.Register_command("ACE_STATUS", self.Cmd_ACE_STATUS, true, "Show the hub's status")
	g.Register_command("ACE_INFO", self.Cmd_ACE_INFO, true, "Show what the ACE says about itself")
	g.Register_command("TEST_HUB", self.Cmd_TEST_HUB, false, "ACTION=14: the ACE feeds, ACTION=15: the ACE pulls back")
	for _, name := range []string{"REFILL_FILAMENT", "RUNOUT_PAUSE", "SWITCH_FILAMENT"} {
		g.Register_command(name, self.Cmd_not_yet, false, "Not part of this program yet")
	}
	for n := 0; n < hub_tools; n++ {
		tool := n
		g.Register_command(fmt.Sprintf("T%d", n), func(argv interface{}) error { return self.Cmd_T(tool) }, false,
			"Change to another filament (inside a print)")
	}

	webhooks := self.printer.Load_object(config, "webhooks", object.Sentinel{}).(*WebHooks)
	webhooks.Register_endpoint("filament_hub/info", self.handle_info)
	webhooks.Register_endpoint("filament_hub/filament_info", self.handle_filament_info)
	webhooks.Register_endpoint("filament_hub/set_filament_info", self.handle_set_filament_info)
	webhooks.Register_endpoint("filament_hub/filament_recognition", self.handle_filament_recognition)
	webhooks.Register_endpoint("filament_hub/start_drying", self.handle_start_drying)
	webhooks.Register_endpoint("filament_hub/stop_drying", self.handle_stop_drying)
	webhooks.Register_endpoint("filament_hub/get_config", self.handle_get_config)
	webhooks.Register_endpoint("filament_hub/set_config", self.handle_set_config)
	webhooks.Register_endpoint("filament_hub/popup", self.handle_not_yet)
	webhooks.Register_endpoint("filament_hub/set_feed_check", self.handle_not_yet)

	p := self.printer
	p.Register_event_handler("project:ready", self.handle_ready)
	p.Register_event_handler("project:disconnect", self.handle_disconnect)
	p.Register_event_handler("project:pre_cancel", self.handle_pre_cancel)
	p.Register_event_handler("project:post_cancel", self.handle_post_cancel)
	p.Register_event_handler("virtual_sdcard:start_print", self.handle_start_print)
	p.Register_event_handler("virtual_sdcard:resume_print", self.handle_resume_print)
	p.Register_event_handler("virtual_sdcard:pause_print", self.handle_pause_print)
	p.Register_event_handler("virtual_sdcard:cancel_print", self.handle_cancel_print)
	p.Register_event_handler("virtual_sdcard:finish_print", self.handle_finish_print)
	p.Register_event_handler("virtual_sdcard:error_print", self.handle_error_print)
	return self
}

func Load_config_s1_hub(config *ConfigWrapper) interface{} {
	return NewS1Hub(config)
}

// ---- the link to the ACE ---------------------------------------------------

func (self *S1Hub) once(key string, format string, args ...interface{}) {
	if self.said[key] {
		return
	}
	self.said[key] = true
	logger.Infof("filament hub: "+format, args...)
}

func (self *S1Hub) say(format string, args ...interface{}) {
	text := fmt.Sprintf(format, args...)
	logger.Infof("filament hub: %s", text)
	self.gcode.Respond_info("ACE: "+text, false)
}

func (self *S1Hub) connected() bool {
	return self.com != nil
}

func (self *S1Hub) handle_ready([]interface{}) error {
	if self.printer.Get_start_args()["debugoutput"] != nil {
		return nil
	}
	if obj, ok := self.printer.Lookup_object("filament_tracker", nil).(*FilamentTracker); ok {
		self.tracker = obj
	}
	self.timer = self.reactor.Register_timer(self.tick, constants.NOW)
	return nil
}

func (self *S1Hub) handle_disconnect([]interface{}) error {
	self.drop_link("")
	return nil
}

// tick looks for the ACE while there is none and asks for its status while
// there is one.  It never waits: answers come in through on_readable.
func (self *S1Hub) tick(eventtime float64) (next float64) {
	defer func() {
		if err := recover(); err != nil {
			logger.Errorf("filament hub: %v", err)
			self.drop_link("")
			next = eventtime + hub_rescan_time
		}
	}()
	if !self.connected() {
		port, other := hub_pick_port(self.fixed_port, self.scan_dir, self.prefix)
		if port == "" {
			if other != "" {
				self.once("gen2 "+other, "%s looks like a second-generation ACE, which this program cannot talk to yet", other)
			}
			return eventtime + hub_rescan_time
		}
		com := NewAceCommunication(port, self.baud)
		if err := com.Connect(); err != nil {
			self.once("open "+port, "cannot open %s: %v", port, err)
			return eventtime + hub_rescan_time
		}
		self.com, self.rx, self.poll_id, self.poll_misses, self.empty_reads = com, nil, -1, 0, 0
		self.fdh = self.reactor.Register_fd(com.Fd(), self.on_readable, func(float64) interface{} { return nil })
		self.info_id = self.send("get_info", nil)
		logger.Infof("filament hub: ACE at %s", port)
		delete(self.said, "open "+port)
		return eventtime + 0.2
	}
	if self.poll_id >= 0 {
		self.poll_misses++
		if self.poll_misses >= hub_request_sends {
			self.drop_link("the ACE stopped answering")
			return eventtime + hub_rescan_time
		}
	}
	self.poll_id = self.send("get_status", nil)
	return eventtime + hub_poll_time
}

func (self *S1Hub) drop_link(why string) {
	if self.com == nil {
		return
	}
	if why != "" {
		logger.Errorf("filament hub: %s, link closed", why)
	}
	if self.fdh != nil {
		self.reactor.Unregister_fd(self.fdh)
		self.fdh = nil
	}
	func() {
		defer func() { recover() }()
		self.com.Disconnect()
	}()
	self.com = nil
	self.ace_status, self.ace_info = nil, nil
	self.feed_assist = false
	self.poll_id, self.info_id = -1, -1
}

func (self *S1Hub) send(method string, params map[string]interface{}) int {
	if self.com == nil {
		return -1
	}
	self.next_id++
	id := self.next_id
	req := map[string]interface{}{"id": id, "method": method}
	if len(params) > 0 {
		req["params"] = params
	}
	raw, _ := json.Marshal(req)
	if _, err := syscall.Write(self.com.Fd(), hub_frame(raw)); err != nil {
		self.drop_link("write: " + err.Error())
		return -1
	}
	return id
}

func (self *S1Hub) on_readable(eventtime float64) interface{} {
	if self.com == nil {
		return nil
	}
	buf := make([]byte, 4096)
	n, err := syscall.Read(self.com.Fd(), buf)
	if err != nil {
		if err != syscall.EAGAIN && err != syscall.EINTR {
			self.drop_link("read: " + err.Error())
		}
		return nil
	}
	if n <= 0 {
		// readable with nothing to read: the other end is gone
		self.empty_reads++
		if self.empty_reads > 20 {
			self.drop_link("the port closed")
		}
		return nil
	}
	self.empty_reads = 0
	var payloads [][]byte
	payloads, self.rx = hub_take_frames(append(self.rx, buf[:n]...))
	for _, payload := range payloads {
		msg := map[string]interface{}{}
		if json.Unmarshal(payload, &msg) != nil {
			continue
		}
		id := int(hub_num(msg["id"]))
		result, _ := msg["result"].(map[string]interface{})
		switch id {
		case self.poll_id:
			self.poll_id, self.poll_misses = -1, 0
			if result != nil {
				first := self.ace_status == nil
				self.ace_status = result
				if first {
					self.recall_current()
				}
			}
		case self.info_id:
			self.info_id = -1
			if result != nil {
				self.ace_info = result
			}
		default:
			if len(self.replies) > 64 {
				self.replies = map[int]map[string]interface{}{}
			}
			self.replies[id] = msg
		}
	}
	return nil
}

// ace sends a request and waits for its answer, as the stock program does:
// one second per try, three tries.  The text is empty when it worked.
func (self *S1Hub) ace(method string, params map[string]interface{}) (map[string]interface{}, string) {
	for try := 0; try < hub_request_sends; try++ {
		if !self.connected() {
			return nil, hub_err_disconnected
		}
		if try > 0 {
			logger.Infof("filament hub: no answer to %s, sending it again (%d of %d)", method, try+1, hub_request_sends)
		}
		id := self.send(method, params)
		if id < 0 {
			return nil, hub_err_disconnected
		}
		end := self.reactor.Monotonic() + hub_request_timeout
		for self.reactor.Monotonic() < end && self.connected() {
			if msg, ok := self.replies[id]; ok {
				delete(self.replies, id)
				text, _ := msg["msg"].(string)
				if hub_num(msg["code"]) != 0 || text == "FORBIDDEN" {
					return nil, fmt.Sprintf("the ACE refused %s: %s", method, text)
				}
				result, _ := msg["result"].(map[string]interface{})
				if result == nil {
					result = map[string]interface{}{}
				}
				if method == "get_status" {
					self.ace_status = result
				}
				return result, ""
			}
			self.reactor.Pause(self.reactor.Monotonic() + 0.01)
		}
	}
	return nil, hub_err_response
}

// recall_current takes up again, after a start of this program, which slot
// is in the head: the one on record, as long as the head has filament.
func (self *S1Hub) recall_current() {
	if self.cur_index >= 0 || self.filament_present != 1 {
		return
	}
	v, ok := self.settings["filament_index"]
	if !ok {
		return
	}
	slot := int(hub_num(v))
	if slot >= 0 && slot/4 == 0 && slot%4 < self.slot_count() && !self.slot_empty(slot%4) {
		self.cur_ace, self.cur_index = slot/4, slot%4
		logger.Infof("filament hub: slot %d is in the head, as on record", slot%4+1)
	}
}

func (self *S1Hub) stopped() bool {
	return (self.stop_print && !self.ending) || self.printer.Is_shutdown()
}

func (self *S1Hub) pause(seconds float64) {
	end := self.reactor.Monotonic() + seconds
	for self.reactor.Monotonic() < end && !self.stopped() {
		self.reactor.Pause(math.Min(end, self.reactor.Monotonic()+0.1))
	}
}

// wait_ready waits until the ACE says it has nothing to do.
func (self *S1Hub) wait_ready(timeout float64) string {
	if timeout <= 0 {
		timeout = self.action_timeout
	}
	end := self.reactor.Monotonic() + timeout
	for {
		st, text := self.ace("get_status", nil)
		if text == hub_err_disconnected {
			return text
		}
		if text == "" && st["status"] == "ready" {
			return ""
		}
		if self.reactor.Monotonic() >= end {
			return hub_err_ready
		}
		if self.stopped() {
			return hub_err_stopped
		}
		self.reactor.Pause(self.reactor.Monotonic() + 0.5)
	}
}

// wait_action waits until the ACE has taken up an action, or is already
// done with it.
func (self *S1Hub) wait_action(action string) string {
	end := self.reactor.Monotonic() + self.action_timeout
	for {
		st, text := self.ace("get_status", nil)
		if text == hub_err_disconnected {
			return text
		}
		if text == "" && (st["status"] == "ready" || (st["status"] == "busy" && st["action"] == action)) {
			return ""
		}
		if self.reactor.Monotonic() >= end {
			return hub_err_action
		}
		if self.stopped() {
			return hub_err_stopped
		}
		self.reactor.Pause(self.reactor.Monotonic() + 0.5)
	}
}

func (self *S1Hub) slot(index int) map[string]interface{} {
	slots, _ := self.ace_status["slots"].([]interface{})
	for i, raw := range slots {
		m, _ := raw.(map[string]interface{})
		if m == nil {
			continue
		}
		at := i
		if v, ok := m["index"]; ok {
			at = int(hub_num(v))
		}
		if at == index {
			return m
		}
	}
	return nil
}

func (self *S1Hub) slot_count() int {
	slots, _ := self.ace_status["slots"].([]interface{})
	return len(slots)
}

func (self *S1Hub) slot_empty(index int) bool {
	m := self.slot(index)
	if m == nil {
		return true
	}
	status, _ := m["status"].(string)
	return status == "" || status == "empty"
}

// slot_look gives the type and colour of a slot: what the user set for it,
// else what the ACE read from the spool.
func (self *S1Hub) slot_look(index int) (kind string, colour []int) {
	if m := self.slot(index); m != nil {
		kind, _ = m["type"].(string)
		colour = hub_colour(m["color"])
	}
	filaments, _ := self.settings["filaments"].(map[string]interface{})
	if edit, ok := filaments[strconv.Itoa(index)].(map[string]interface{}); ok {
		if t, _ := edit["type"].(string); t != "" {
			kind = t
		}
		if c := hub_colour(edit["color"]); c != nil {
			colour = c
		}
	}
	return kind, colour
}

func (self *S1Hub) save_settings() {
	if err := hub_save_settings(self.own_settings, self.settings); err != nil {
		logger.Errorf("filament hub: settings not saved: %v", err)
	}
}

func (self *S1Hub) setting(name string, fallback float64) float64 {
	if v, ok := self.settings[name]; ok {
		return hub_num(v)
	}
	return fallback
}

// ---- inputs ----------------------------------------------------------------

func (self *S1Hub) note_filament_present(eventtime float64, state int) {
	self.filament_present = state
}

func (self *S1Hub) note_cutter_state(eventtime float64, state int) {
	self.cutter_state = state
	self.cutter_edges++
}

func (self *S1Hub) tracker_present() bool {
	if !self.tracker_enable || self.tracker == nil {
		return false
	}
	if self.tracker.signal_type == "adc" {
		return self.tracker.Is_filament_present()
	}
	return self.tracker.filament_present == 1
}

func (self *S1Hub) tracker_pulses() int {
	if self.tracker == nil {
		return 0
	}
	return self.tracker.trackerStatus.Encoder_pulse
}

// ---- status ----------------------------------------------------------------

func (self *S1Hub) Get_status(eventtime float64) map[string]interface{} {
	ext := 1
	hubs := []interface{}{}
	if self.connected() && self.ace_status != nil {
		ext = 0
		st := self.ace_status
		slots := []interface{}{}
		raw_slots, _ := st["slots"].([]interface{})
		for i, raw := range raw_slots {
			m, _ := raw.(map[string]interface{})
			out := map[string]interface{}{"index": i, "status": "empty", "sku": "", "type": "", "color": []int{0, 0, 0},
				"colors": []interface{}{}, "icon_type": 0, "remain": 0, "decorder": 0}
			for k, v := range m {
				out[k] = v
			}
			index := int(hub_num(out["index"]))
			kind, colour := self.slot_look(index)
			out["type"] = kind
			if colour != nil {
				out["color"] = colour
			}
			slots = append(slots, out)
		}
		dryer, _ := st["dryer_status"].(map[string]interface{})
		if dryer == nil {
			dryer = map[string]interface{}{"status": "stop", "target_temp": 0, "duration": 0, "remain_time": 0}
		}
		model, _ := self.ace_info["model"].(string)
		hubs = append(hubs, map[string]interface{}{
			"id":             0,
			"status":         st["status"],
			"dryer_status":   dryer,
			"temp":           int(hub_num(st["temp"])),
			"humidity":       int(hub_num(st["humidity"])),
			"slots":          slots,
			"filament_model": model,
			"enable_rfid":    int(hub_num(st["enable_rfid"])),
			"keystate":       int(hub_num(st["keystate"])),
		})
	}
	ext_status := "ready"
	if ext == 1 && !self.print_with_ace && self.filament_present == 0 {
		ext_status = "runout"
	}
	current := ""
	if ext == 0 {
		current = hub_slot_name(self.cur_ace, self.cur_index)
	}
	out := map[string]interface{}{
		"current_filament": current,
		"auto_refill":      int(self.setting("auto_refill", 0)),
		"ext_spool":        ext,
		"ext_spool_status": ext_status,
		"cutter_state":     self.cutter_state,
		"filament_present": self.filament_present,
		"filament_hubs":    hubs,
		// not in the stock program's status: what this one is doing
		"feed_assist":    self.feed_assist,
		"print_with_ace": self.print_with_ace,
		"last_error":     self.last_error,
	}
	if self.tracker_enable {
		present := 0
		if self.tracker_present() {
			present = 1
		}
		out["tracker_filament_present"] = present
		length := -1.
		if self.tracker != nil {
			length = self.tracker.Get_detection_length()
		}
		out["tracker_detection_length"] = length
	}
	return out
}

// ---- web requests ----------------------------------------------------------

func hub_web_error(text string) error {
	return fmt.Errorf("%s", text)
}

func (self *S1Hub) handle_not_yet(web_request *WebRequest) (interface{}, error) {
	return nil, hub_web_error("not part of this program yet")
}

func (self *S1Hub) web_slot(web_request *WebRequest, need_index bool) (int, error) {
	id := web_request.Get_int("id", 0)
	if id != 0 {
		if id < 0 || id > 3 {
			return -1, hub_web_error(hub_err_hub_id)
		}
		return -1, hub_web_error(hub_err_no_hub)
	}
	if !self.connected() || self.ace_status == nil {
		return -1, hub_web_error(hub_err_no_hub)
	}
	index := web_request.Get_int("index", -1)
	if need_index && (index < 0 || index >= self.slot_count()) {
		return -1, hub_web_error(hub_err_slot)
	}
	return index, nil
}

func (self *S1Hub) handle_info(web_request *WebRequest) (interface{}, error) {
	infos := []interface{}{}
	if self.connected() && self.ace_info != nil {
		info := map[string]interface{}{"id": 0, "slots": self.slot_count(), "SN": "", "date": "", "model": "",
			"firmware": "", "structure_version": ""}
		for k, v := range self.ace_info {
			info[k] = v
		}
		info["id"] = 0
		infos = append(infos, info)
	}
	web_request.Send(map[string]interface{}{"infos": infos})
	return nil, nil
}

func (self *S1Hub) handle_filament_info(web_request *WebRequest) (interface{}, error) {
	index, err := self.web_slot(web_request, true)
	if err != nil {
		return nil, err
	}
	result, text := self.ace("get_filament_info", map[string]interface{}{"index": index})
	if text != "" {
		return nil, hub_web_error(text)
	}
	result["index"] = index
	kind, colour := self.slot_look(index)
	if kind != "" {
		result["type"] = kind
	}
	if colour != nil {
		result["color"] = colour
	}
	web_request.Send(result)
	return nil, nil
}

func (self *S1Hub) handle_set_filament_info(web_request *WebRequest) (interface{}, error) {
	index, err := self.web_slot(web_request, true)
	if err != nil {
		return nil, err
	}
	kind := strings.TrimSpace(web_request.Get_str("type", ""))
	if kind == "" {
		return nil, hub_web_error(hub_err_type)
	}
	entry := map[string]interface{}{"type": kind}
	if colour := hub_colour(web_request.params["color"]); colour != nil {
		entry["color"] = []interface{}{colour[0], colour[1], colour[2]}
	}
	filaments, _ := self.settings["filaments"].(map[string]interface{})
	if filaments == nil {
		filaments = map[string]interface{}{}
	}
	filaments[strconv.Itoa(index)] = entry
	self.settings["filaments"] = filaments
	self.save_settings()
	return nil, nil
}

// handle_filament_recognition forgets what the user set for a slot, so that
// what the ACE reads from the spool shows again.
func (self *S1Hub) handle_filament_recognition(web_request *WebRequest) (interface{}, error) {
	index, err := self.web_slot(web_request, true)
	if err != nil {
		return nil, err
	}
	if filaments, ok := self.settings["filaments"].(map[string]interface{}); ok {
		delete(filaments, strconv.Itoa(index))
		self.save_settings()
	}
	return nil, nil
}

func (self *S1Hub) handle_start_drying(web_request *WebRequest) (interface{}, error) {
	if _, err := self.web_slot(web_request, false); err != nil {
		return nil, err
	}
	temp := web_request.Get_int("temp", 0)
	duration := web_request.Get_int("duration", 0)
	fan := web_request.Get_int("fan_speed", 7000)
	if temp < 20 || temp > 55 {
		return nil, hub_web_error(hub_err_dry_temp)
	}
	if duration <= 0 || duration > 24*60 {
		return nil, hub_web_error(hub_err_dry_time)
	}
	if _, text := self.ace("drying", map[string]interface{}{"temp": temp, "fan_speed": fan, "duration": duration}); text != "" {
		return nil, hub_web_error(text)
	}
	return nil, nil
}

func (self *S1Hub) handle_stop_drying(web_request *WebRequest) (interface{}, error) {
	if _, err := self.web_slot(web_request, false); err != nil {
		return nil, err
	}
	if _, text := self.ace("drying_stop", nil); text != "" {
		return nil, hub_web_error(text)
	}
	return nil, nil
}

func (self *S1Hub) handle_get_config(web_request *WebRequest) (interface{}, error) {
	web_request.Send(map[string]interface{}{
		"auto_refill":               int(self.setting("auto_refill", 0)),
		"runout_detect":             int(self.setting("runout_detect", 1)),
		"flush_volume_min":          self.setting("flush_volume_min", self.flush_min),
		"flush_volume_max":          self.setting("flush_volume_max", self.flush_max),
		"flush_multiplier":          self.setting("flush_multiplier", self.flush_mult),
		"flush_multiplier_editable": 1,
	})
	return nil, nil
}

func (self *S1Hub) handle_set_config(web_request *WebRequest) (interface{}, error) {
	changed := false
	for _, name := range []string{"auto_refill", "runout_detect", "flush_multiplier", "flush_volume_min", "flush_volume_max"} {
		raw, ok := web_request.params[name]
		if !ok || raw == nil {
			continue
		}
		v := hub_num(raw)
		if name == "auto_refill" {
			// saved as asked for; this version does not refill by itself
			self.settings[name] = v != 0
		} else if name == "runout_detect" {
			self.settings[name] = int(v)
		} else if v > 0 {
			self.settings[name] = v
		} else {
			continue
		}
		changed = true
	}
	if _, ok := web_request.params["enable_rfid"]; ok {
		self.once("rfid", "switching the tag reader of the ACE is not part of this program yet")
	}
	if changed {
		self.save_settings()
	}
	return nil, nil
}

// ---- moving ----------------------------------------------------------------

func (self *S1Hub) run(format string, args ...interface{}) {
	self.gcode.Run_script_from_command(fmt.Sprintf(format, args...))
}

func (self *S1Hub) need(macros ...string) {
	for _, name := range macros {
		if self.gcode.Gcode_handlers[name] == nil {
			panic(fmt.Sprintf("the config has no %s, which the filament hub needs here", name))
		}
	}
}

func (self *S1Hub) toolhead() *Toolhead {
	return MustLookupToolhead(self.printer)
}

func (self *S1Hub) homed(axes string) bool {
	now, _ := self.toolhead().Get_status(self.reactor.Monotonic())["homed_axes"].(string)
	for _, axis := range axes {
		if !strings.ContainsRune(now, axis) {
			return false
		}
	}
	return true
}

func (self *S1Hub) home_xy() {
	if !self.homed("xy") {
		self.run("G28 X Y")
	}
}

func (self *S1Hub) nozzle_temp() float64 {
	pheaters := self.printer.Lookup_object("heaters", object.Sentinel{}).(*PrinterHeaters)
	temp, _ := pheaters.Lookup_heater("extruder").Get_temp(self.reactor.Monotonic())
	return temp
}

func (self *S1Hub) hot() bool {
	return self.nozzle_temp() > hub_min_temp
}

func (self *S1Hub) printing() bool {
	stats, _ := self.printer.Lookup_object("print_stats", nil).(*PrintStats)
	return stats != nil && (stats.state == "printing" || stats.state == "paused")
}

func (self *S1Hub) at(x float64, y float64) bool {
	pos := self.toolhead().Get_position()
	return math.Abs(pos[0]-x) <= 0.001 && math.Abs(pos[1]-y) <= 0.001
}

// move_e turns the extruder by so many mm.  A cold nozzle does not let
// filament move, so then the move is left out and false comes back.
func (self *S1Hub) move_e(length float64, speed float64) bool {
	if length == 0 {
		return true
	}
	if !self.hot() {
		return false
	}
	toolhead := self.toolhead()
	pos := toolhead.Get_position()
	toolhead.Manual_move([]interface{}{nil, nil, nil, pos[3] + length}, speed)
	return true
}

// z_hop lifts a nozzle that is lower than height.
func (self *S1Hub) z_hop(height float64, speed float64) {
	if !self.homed("z") {
		return
	}
	toolhead := self.toolhead()
	if pos := toolhead.Get_position(); pos[2] < height {
		toolhead.Manual_move([]interface{}{nil, nil, height}, speed)
	}
}

// gcode_position is where the nozzle is in the coordinates of the print file.
func (self *S1Hub) gcode_position() []float64 {
	move, _ := self.printer.Lookup_object("gcode_move", nil).(*GCodeMove)
	if move == nil {
		return nil
	}
	pos, _ := move.Get_status(self.reactor.Monotonic())["gcode_position"].([]float64)
	return pos
}

// prepare is what the stock program does before a filament command outside
// a print: lift a low nozzle, zero the extruder count, home X and Y.
func (self *S1Hub) prepare() {
	if !self.printing() {
		self.z_hop(2.0, 10.0)
		self.run("G92 E0")
	}
	self.home_xy()
}

func (self *S1Hub) move_to_throw_position() {
	self.need("TO_THROW_POSITION")
	self.home_xy()
	self.run("G90\nTO_THROW_POSITION")
	self.toolhead().Wait_moves()
}

func (self *S1Hub) move_to_sweep_position() {
	if self.homed("xy") && self.at(self.sweep_x, self.sweep_y) {
		return
	}
	self.need("MOVE_TO_PRE_SWEEP_POSITION_SAFE", "MOVE_TO_SWEEP_POSITION")
	self.home_xy()
	self.run("G90\nMOVE_TO_PRE_SWEEP_POSITION_SAFE\nMOVE_TO_SWEEP_POSITION")
	self.toolhead().Wait_moves()
}

// move_to_sweep_position2 is the way to the chute after a cut: back from
// the front first, then across.
func (self *S1Hub) move_to_sweep_position2() {
	if self.homed("xy") && self.at(self.sweep_x, self.sweep_y) {
		return
	}
	self.need("MOVE_TO_SWEEP_POSITION")
	self.home_xy()
	speed := self.shake_speed * 60
	self.run("G90\nG1 Y%.3f F%.0f\nG1 X%.3f F%.0f\nMOVE_TO_SWEEP_POSITION", self.pre_sweep_y+10, speed, self.pre_sweep_x, speed)
	self.toolhead().Wait_moves()
}

func (self *S1Hub) move_to_impact_position() {
	if self.homed("xy") && self.at(self.impact_x, self.impact_y) {
		return
	}
	self.need("MOVE_TO_IMPACT_POSITION")
	self.home_xy()
	self.run("G90\nMOVE_TO_IMPACT_POSITION")
	self.toolhead().Wait_moves()
}

func (self *S1Hub) shake_waste() {
	self.need("MOVE_TO_PRE_SWEEP_POSITION", "MOVE_TO_SWEEP_POSITION")
	self.run("G90\nMOVE_TO_PRE_SWEEP_POSITION\nMOVE_TO_SWEEP_POSITION")
	self.toolhead().Wait_moves()
}

func (self *S1Hub) wipe_filament() {
	self.need("WIPE_ENTER", "WIPE_NOZZLE1", "WIPE_STOP")
	self.run("G90\nWIPE_ENTER\nWIPE_NOZZLE1\nWIPE_NOZZLE1\nWIPE_NOZZLE1\nWIPE_STOP")
}

func (self *S1Hub) throw_one() {
	self.move_to_throw_position()
	self.wipe_filament()
	self.move_to_throw_position()
}

func (self *S1Hub) fan_value() float64 {
	if fan, ok := self.printer.Lookup_object("fan", nil).(*PrinterFan); ok && fan != nil {
		return fan.Get_status(self.reactor.Monotonic())["speed"]
	}
	return 0
}

func (self *S1Hub) set_fan(value float64) {
	if self.gcode.Gcode_handlers["M106"] != nil {
		self.run("M106 S%.0f", math.Max(0, math.Min(255, value)))
	}
}

// ---- the cut ---------------------------------------------------------------

// raise_current gives a motor at least the cutting current and says what it
// had, so that restore_current can put it back.
func (self *S1Hub) raise_current(stepper string) (run float64, hold float64, ok bool) {
	driver, _ := self.printer.Lookup_object("tmc2209 "+stepper, nil).(*TMC2209)
	if driver == nil || driver.Get_status == nil {
		self.once("current "+stepper, "no driver to raise the current of %s: cutting at the configured current", stepper)
		return 0, 0, false
	}
	status := driver.Get_status(self.reactor.Monotonic())
	run, hold = hub_num(status["run_current"]), hub_num(status["hold_current"])
	if run <= 0 {
		self.once("current "+stepper, "the current of %s is not known: cutting at the configured current", stepper)
		return 0, 0, false
	}
	self.run("SET_TMC_CURRENT STEPPER=%s CURRENT=%.1f HOLDCURRENT=%.1f", stepper,
		math.Max(run, hub_cut_run_current), math.Max(hold, hub_cut_hold_current))
	self.reactor.Pause(self.reactor.Monotonic() + 0.2)
	logger.Infof("filament hub: %s current for the cut %.2f A (hold %.2f A), was %.2f A (hold %.2f A)", stepper,
		math.Max(run, hub_cut_run_current), math.Max(hold, hub_cut_hold_current), run, hold)
	return run, hold, true
}

func (self *S1Hub) restore_current(stepper string, run float64, hold float64, ok bool) {
	if !ok {
		return
	}
	if hold > 0 {
		self.run("SET_TMC_CURRENT STEPPER=%s CURRENT=%.2f HOLDCURRENT=%.2f", stepper, run, hold)
	} else {
		self.run("SET_TMC_CURRENT STEPPER=%s CURRENT=%.2f", stepper, run)
	}
	self.reactor.Pause(self.reactor.Monotonic() + 0.1)
	if driver, _ := self.printer.Lookup_object("tmc2209 "+stepper, nil).(*TMC2209); driver != nil && driver.Get_status != nil {
		status := driver.Get_status(self.reactor.Monotonic())
		logger.Infof("filament hub: %s current back at %.2f A (hold %.2f A)", stepper,
			hub_num(status["run_current"]), hub_num(status["hold_current"]))
	}
}

// cut presses the cutter's lever against the front of the printer: from
// the impact position one slow move in Y to cutter_position, nothing else.
// It leaves the head there.  The text is empty when the cutter's switch
// changed at least once.
func (self *S1Hub) cut() (text string) {
	if self.cutter_position < self.y_min {
		return fmt.Sprintf("cutter_position %.1f is outside the printer (Y from %.1f): not cutting", self.cutter_position, self.y_min)
	}
	rx, hx, okx := self.raise_current("stepper_x")
	ry, hy, oky := self.raise_current("stepper_y")
	defer func() {
		self.restore_current("stepper_x", rx, hx, okx)
		self.restore_current("stepper_y", ry, hy, oky)
	}()
	self.move_to_impact_position()
	if !self.at(self.impact_x, self.impact_y) {
		pos := self.toolhead().Get_position()
		return fmt.Sprintf("the head is at X%.1f Y%.1f and not at the impact position X%.1f Y%.1f: not cutting",
			pos[0], pos[1], self.impact_x, self.impact_y)
	}
	self.cutter_edges = 0
	toolhead := self.toolhead()
	toolhead.Manual_move([]interface{}{nil, self.cutter_position}, self.impact_speed)
	if !self.move_e(-self.springback, 10.0) {
		self.say("the nozzle is cold, so the extruder does not pull back after the cut")
	}
	toolhead.Wait_moves()
	for i := 0; i < 2 && self.cutter_edges == 0; i++ {
		self.reactor.Pause(self.reactor.Monotonic() + 1.0)
	}
	logger.Infof("filament hub: cut done, cutter switch changed %d times, reads %d", self.cutter_edges, self.cutter_state)
	if self.cutter_edges == 0 {
		return hub_err_cutter
	}
	return ""
}

// ---- loading ---------------------------------------------------------------

func (self *S1Hub) set_current(ace int, index int) {
	if ace < 0 || index < 0 {
		ace, index = -1, -1
	}
	before := hub_num(self.settings["filament_index"])
	_, had := self.settings["filament_index"]
	self.cur_ace, self.cur_index = ace, index
	if index >= 0 {
		self.settings["filament_index"] = ace*4 + index
		// kept after an unload too: the first slot to try when filament is
		// found in the tube and nothing says whose it is
		self.settings["last_slot"] = ace*4 + index
	} else {
		self.settings["filament_index"] = -1
	}
	if !had || before != hub_num(self.settings["filament_index"]) {
		self.save_settings()
	}
}

func (self *S1Hub) check_slot(ace int, index int) string {
	if ace != 0 {
		if ace < 0 || ace > 3 {
			return hub_err_hub_id
		}
		return hub_err_no_hub
	}
	if !self.connected() || self.ace_status == nil {
		return hub_err_no_hub
	}
	if index < 0 || index >= self.slot_count() {
		return hub_err_slot
	}
	return ""
}

func (self *S1Hub) stop_feed(index int) {
	self.ace("stop_feed_filament", map[string]interface{}{"index": index})
}

// feed_filament brings a slot's filament from the ACE into the extruder.
func (self *S1Hub) feed_filament(ace int, index int) string {
	if self.stopped() {
		return hub_err_stopped
	}
	if text := self.check_slot(ace, index); text != "" {
		return text
	}
	if self.slot_empty(index) {
		return hub_err_empty
	}
	self.move_to_sweep_position()
	if self.filament_present == 1 && self.cur_ace == ace && self.cur_index == index {
		logger.Info("filament hub: feed filament already done")
		return ""
	}
	speed := self.feed_speed
	for timeouts := 0; ; {
		if text := self.wait_ready(0); text != "" {
			return text
		}
		if _, text := self.ace("feed_filament", map[string]interface{}{"index": index, "length": int(self.feed_max_length), "speed": speed}); text != "" {
			if text == hub_err_disconnected {
				return text
			}
			return hub_err_response
		}
		if text := self.wait_action("feeding"); text != "" {
			self.stop_feed(index)
			return text
		}
		deadline := self.reactor.Monotonic() + self.feed_max_length/float64(speed)
		for self.filament_present != 1 && self.reactor.Monotonic() < deadline {
			if self.stopped() {
				self.stop_feed(index)
				return hub_err_stopped
			}
			if !self.connected() {
				return hub_err_disconnected
			}
			self.reactor.Pause(self.reactor.Monotonic() + 0.1)
		}
		if self.filament_present == 1 {
			break
		}
		// It did not arrive.  Stop, help with the extruder in case it is
		// right in front of it, pull back a little and try again.
		self.stop_feed(index)
		if text := self.wait_ready(0); text != "" {
			return text
		}
		if self.move_e(self.load_push, hub_load_speed) {
			self.toolhead().Wait_moves()
		}
		if self.filament_present == 1 {
			break
		}
		timeouts++
		if timeouts >= hub_feed_timeouts {
			return hub_err_feed
		}
		self.say("slot %d did not reach the head, trying again (%d of %d)", index+1, timeouts+1, hub_feed_timeouts)
		self.ace("unwind_filament", map[string]interface{}{"index": index, "length": hub_retry_pullback, "speed": self.unwind_speed, "mode": 0})
		self.wait_action("unwinding")
	}
	// The head sees it: slow down and let the extruder take it in.
	self.ace("update_feeding_speed", map[string]interface{}{"index": index, "speed": int(hub_load_speed)})
	if self.move_e(self.load_push, hub_load_speed) {
		self.toolhead().Wait_moves()
	}
	self.stop_feed(index)
	self.set_current(ace, index)
	return self.wait_ready(0)
}

func (self *S1Hub) throw_wait(index int) float64 {
	delay := self.throw_delay
	kind, _ := self.slot_look(index)
	upper := strings.ToUpper(kind)
	if upper == "PLA SILK" || strings.Contains(upper, "PETG") || strings.Contains(upper, "ABS") {
		delay = 10.0
	}
	if self.nozzle_temp() >= 250 && delay < 10 {
		delay = 12.0
	}
	return delay
}

// extrude_filament pushes filament out over the waste chute, in steps, each
// cooled and knocked off before the next.  With done, it ends as soon as
// done says so.  A length of 0 is only the cooling, knocking off and wiping.
func (self *S1Hub) extrude_filament(length float64, speed float64, retract float64, index int, done func() bool) string {
	if length < 0 {
		length = 0
	}
	if speed <= 0 {
		speed = self.sweep_speed
	}
	steps := int(math.Ceil(math.Max(length/hub_purge_step, 1)))
	step_len := math.Ceil(length / float64(steps))
	delay := self.throw_wait(index)
	fan := self.fan_value() * 255
	defer self.set_fan(fan)
	finished := false
	for step := 0; step < steps && !finished; step++ {
		if self.stopped() {
			return hub_err_stopped
		}
		self.set_fan(self.sweep_fan)
		if step > 0 {
			self.move_to_throw_position()
		}
		self.pause(hub_purge_step_wait)
		for left := step_len; left > 0 && !self.stopped(); left -= hub_purge_piece {
			if done != nil && done() {
				finished = true
				break
			}
			if !self.move_e(math.Min(left, hub_purge_piece), speed) {
				return hub_err_cold
			}
			self.toolhead().Wait_moves()
		}
		if self.stopped() {
			return hub_err_stopped
		}
		if delay > 0 {
			self.set_fan(255)
			self.pause(delay)
		}
		if step+1 < steps && !finished {
			self.shake_waste()
		}
	}
	if self.move_e(-retract, 10.0) {
		self.toolhead().Wait_moves()
	}
	self.shake_waste()
	self.wipe_filament()
	return ""
}

// sweep_filament pushes out what is left of the filament before, after a load.
func (self *S1Hub) sweep_filament(index int) string {
	_, to := self.slot_look(index)
	from := hub_colour(self.settings["purge_color"])
	length := hub_purge_length(from != nil && to != nil, from, to,
		self.setting("flush_volume_min", self.flush_min), self.setting("flush_volume_max", self.flush_max),
		self.setting("flush_multiplier", self.flush_mult), self.diameter)
	self.say("pushing out %.0f mm to clear the nozzle", length)
	text := self.extrude_filament(length, self.sweep_speed, 0., index, nil)
	if text == "" && to != nil {
		self.settings["purge_color"] = []interface{}{to[0], to[1], to[2]}
		self.save_settings()
	}
	return text
}

// ---- unloading -------------------------------------------------------------

func (self *S1Hub) stop_unwind(index int) {
	self.ace("stop_unwind_filament", map[string]interface{}{"index": index})
}

// unwind_to_safe pulls a slot's filament back until its tip rests behind
// the tracker (or, on a printer without one, a fixed length behind the
// head's switch).
func (self *S1Hub) unwind_to_safe(index int) string {
	if self.slot_empty(index) {
		return ""
	}
	if self.filament_present == 0 && !self.tracker_present() && self.tracker_enable {
		return "" // nothing in the tube
	}
	self.run("G92 E0")
	if text := self.wait_ready(0); text != "" {
		return text
	}
	speed := self.unwind_speed
	length := int(self.unwind_length)
	if self.filament_present == 1 {
		// The extruder still holds it: the ACE pulls gently while the
		// extruder lets go of it bit by bit.
		if _, text := self.ace("unwind_filament", map[string]interface{}{"index": index, "length": length, "speed": hub_pull_ace_speed, "mode": 0}); text != "" {
			return text
		}
		if text := self.wait_action("unwinding"); text != "" {
			return text
		}
		for pass := 0; pass < hub_pull_passes && self.filament_present == 1; pass++ {
			if !self.move_e(-hub_pull_step, hub_pull_speed) {
				self.stop_unwind(index)
				return hub_err_cold
			}
			self.toolhead().Wait_moves()
			self.reactor.Pause(self.reactor.Monotonic() + 0.1)
		}
		self.ace("update_unwinding_speed", map[string]interface{}{"index": index, "speed": speed})
	} else {
		if _, text := self.ace("unwind_filament", map[string]interface{}{"index": index, "length": length, "speed": speed, "mode": 0}); text != "" {
			return text
		}
		if text := self.wait_action("unwinding"); text != "" {
			return text
		}
	}
	if !self.tracker_enable {
		// no tracker to say when it is out: the whole length it is
		return self.wait_ready(0)
	}
	end := self.reactor.Monotonic() + 1.5*float64(length)/float64(speed)
	for self.reactor.Monotonic() < end {
		if !self.tracker_present() {
			// past the tracker: let it run on so far that the tip is well clear
			safe := 100.
			if self.tracker != nil {
				safe = float64(self.tracker.Get_safe_unwind_len())
			}
			self.reactor.Pause(self.reactor.Monotonic() + safe/float64(speed))
			self.stop_unwind(index)
			return self.wait_ready(0)
		}
		if st, text := self.ace("get_status", nil); text == "" && st["status"] == "ready" {
			break // it ran the whole length
		} else if text == hub_err_disconnected {
			return text
		}
		self.reactor.Pause(self.reactor.Monotonic() + 0.1)
	}
	self.stop_unwind(index)
	if text := self.wait_ready(0); text != "" {
		return text
	}
	if self.tracker_present() {
		return hub_err_unwind
	}
	return ""
}

// unwind_with_retry is unwind_to_safe, tried a second time when the
// filament did not come back.
func (self *S1Hub) unwind_with_retry(index int) string {
	text := ""
	for try := 0; try < hub_unwind_tries; try++ {
		if text = self.unwind_to_safe(index); text != hub_err_unwind {
			return text
		}
		if try+1 < hub_unwind_tries {
			self.say("slot %d did not come back, trying again", index+1)
		}
	}
	return text
}

// unwind_filament takes the loaded slot out of the head: cut, then pull back.
func (self *S1Hub) unwind_filament(index int) string {
	if !self.connected() {
		return hub_err_no_hub
	}
	if self.filament_present == 1 {
		if !self.hot() {
			return hub_err_cold
		}
		self.z_hop(2.0, 10.0)
		self.move_e(-1.0, 10.0)
		if text := self.cut(); text != "" {
			self.say("%s (going on, as the stock program does)", text)
		}
		self.move_to_sweep_position()
		self.move_e(hub_unwind_push_len, hub_unwind_push_speed)
		self.toolhead().Wait_moves()
	} else {
		self.move_to_sweep_position()
	}
	text := self.unwind_with_retry(index)
	self.stop_unwind(index)
	if text != "" {
		return text
	}
	self.set_current(-1, -1)
	return self.wait_ready(0)
}

// pull_turns_tracker pulls a slot a little and tells whether that moved
// the filament at the tracker.
func (self *S1Hub) pull_turns_tracker(index int) bool {
	before, was := self.tracker_pulses(), self.tracker_present()
	if _, text := self.ace("unwind_filament", map[string]interface{}{"index": index, "length": hub_probe_pull, "speed": int(hub_pull_speed), "mode": 0}); text != "" {
		return false
	}
	self.wait_action("unwinding")
	self.wait_ready(30)
	return self.tracker_pulses()-before >= 3 || (was && !self.tracker_present())
}

// which_slot finds the slot whose filament is at the tracker when nothing
// says which one is loaded: each slot with filament is pulled a little, and
// the one that makes the tracker's wheel turn is it.  If none does while the
// extruder still holds the filament, the extruder lets go of it and the
// slots are tried once more.
func (self *S1Hub) which_slot() int {
	if self.cur_ace == 0 && self.cur_index >= 0 {
		return self.cur_index
	}
	candidates := []int{}
	likely := -1
	if v, ok := self.settings["last_slot"]; ok {
		likely = int(hub_num(v))
	}
	if likely >= 0 && likely < self.slot_count() && !self.slot_empty(likely) {
		candidates = append(candidates, likely)
	}
	for i := 0; i < self.slot_count(); i++ {
		if i != likely && !self.slot_empty(i) {
			candidates = append(candidates, i)
		}
	}
	for round := 0; round < 2 && !self.stopped(); round++ {
		for _, index := range candidates {
			if self.pull_turns_tracker(index) {
				logger.Infof("filament hub: the filament in the tube belongs to slot %d", index+1)
				return index
			}
		}
		if round > 0 || self.filament_present != 1 || !self.move_e(-hub_probe_pull, hub_pull_speed) {
			break
		}
		self.toolhead().Wait_moves()
	}
	return -1
}

// unwind_all takes out whatever is in the head or on the way to it.  With
// strict, a cut that the cutter's switch did not confirm ends it.
func (self *S1Hub) unwind_all() string {
	if !self.connected() {
		return hub_err_no_hub
	}
	if self.filament_present == 0 && !self.tracker_present() {
		logger.Info("filament hub: no filament detected, nothing to pull back")
		self.set_current(-1, -1)
		return ""
	}
	if self.filament_present == 1 && !self.hot() {
		return hub_err_cold
	}
	self.home_xy()
	self.run("G92 E0")
	self.z_hop(2.0, 10.0)
	if text := self.cut(); text != "" {
		return text
	}
	self.move_to_sweep_position2()
	if self.tracker_present() {
		index := self.which_slot()
		if index < 0 {
			return hub_err_unknown_trk
		}
		if text := self.unwind_with_retry(index); text != "" {
			return text
		}
	}
	if self.filament_present == 1 {
		return hub_err_unknown_head
	}
	self.set_current(-1, -1)
	self.run("G92 E0")
	return self.wait_ready(0)
}

// switch_filament makes a slot the one in the head.
func (self *S1Hub) switch_filament(index int) string {
	if self.filament_present == 1 && self.cur_ace == 0 && self.cur_index == index {
		return ""
	}
	if self.tracker_present() || self.filament_present == 1 {
		if self.cur_ace == 0 && self.cur_index == index && self.filament_present == 0 {
			return self.feed_filament(0, index)
		}
		if text := self.unwind_all(); text != "" {
			return text
		}
	}
	if self.filament_present == 1 {
		return hub_err_unknown_head
	}
	if self.tracker_present() {
		return hub_err_unknown_trk
	}
	self.set_current(-1, -1)
	return self.feed_filament(0, index)
}

// ---- feed assist -----------------------------------------------------------

func (self *S1Hub) start_feed_assist() {
	if self.feed_assist {
		self.stop_feed_assist()
	}
	if !self.connected() || self.cur_ace != 0 || self.cur_index < 0 {
		return
	}
	if _, text := self.ace("start_feed_assist", map[string]interface{}{"index": self.cur_index}); text != "" {
		self.say("the ACE did not take up helping the extruder: %s", text)
		return
	}
	self.feed_assist = true
}

func (self *S1Hub) stop_feed_assist() {
	if !self.feed_assist {
		return
	}
	self.feed_assist = false
	if !self.connected() || self.cur_index < 0 {
		return
	}
	self.ace("stop_feed_assist", map[string]interface{}{"index": self.cur_index})
	self.wait_ready(20)
}

// ---- commands --------------------------------------------------------------

// fail ends a command with a message.  A stop that came from a cancel is no
// error: the cancel itself tidies up.
func (self *S1Hub) fail(text string) {
	if text == "" || text == hub_err_stopped {
		return
	}
	self.last_error = text
	panic(text)
}

func (self *S1Hub) params(argv interface{}) (ace int, index int, gcmd *GCodeCommand) {
	gcmd = argv.(*GCodeCommand)
	return gcmd.Get_int("ID", 0, nil, nil), gcmd.Get_int("INDEX", 0, nil, nil), gcmd
}

func (self *S1Hub) Cmd_not_yet(argv interface{}) error {
	panic("not part of this program yet: " + strings.Fields(argv.(*GCodeCommand).Get_commandline())[0])
}

func (self *S1Hub) Cmd_FEED_FILAMENT(argv interface{}) error {
	ace, index, gcmd := self.params(argv)
	keep := gcmd.Get_int("KEEP_OLD_POSITION", 0, nil, nil)
	if !self.hot() {
		self.fail(hub_err_cold)
	}
	self.fail(self.check_slot(ace, index))
	if self.filament_present == 1 && !(self.cur_ace == ace && self.cur_index == index) {
		self.fail(hub_err_unknown_head)
	}
	if self.tracker_present() && self.filament_present == 0 && !(self.cur_ace == ace && self.cur_index == index) {
		self.fail(hub_err_unknown_trk)
	}
	self.last_error = ""
	self.stop_feed_assist()
	self.prepare()
	already := self.filament_present == 1
	self.fail(self.feed_filament(ace, index))
	if self.stopped() {
		return nil
	}
	if !already {
		self.ace("start_feed_assist", map[string]interface{}{"index": index})
		text := self.sweep_filament(index)
		self.ace("stop_feed_assist", map[string]interface{}{"index": index})
		self.wait_ready(20)
		self.fail(text)
	}
	if keep == 0 && !self.stopped() {
		self.move_to_throw_position()
	}
	return nil
}

func (self *S1Hub) Cmd_UNWIND_FILAMENT(argv interface{}) error {
	gcmd := argv.(*GCodeCommand)
	ace, index := gcmd.Get_int("ID", -1, nil, nil), gcmd.Get_int("INDEX", -1, nil, nil)
	self.last_error = ""
	self.stop_feed_assist()
	self.prepare()
	if ace < 0 && index < 0 {
		ace, index = self.cur_ace, self.cur_index
	}
	known := self.cur_ace >= 0 && self.cur_index >= 0
	if known && !(ace == self.cur_ace && index == self.cur_index) {
		self.fail(hub_err_unknown_head)
	}
	if !known {
		// Nothing is known to be loaded.  If there is filament all the
		// same, the command that finds the slot itself takes it out.
		if self.filament_present == 1 || self.tracker_present() {
			self.fail(self.unwind_all())
			self.move_to_throw_position()
		}
		return nil
	}
	self.move_to_throw_position()
	self.fail(self.unwind_filament(index))
	return nil
}

func (self *S1Hub) Cmd_UNWIND_ALL_FILAMENT(argv interface{}) error {
	self.last_error = ""
	self.stop_feed_assist()
	self.fail(self.unwind_all())
	return nil
}

func (self *S1Hub) Cmd_CUT_FILAMENT(argv interface{}) error {
	self.prepare()
	if text := self.cut(); text != "" {
		// the stock program does not end the command on this
		self.say("%s", text)
	}
	self.move_to_throw_position()
	return nil
}

func (self *S1Hub) Cmd_EXTRUDE_FILAMENT(argv interface{}) error {
	gcmd := argv.(*GCodeCommand)
	length := gcmd.Get_float("LENGTH", 0., nil, nil, nil, nil)
	speed := gcmd.Get_float("SPEED", 0., nil, nil, nil, nil)
	if !self.hot() {
		self.fail(hub_err_cold)
	}
	if !self.homed("xyz") {
		self.fail(hub_err_home)
	}
	if length > 3000 {
		length = 3000
	}
	self.move_to_throw_position()
	self.fail(self.extrude_filament(length, speed, self.sweep_retract, self.cur_index, nil))
	self.move_to_throw_position()
	return nil
}

// Cmd_CLEAN_PIPE pushes out what is left of a spool that ran out, so that
// the next one can be loaded.  It pushes until the head's switch no longer
// sees filament, 4 m at most.
func (self *S1Hub) Cmd_CLEAN_PIPE(argv interface{}) error {
	if self.filament_present == 0 {
		return nil
	}
	if self.nozzle_temp() < hub_clean_temp-1 {
		self.run("M109 S%.0f", hub_clean_temp)
	}
	self.move_to_throw_position()
	helping := false
	if !self.feed_assist && self.connected() && self.cur_ace == 0 && self.cur_index >= 0 && !self.slot_empty(self.cur_index) {
		_, text := self.ace("start_feed_assist", map[string]interface{}{"index": self.cur_index})
		helping = text == ""
	}
	text := self.extrude_filament(hub_clean_length, hub_load_speed, self.sweep_retract, self.cur_index,
		func() bool { return self.filament_present == 0 })
	if helping {
		self.ace("stop_feed_assist", map[string]interface{}{"index": self.cur_index})
		self.wait_ready(20)
	}
	self.fail(text)
	if self.stopped() {
		return nil
	}
	self.move_to_throw_position()
	if self.move_e(self.load_push, hub_load_speed) {
		self.toolhead().Wait_moves()
	}
	self.throw_one()
	if self.filament_present == 1 {
		self.fail(hub_err_unknown_head)
	}
	self.set_current(-1, -1)
	return nil
}

func (self *S1Hub) Cmd_SET_CURRENT_FILAMENT(argv interface{}) error {
	gcmd := argv.(*GCodeCommand)
	ace, index := gcmd.Get_int("ID", -1, nil, nil), gcmd.Get_int("INDEX", -1, nil, nil)
	if ace >= 0 && index >= 0 {
		self.fail(self.check_slot(ace, index))
	}
	self.set_current(ace, index)
	return nil
}

func (self *S1Hub) Cmd_ACE_STATUS(argv interface{}) error {
	raw, _ := json.Marshal(self.Get_status(self.reactor.Monotonic()))
	argv.(*GCodeCommand).Respond_info(string(raw), true)
	return nil
}

func (self *S1Hub) Cmd_ACE_INFO(argv interface{}) error {
	raw, _ := json.Marshal(self.ace_info)
	argv.(*GCodeCommand).Respond_info(string(raw), true)
	return nil
}

// Cmd_TEST_HUB: only the two actions that move filament at the ACE alone.
func (self *S1Hub) Cmd_TEST_HUB(argv interface{}) error {
	gcmd := argv.(*GCodeCommand)
	action := gcmd.Get_int("ACTION", 1, nil, nil)
	ace, index := gcmd.Get_int("ID", 0, nil, nil), gcmd.Get_int("INDEX", 0, nil, nil)
	length := gcmd.Get_int("LENGTH", 10, nil, nil)
	speed := gcmd.Get_int("SPEED", 50, nil, nil)
	if action != 14 && action != 15 {
		panic(fmt.Sprintf("TEST_HUB ACTION=%d is not part of this program yet (only 14 and 15)", action))
	}
	self.fail(self.check_slot(ace, index))
	self.stop_feed_assist()
	if action == 14 {
		if _, text := self.ace("feed_filament", map[string]interface{}{"index": index, "length": length, "speed": speed}); text != "" {
			self.fail(text)
		}
		self.wait_action("feeding")
	} else {
		mode := gcmd.Get_int("MODE", 1, nil, nil)
		if _, text := self.ace("unwind_filament", map[string]interface{}{"index": index, "length": length, "speed": speed, "mode": mode}); text != "" {
			self.fail(text)
		}
		self.fail(self.wait_action("unwinding"))
	}
	self.fail(self.wait_ready(0))
	return nil
}

// ---- the print job ---------------------------------------------------------

func (self *S1Hub) job_path(params []interface{}) string {
	if len(params) > 0 {
		if path, ok := params[0].(string); ok {
			return path
		}
	}
	return ""
}

func (self *S1Hub) handle_pre_cancel([]interface{}) error {
	self.stop_print = true
	return nil
}

func (self *S1Hub) handle_post_cancel([]interface{}) error {
	self.stop_print = false
	self.print_with_ace = false
	return nil
}

// handle_start_print runs before the first line of a print file.  With an
// ACE, a file that never changes filament gets its one slot loaded here.
func (self *S1Hub) handle_start_print(params []interface{}) error {
	self.stop_print, self.t_index, self.pending_slot, self.last_error = false, -1, -1, ""
	self.mapping = nil
	self.print_with_ace = self.connected() && self.ace_status != nil
	if !self.print_with_ace {
		return nil
	}
	path := self.job_path(params)
	self.mapping = hub_read_mapping(path)
	if hub_file_has_t(path) {
		return nil // the file's own T lines load what it needs
	}
	slot := -1
	if len(self.mapping) == 1 {
		for _, s := range self.mapping {
			slot = s
		}
	} else if v, ok := self.mapping[0]; ok {
		slot = v
	} else if self.filament_present == 1 && self.cur_ace == 0 && self.cur_index >= 0 {
		slot = self.cur_index
	}
	if slot < 0 {
		self.print_with_ace = false
		self.fail(hub_err_parse)
	}
	self.fail(self.check_slot(slot/4, slot%4))
	index := slot % 4
	if !(self.filament_present == 1 && self.cur_ace == 0 && self.cur_index == index) {
		self.say("loading slot %d for this print", index+1)
		if !self.hot() {
			self.run("M109 S%.0f", hub_start_temp)
		}
		self.run("SAVE_GCODE_STATE NAME=S1_HUB")
		text := self.switch_filament(index)
		if text == "" {
			self.ace("start_feed_assist", map[string]interface{}{"index": index})
			text = self.sweep_filament(index)
			self.ace("stop_feed_assist", map[string]interface{}{"index": index})
			self.wait_ready(20)
		}
		self.run("RESTORE_GCODE_STATE NAME=S1_HUB MOVE=0")
		self.fail(text)
	}
	if !self.stopped() {
		self.start_feed_assist()
	}
	return nil
}

func (self *S1Hub) handle_pause_print([]interface{}) error {
	self.stop_feed_assist()
	return nil
}

// handle_resume_print runs when a paused print goes on.  A change that the
// pause interrupted is done first.
func (self *S1Hub) handle_resume_print([]interface{}) error {
	if !self.print_with_ace {
		return nil
	}
	if self.pending_slot >= 0 {
		slot := self.pending_slot
		self.pending_slot = -1
		self.change_to(slot, true)
		return nil
	}
	self.start_feed_assist()
	if self.reprint_extrude > 0 && self.filament_present == 1 {
		self.run("SAVE_GCODE_STATE NAME=S1_HUB")
		if self.move_e(self.reprint_extrude, hub_load_speed) {
			self.toolhead().Wait_moves()
		}
		self.run("RESTORE_GCODE_STATE NAME=S1_HUB MOVE=0")
	}
	return nil
}

// end_job is the same for a cancel and for the end of the file: the ACE
// stops helping, and filament that is still in the head is pulled back
// while the nozzle is hot.
func (self *S1Hub) end_job(pull_back bool) {
	defer func() {
		if err := recover(); err != nil {
			if err == "exit" {
				panic(err)
			}
			self.last_error = fmt.Sprint(err)
			self.say("the filament was not pulled back: %v", err)
		}
		self.ending = false
		self.print_with_ace = false
		self.pending_slot = -1
	}()
	if !self.print_with_ace {
		return
	}
	self.ending = true
	self.stop_feed_assist()
	if pull_back && (self.filament_present == 1 || self.tracker_present()) {
		if text := self.unwind_all(); text != "" {
			self.last_error = text
			self.say("the filament was not pulled back: %s", text)
		}
	}
}

func (self *S1Hub) handle_cancel_print([]interface{}) error {
	self.end_job(true)
	return nil
}

func (self *S1Hub) handle_finish_print([]interface{}) error {
	self.end_job(true)
	self.stop_print = false
	return nil
}

func (self *S1Hub) handle_error_print([]interface{}) error {
	self.end_job(false)
	return nil
}

// pause_on stops the print for something the user has to look at.
func (self *S1Hub) pause_on(text string) {
	self.last_error = text
	self.gcode.Respond_raw("!! " + text)
	self.say("the print is paused: %s", text)
	if self.gcode.Gcode_handlers["PAUSE"] != nil {
		self.run("PAUSE")
	}
}

// Cmd_T changes to another filament inside a print.  Outside a print it
// does nothing, as in the stock program.
func (self *S1Hub) Cmd_T(tool int) error {
	if self.stop_print || !self.print_with_ace {
		return nil
	}
	self.t_index++
	slot := tool
	if v, ok := self.mapping[tool]; ok {
		slot = v
	}
	self.change_to(slot, false)
	return nil
}

// change_to does the change.  On something the user can put right it pauses
// the print and remembers the slot, so that going on tries the change again.
func (self *S1Hub) change_to(slot int, resumed bool) {
	if !self.hot() {
		self.pending_slot = slot
		self.pause_on(hub_err_cold)
		return
	}
	if !self.homed("xyz") {
		self.fail(hub_err_home)
	}
	index := slot % 4
	if text := self.check_slot(slot/4, index); text != "" {
		self.fail(text)
	}
	if self.slot_empty(index) {
		self.pending_slot = slot
		self.pause_on(hub_err_empty)
		return
	}
	loaded := self.filament_present == 1 && self.cur_ace == 0 && self.cur_index == index
	if loaded && self.t_index > 0 && !resumed {
		self.start_feed_assist()
		return
	}
	sd, _ := self.printer.Lookup_object("virtual_sdcard", nil).(*VirtualSD)
	self.run("SAVE_GCODE_STATE NAME=S1_HUB")
	restored := false
	restore := func() {
		if !restored {
			restored = true
			self.run("RESTORE_GCODE_STATE NAME=S1_HUB MOVE=0")
		}
	}
	defer restore()
	// where the file left the nozzle, in the file's own coordinates: the way
	// back goes through the G-code layer, so the bed map stays applied
	gcode_pos := self.gcode_position()
	fan := self.fan_value() * 255

	self.stop_feed_assist()
	if !loaded {
		self.move_e(-self.retract_before, 40.0)
	}
	if lift := math.Min(hub_change_lift, self.z_max-self.toolhead().Get_position()[2]); lift > 0.01 {
		self.run("G91\nG1 Z%.3f F600\nG90", lift)
	}
	text := ""
	if loaded {
		self.move_to_sweep_position()
	} else {
		self.set_fan(0)
		if self.filament_present == 1 {
			self.move_to_impact_position()
		}
		text = self.switch_filament(index)
	}
	if text == "" {
		self.ace("start_feed_assist", map[string]interface{}{"index": index})
		text = self.sweep_filament(index)
		if text == "" && !self.stopped() {
			// Hot, full, over the waste chute, and the ACE pushes along: the
			// place for a test that was asked for (extras_s1_flow.go).
			self.printer.Send_event("s1_hub:nozzle_filled", nil)
		}
		self.ace("stop_feed_assist", map[string]interface{}{"index": index})
		self.wait_ready(20)
	}
	self.set_fan(fan)
	if text == hub_err_stopped || self.stopped() {
		return // a cancel is on its way and tidies up
	}
	if text != "" {
		self.pending_slot = slot
		restore()
		self.pause_on(text)
		return
	}
	self.start_feed_assist()

	// Back to work: straight to where the file goes next, then down.
	self.need("WIPE_EXIT")
	self.run("G90\nWIPE_EXIT")
	x, y := 0., 0.
	has_x, has_y := false, false
	if sd != nil && !resumed {
		x, y, has_x, has_y = hub_next_xy(sd.File_path(), int64(sd.Next_file_position))
	}
	if len(gcode_pos) >= 3 {
		if !has_x {
			x = gcode_pos[0]
		}
		if !has_y {
			y = gcode_pos[1]
		}
		self.run("G90\nG1 X%.3f Y%.3f F12000\nG1 Z%.3f F600", x, y, gcode_pos[2])
	}
	self.toolhead().Wait_moves()
}
