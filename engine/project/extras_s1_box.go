/*
# The links to the ACE Pros of the Kobra S1: up to four of them.
#
# Copyright (C) 2026  Open S1 contributors
#
# This file may be distributed under the terms of the GNU GPLv3 license.
*/
package project

// Each ACE has a number, 0 to 3, and four slots.  Everywhere in the hub a
// slot is one number: ace * 4 + index, 0 to 15.  Only the requests on the
// wire and those of a front end name the two apart.
//
// The number of an ACE must not change from one day to the next, or a print
// would take the wrong spool.  It goes by where the ACE is plugged in: the
// one with the shorter way to the printer comes first, and the place is
// written down with its number (ams_config.cfg, "ace_places").  An ACE that
// is exchanged for another one keeps the number of the place, and an ACE
// that moved to another socket takes the lowest number that is free.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"

	"k3c/common/constants"
	"k3c/common/logger"
)

const (
	hub_box_slots  = 4
	hub_boxes      = hub_tools / hub_box_slots
	hub_more_time  = 5.0 // s between looks for another ACE while one is there
	hub_places_key = "ace_places"
)

// hub_port is where an ACE may be: the device to open, and its place.
type hub_port struct {
	path  string
	place string
}

// hub_box is one ACE and the link to it.
type hub_box struct {
	hub    *S1Hub
	number int
	port   hub_port

	com         *AceCommun
	fdh         *ReactorFileHandler
	rx          []byte
	next_id     int
	replies     map[int]map[string]interface{}
	poll_id     int
	info_id     int
	poll_misses int
	empty_reads int
	poll_at     float64

	status map[string]interface{}
	info   map[string]interface{}
}

// ---- finding them ----------------------------------------------------------

var hub_usb_place = regexp.MustCompile(`/([0-9]+-[0-9]+(?:\.[0-9]+)*):[0-9.]+(?:/|$)`)

// hub_usb_id reads which device a serial port belongs to and where it is
// plugged in, from the system's folder of serial ports.  The numbers alone
// do not tell an ACE from other things with the same USB chip in them, so
// the names it gives itself are part of the kind.
func hub_usb_id(sys_dir string, tty string) (kind string, place string) {
	device, err := filepath.EvalSymlinks(filepath.Join(sys_dir, tty, "device"))
	if err != nil {
		return
	}
	if m := hub_usb_place.FindStringSubmatch(filepath.ToSlash(device)); m != nil {
		place = m[1]
	}
	read := func(name string) string {
		raw, _ := os.ReadFile(filepath.Join(filepath.Dir(device), name))
		return strings.ToLower(strings.TrimSpace(string(raw)))
	}
	if read("idVendor") == "" {
		return "", place
	}
	return strings.Join([]string{read("idVendor"), read("idProduct"), read("manufacturer"), read("product")}, "|"), place
}

// hub_find_ports lists the ports of all first-generation ACEs, in the order
// they get their numbers.  Two ACEs can have the same name in the folder of
// names, which then shows only one of them: the system's folder knows both.
// "other" is an entry that looks like a second-generation ACE, which this
// program cannot talk to.
func hub_find_ports(fixed []string, dir string, sys_dir string, prefix string) (ports []hub_port, other string) {
	for _, path := range fixed {
		if path != "" {
			ports = append(ports, hub_port{path, path})
		}
	}
	if len(ports) > 0 {
		return ports, ""
	}
	seen := map[string]bool{}
	add := func(path string, name string) {
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			real = path
		}
		tty := filepath.Base(real)
		if seen[tty] {
			return
		}
		seen[tty] = true
		place := ""
		if sys_dir != "" {
			_, place = hub_usb_id(sys_dir, tty)
		}
		if place == "" {
			place = name
		}
		ports = append(ports, hub_port{path, place})
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, prefix) || strings.HasPrefix(name, "usb-ANYCUBIC_AMS") {
			add(filepath.Join(dir, name), name)
		} else if strings.Contains(name, "usb-1a86_USB_Single_Serial") || strings.Contains(name, "usb-wch.cn_") {
			other = filepath.Join(dir, name)
		}
	}
	if sys_dir != "" && len(ports) > 0 {
		// others of the same kind as the one that has a name
		kinds := map[string]bool{}
		for tty := range seen {
			if kind, _ := hub_usb_id(sys_dir, tty); kind != "" {
				kinds[kind] = true
			}
		}
		entries, _ = os.ReadDir(sys_dir)
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "ttyACM") {
				continue
			}
			if kind, _ := hub_usb_id(sys_dir, name); kinds[kind] {
				add(filepath.Join("/dev", name), name)
			}
		}
	}
	sort.SliceStable(ports, func(i, j int) bool { return hub_place_less(ports[i].place, ports[j].place) })
	if len(ports) > 0 {
		other = ""
	}
	return ports, other
}

// hub_place_less puts the ACE with the shorter way to the printer first: of
// ACEs that are plugged into one another that is the first in the chain.
func hub_place_less(a string, b string) bool {
	if x, y := strings.Count(a, "."), strings.Count(b, "."); x != y {
		return x < y
	}
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

// hub_number_ports gives each port its number.  known says which place had
// which number before, taken which numbers are in use.  A port without a
// number left is not in the answer.
func hub_number_ports(ports []hub_port, known map[string]int, taken map[int]bool) map[int]hub_port {
	out := map[int]hub_port{}
	var fresh []hub_port
	for _, port := range ports {
		n, ok := known[port.place]
		if _, twice := out[n]; ok && !twice && !taken[n] && n >= 0 && n < hub_boxes {
			out[n] = port
		} else {
			fresh = append(fresh, port)
		}
	}
	for _, port := range fresh {
		for n := 0; n < hub_boxes; n++ {
			if _, used := out[n]; !used && !taken[n] {
				out[n] = port
				break
			}
		}
	}
	return out
}

func (self *S1Hub) places() map[string]int {
	out := map[string]int{}
	saved, _ := self.settings[hub_places_key].(map[string]interface{})
	for place, n := range saved {
		out[place] = int(hub_num(n))
	}
	return out
}

// note_place writes down that a place has a number; what had it before loses it.
func (self *S1Hub) note_place(place string, number int) {
	known := self.places()
	if n, ok := known[place]; ok && n == number {
		return
	}
	saved := map[string]interface{}{place: number}
	for other, n := range known {
		if n != number && other != place {
			saved[other] = n
		}
	}
	self.settings[hub_places_key] = saved
	self.save_settings()
}

// look_for_boxes connects to every ACE that has no link yet.
func (self *S1Hub) look_for_boxes(eventtime float64) {
	taken, open := map[int]bool{}, map[string]bool{}
	for n, box := range self.boxes {
		if box != nil {
			taken[n], open[box.port.place] = true, true
		}
	}
	found, other := hub_find_ports(self.fixed_ports, self.scan_dir, self.sys_dir, self.prefix)
	if other != "" {
		self.once("gen2 "+other, "%s looks like a second-generation ACE, which this program cannot talk to yet", other)
	}
	var ports []hub_port
	for _, port := range found {
		if !open[port.place] {
			ports = append(ports, port)
		}
	}
	for n, port := range hub_number_ports(ports, self.places(), taken) {
		com := NewAceCommunication(port.path, self.baud)
		if err := com.Connect(); err != nil {
			self.once("open "+port.path, "cannot open %s: %v", port.path, err)
			continue
		}
		delete(self.said, "open "+port.path)
		box := &hub_box{hub: self, number: n, port: port, com: com, poll_id: -1, info_id: -1, poll_at: eventtime + 0.2,
			replies: map[int]map[string]interface{}{}}
		self.boxes[n] = box
		box.fdh = self.reactor.Register_fd(com.Fd(), box.on_readable, func(float64) interface{} { return nil })
		box.info_id = box.send("get_info", nil)
		self.note_place(port.place, n)
		logger.Infof("filament hub: ACE %d at %s (%s)", n+1, port.path, port.place)
	}
}

// ---- one link --------------------------------------------------------------

func (self *hub_box) tick(eventtime float64) {
	defer func() {
		if err := recover(); err != nil {
			logger.Errorf("filament hub: %v", err)
			self.drop("")
		}
	}()
	if eventtime < self.poll_at {
		return
	}
	if self.poll_id >= 0 {
		self.poll_misses++
		if self.poll_misses >= hub_request_sends {
			self.drop("the ACE stopped answering")
			return
		}
	}
	self.poll_id = self.send("get_status", nil)
	self.poll_at = eventtime + hub_poll_time
}

func (self *hub_box) connected() bool { return self.com != nil }

func (self *hub_box) drop(why string) {
	if self.com == nil {
		return
	}
	if why != "" {
		logger.Errorf("filament hub: ACE %d: %s, link closed", self.number+1, why)
	}
	if self.fdh != nil {
		self.hub.reactor.Unregister_fd(self.fdh)
		self.fdh = nil
	}
	func() {
		defer func() { recover() }()
		self.com.Disconnect()
	}()
	self.com, self.status, self.info = nil, nil, nil
	if self.hub.boxes[self.number] == self {
		self.hub.boxes[self.number] = nil
	}
	if self.hub.cur_slot >= 0 && self.hub.cur_slot/hub_box_slots == self.number {
		self.hub.feed_assist = false
	}
}

func (self *hub_box) send(method string, params map[string]interface{}) int {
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
		self.drop("write: " + err.Error())
		return -1
	}
	return id
}

func (self *hub_box) on_readable(eventtime float64) interface{} {
	if self.com == nil {
		return nil
	}
	buf := make([]byte, 4096)
	n, err := syscall.Read(self.com.Fd(), buf)
	if err != nil {
		if err != syscall.EAGAIN && err != syscall.EINTR {
			self.drop("read: " + err.Error())
		}
		return nil
	}
	if n <= 0 {
		// readable with nothing to read: the other end is gone
		self.empty_reads++
		if self.empty_reads > 20 {
			self.drop("the port closed")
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
				first := self.status == nil
				self.status = result
				if first {
					self.hub.recall_current(self.number)
				}
			}
		case self.info_id:
			self.info_id = -1
			if result != nil {
				self.info = result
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

// ask sends a request and waits for its answer, as the stock program does:
// one second per try, three tries.  The text is empty when it worked.
func (self *hub_box) ask(method string, params map[string]interface{}) (map[string]interface{}, string) {
	reactor := self.hub.reactor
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
		end := reactor.Monotonic() + hub_request_timeout
		for reactor.Monotonic() < end && self.connected() {
			if msg, ok := self.replies[id]; ok {
				delete(self.replies, id)
				text, _ := msg["msg"].(string)
				if hub_num(msg["code"]) != 0 || text == "FORBIDDEN" {
					return nil, "the ACE refused " + method + ": " + text
				}
				result, _ := msg["result"].(map[string]interface{})
				if result == nil {
					result = map[string]interface{}{}
				}
				if method == "get_status" {
					self.status = result
				}
				return result, ""
			}
			reactor.Pause(reactor.Monotonic() + 0.01)
		}
	}
	return nil, hub_err_response
}

// ---- all of them -----------------------------------------------------------

// tick looks for ACEs and asks those that are there for their status.  It
// never waits: answers come in through on_readable.
func (self *S1Hub) tick(eventtime float64) (next float64) {
	defer func() {
		if err := recover(); err != nil {
			logger.Errorf("filament hub: %v", err)
			next = eventtime + hub_rescan_time
		}
	}()
	if eventtime >= self.scan_at {
		self.look_for_boxes(eventtime)
		// One that is missing, for example because its cable came loose, is wanted back soon.
		self.scan_at = eventtime + hub_rescan_time
		if self.connected() && self.box_count() >= len(self.places()) {
			self.scan_at = eventtime + hub_more_time
		}
	}
	next = self.scan_at
	for _, box := range self.boxes {
		if box == nil {
			continue
		}
		box.tick(eventtime)
		if box.connected() && box.poll_at < next {
			next = box.poll_at
		}
	}
	if next <= eventtime {
		next = eventtime + 0.05
	}
	return next
}

func (self *S1Hub) drop_links() {
	for _, box := range self.boxes {
		if box != nil {
			box.drop("")
		}
	}
}

func (self *S1Hub) box_count() (n int) {
	for _, box := range self.boxes {
		if box != nil && box.connected() {
			n++
		}
	}
	return n
}

// connected says that there is an ACE, ready that one has said what is in it.
func (self *S1Hub) connected() bool { return self.box_count() > 0 }

func (self *S1Hub) has_ace() bool {
	for n := range self.boxes {
		if self.box(n) != nil {
			return true
		}
	}
	return false
}

// box is the ACE with that number, if it is there and has said what is in it.
func (self *S1Hub) box(number int) *hub_box {
	if number < 0 || number >= hub_boxes {
		return nil
	}
	if box := self.boxes[number]; box != nil && box.status != nil {
		return box
	}
	return nil
}

func (self *S1Hub) box_of(slot int) *hub_box {
	if slot < 0 {
		return nil
	}
	return self.box(slot / hub_box_slots)
}

// ace sends a request about one slot to the ACE it is in.
func (self *S1Hub) ace(method string, slot int, params map[string]interface{}) (map[string]interface{}, string) {
	box := self.box_of(slot)
	if box == nil {
		return nil, hub_err_disconnected
	}
	all := map[string]interface{}{"index": slot % hub_box_slots}
	for k, v := range params {
		all[k] = v
	}
	return box.ask(method, all)
}

// slots lists the numbers of all slots there are.
func (self *S1Hub) slots() []int {
	out := []int{}
	for n := range self.boxes {
		if box := self.box(n); box != nil {
			for i := 0; i < box.slot_count(); i++ {
				out = append(out, n*hub_box_slots+i)
			}
		}
	}
	return out
}

func (self *hub_box) slot_count() int {
	slots, _ := self.status["slots"].([]interface{})
	if len(slots) > hub_box_slots {
		return hub_box_slots
	}
	return len(slots)
}

// slot is what the ACE says about one of its slots.
func (self *S1Hub) slot(slot int) map[string]interface{} {
	box := self.box_of(slot)
	if box == nil {
		return nil
	}
	slots, _ := box.status["slots"].([]interface{})
	for i, raw := range slots {
		m, _ := raw.(map[string]interface{})
		if m == nil {
			continue
		}
		at := i
		if v, ok := m["index"]; ok {
			at = int(hub_num(v))
		}
		if at == slot%hub_box_slots {
			return m
		}
	}
	return nil
}

func (self *S1Hub) handle_ready([]interface{}) error {
	if self.printer.Get_start_args()["debugoutput"] != nil {
		return nil
	}
	if obj, ok := self.printer.Lookup_object("filament_tracker", nil).(*FilamentTracker); ok {
		self.tracker = obj
	}
	self.timer = self.reactor.Register_timer(self.tick, constants.NOW)
	self.watch_ready()
	return nil
}

func (self *S1Hub) handle_disconnect([]interface{}) error {
	self.drop_links()
	return nil
}

// wait_ready waits until the ACE of a slot says it has nothing to do; with
// a slot below 0 until all of them do.
func (self *S1Hub) wait_ready(slot int, timeout float64) string {
	if timeout <= 0 {
		timeout = self.action_timeout
	}
	return self.wait_status(slot, timeout, hub_err_ready, func(st map[string]interface{}) bool { return st["status"] == "ready" })
}

// wait_action waits until the ACE has taken up an action, or is already
// done with it.
func (self *S1Hub) wait_action(slot int, action string) string {
	return self.wait_status(slot, self.action_timeout, hub_err_action, func(st map[string]interface{}) bool {
		return st["status"] == "ready" || (st["status"] == "busy" && st["action"] == action)
	})
}

func (self *S1Hub) wait_status(slot int, timeout float64, late string, good func(map[string]interface{}) bool) string {
	var boxes []*hub_box
	if slot >= 0 {
		if boxes = append(boxes, self.box_of(slot)); boxes[0] == nil {
			return hub_err_disconnected
		}
	} else {
		for n := range self.boxes {
			if box := self.box(n); box != nil {
				boxes = append(boxes, box)
			}
		}
		if len(boxes) == 0 {
			return hub_err_disconnected
		}
	}
	end := self.reactor.Monotonic() + timeout
	for _, box := range boxes {
		for {
			st, text := box.ask("get_status", nil)
			if text == hub_err_disconnected {
				if slot >= 0 {
					return text
				}
				break // one that was pulled out holds up nothing that the others do
			}
			if text == "" && good(st) {
				break
			}
			if self.reactor.Monotonic() >= end {
				return late
			}
			if self.stopped() {
				return hub_err_stopped
			}
			self.reactor.Pause(self.reactor.Monotonic() + 0.5)
		}
	}
	return ""
}

// has_slots says that every ACE a print takes filament from is there.
func (self *S1Hub) has_slots(slot int, mapping map[int]int) bool {
	if slot >= 0 && self.box_of(slot) == nil {
		return false
	}
	for _, slot := range mapping {
		if self.box_of(slot) == nil {
			return false
		}
	}
	return self.has_ace()
}
