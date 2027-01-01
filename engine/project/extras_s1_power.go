package project

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"k3c/common/constants"
	"k3c/common/logger"
	"k3c/common/utils/object"
)

// Going on with a print after a power cut.
//
// While a print runs, its place is written down every other second: how far
// the file is through, where the nozzle was in the file's own coordinates,
// the height the bed really stands at, temperatures, fans, limits.  Lines of
// the file are read seconds before the motors get to them, so a place only
// goes on record once its last move is finished.  After a cut the print then
// repeats a moment of work; it never leaves a gap.
//
// The motors lose their places in a power cut.  X and Y are homed again.  Z
// cannot be, with the part on the plate: the record says how high the bed
// stands.  Its screws hold it there, and a motor that gets its power back
// moves it by no more than 0.03 mm.
//
// Going on is made of what a pause is made of (extras_s1_watch.go): the
// program puts itself into the state of a print that was paused and stands
// over the waste chute, and then resumes it.

const (
	power_version      = 1
	power_look_time    = 0.25 // s between looks
	power_place_time   = 1.0  // s between two places taken
	power_write_time   = 1.9  // s between two writes
	power_new_height   = 0.05 // mm; a new layer is written down at once
	power_free_temp    = 170. // the nozzle sits in the part; from here on plastic lets go
	power_free_below   = 40.  // degrees under the print's temperature that are enough for it
	power_lift         = 5.0  // mm above the highest point of the print
	power_ace_patience = 25.0 // s to wait for the ACE to answer
)

// power_job is what stays the same while the job runs, or changes rarely.
type power_job struct {
	Version  int                      `json:"version"`
	Id       int64                    `json:"id"`
	Path     string                   `json:"path"`
	Name     string                   `json:"name"`
	Size     int64                    `json:"size"`
	Changed  int64                    `json:"changed"`
	Mesh     map[string]interface{}   `json:"mesh,omitempty"`
	Points   [][]float64              `json:"points,omitempty"`
	Profile  string                   `json:"profile,omitempty"`
	Objects  []map[string]interface{} `json:"objects,omitempty"`
	Excluded []string                 `json:"excluded,omitempty"`
}

// power_place is one place in the job.
type power_place struct {
	Id       int64              `json:"id"`
	Position int                `json:"position"` // bytes into the file
	State    *Saved_states      `json:"state"`
	Z        float64            `json:"z"`   // where the bed stands
	Top      float64            `json:"top"` // the highest it has printed at
	Nozzle   float64            `json:"nozzle"`
	Bed      float64            `json:"bed"`
	Fan      float64            `json:"fan"`
	Fans     map[string]float64 `json:"fans,omitempty"`
	Advance  float64            `json:"advance"`
	Smooth   float64            `json:"smooth"`
	Limits   [4]float64         `json:"limits"` // velocity, accel, accel to decel, square corner velocity
	Total    float64            `json:"total"`  // s
	Paused   float64            `json:"paused"`
	Init     float64            `json:"init"`
	Used     float64            `json:"used"` // mm of filament
	Layers   int                `json:"layers"`
	Layer    int                `json:"layer"`
	Object   string             `json:"object,omitempty"`
	Ace      bool               `json:"ace"`
	Slot     int                `json:"slot"`
	Mapping  map[int]int        `json:"mapping,omitempty"`

	print_time float64 // when its last move ends; NaN: not known yet
}

type s1_power struct {
	id        int64
	job       string // as written
	last      []float64
	taken_at  float64
	taken_z   float64
	top       float64
	waiting   []*power_place
	written   *power_place
	wrote_at  float64
	disk      chan func()
	resuming  bool
	keep      bool // the job ends, its record stays
	fan_names []string
}

func power_path() string {
	if p := os.Getenv("S1_RESUME_FILE"); p != "" {
		return p
	}
	return filepath.Join(filepath.Dir(last_z_path()), "open_s1_resume.json")
}

func power_job_path() string { return strings.TrimSuffix(power_path(), ".json") + "_job.json" }

// power_store replaces a file in one step.
func power_store(path string, v interface{}) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".new"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// power_load reads the record; nil when there is none that can be used.
func power_load() (*power_job, *power_place) {
	job, place := &power_job{}, &power_place{}
	for path, v := range map[string]interface{}{power_job_path(): job, power_path(): place} {
		raw, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(raw, v) != nil {
			return nil, nil
		}
	}
	if job.Version != power_version || job.Id != place.Id || place.State == nil || place.Position <= 0 ||
		len(place.State.Last_position) < 4 || len(place.State.Base_position) < 4 || len(place.State.Homing_position) < 4 {
		return nil, nil
	}
	return job, place
}

func power_drop() {
	os.Remove(power_path())
	os.Remove(power_job_path())
}

// ---- while a print runs ----------------------------------------------------

func (self *S1Print) power_ready([]interface{}) error {
	if self.printer.Get_start_args()["debugoutput"] != nil {
		return nil
	}
	p := &self.power
	p.disk = make(chan func(), 8)
	go func() {
		for do := range p.disk {
			do()
		}
	}()
	if sd, _ := self.printer.Lookup_object("virtual_sdcard", nil).(*VirtualSD); sd != nil {
		sd.After_line = self.power_line
	}
	for _, name := range []string{"box_fan", "air_filter_fan"} {
		if fan, _ := self.printer.Lookup_object("fan_generic "+name, nil).(*PrinterFanGeneric); fan != nil {
			p.fan_names = append(p.fan_names, name)
		}
	}
	reactor := self.printer.Get_reactor()
	reactor.Register_timer(self.power_look, constants.NOW)
	return nil
}

func (self *S1Print) power_new_job([]interface{}) error {
	p := &self.power
	p.id, p.job, p.last, p.waiting, p.written = time.Now().UnixNano(), "", nil, nil, nil
	p.taken_at, p.taken_z, p.top, p.wrote_at, p.keep = 0, math.NaN(), 0, 0, false
	self.power_disk(power_drop)
	return nil
}

func (self *S1Print) power_job_over([]interface{}) error {
	p := &self.power
	keep := p.keep
	p.id, p.job, p.last, p.waiting, p.written, p.keep = 0, "", nil, nil, nil, false
	if !keep {
		self.power_disk(power_drop)
	}
	return nil
}

func (self *S1Print) power_disk(do func()) {
	if self.power.disk == nil {
		do()
		return
	}
	self.power.disk <- do
}

// power_line runs after every line of the print file, so it is short.  A
// place is a good one in the middle of printing: not in a hop, and with the
// filament pushed forward.
func (self *S1Print) power_line() {
	p := &self.power
	if p.id == 0 || self.gcode_move == nil {
		return
	}
	pos := self.gcode_move.last_position
	if len(pos) < 4 {
		return
	}
	was := p.last
	if was == nil {
		p.last = append([]float64{}, pos...)
		return
	}
	dx, dy, dz, de := pos[0]-was[0], pos[1]-was[1], pos[2]-was[2], pos[3]-was[3]
	copy(was, pos)
	if de <= 0 || dx == 0 && dy == 0 || math.Abs(dz) > power_new_height {
		return
	}
	p.top = math.Max(p.top, pos[2])
	now := self.printer.Get_reactor().Monotonic()
	since := now - p.taken_at
	if since < power_place_time && !(since > 0.2 && !(math.Abs(pos[2]-p.taken_z) < power_new_height)) {
		return
	}
	sd := self.printer.Lookup_object("virtual_sdcard", object.Sentinel{}).(*VirtualSD)
	place := self.power_take(sd.File_position, self.gcode_move.save_state())
	p.taken_at, p.taken_z = now, pos[2]
	place.print_time = math.NaN()
	MustLookupToolhead(self.printer).Register_lookahead_callback(func(print_time float64) { place.print_time = print_time })
	p.waiting = append(p.waiting, place)
}

func (self *S1Print) power_take(position int, state *Saved_states) *power_place {
	p := &self.power
	eventtime := self.printer.Get_reactor().Monotonic()
	toolhead := MustLookupToolhead(self.printer)
	place := &power_place{Id: p.id, Position: position, State: state, Z: toolhead.Commanded_pos[2], Top: p.top, Slot: -1,
		Limits: [4]float64{toolhead.Max_velocity, toolhead.Max_accel, toolhead.Requested_accel_to_decel, toolhead.Square_corner_velocity}}
	heaters := self.printer.Lookup_object("heaters", object.Sentinel{}).(*PrinterHeaters)
	_, place.Nozzle = heaters.Lookup_heater("extruder").Get_temp(eventtime)
	_, place.Bed = heaters.Lookup_heater("heater_bed").Get_temp(eventtime)
	if fan, _ := self.printer.Lookup_object("fan", nil).(*PrinterFan); fan != nil {
		place.Fan = fan.Get_status(eventtime)["speed"]
	}
	for _, name := range p.fan_names {
		if fan, _ := self.printer.Lookup_object("fan_generic "+name, nil).(*PrinterFanGeneric); fan != nil {
			if place.Fans == nil {
				place.Fans = map[string]float64{}
			}
			place.Fans[name] = hub_num(fan.Get_status(eventtime)["speed"])
		}
	}
	if extruder, _ := toolhead.Get_extruder().(*PrinterExtruder); extruder != nil && extruder.Extruder_stepper != nil {
		status := extruder.Extruder_stepper.Get_status(eventtime)
		place.Advance, place.Smooth = status["pressure_advance"], status["smooth_time"]
	}
	if stats, _ := self.printer.Lookup_object("print_stats", nil).(*PrintStats); stats != nil {
		if stats.print_start_time != 0 {
			place.Total = eventtime - stats.print_start_time
		}
		place.Paused, place.Init, place.Used = stats.prev_pause_duration, stats.init_duration, stats.filament_used
	}
	if sd, _ := self.printer.Lookup_object("virtual_sdcard", nil).(*VirtualSD); sd != nil {
		place.Layers, place.Layer = sd.layerCount, sd.currLayer
	}
	if objects, _ := self.printer.Lookup_object("exclude_object", nil).(*ExcludeObject); objects != nil {
		place.Object = objects.current_object
	}
	if hub, _ := self.printer.Lookup_object("filament_hub", nil).(*S1Hub); hub != nil && hub.print_with_ace {
		place.Ace, place.Slot = true, hub.cur_slot
		if hub.pending_slot >= 0 {
			place.Slot = hub.pending_slot
		}
		if len(hub.mapping) > 0 {
			place.Mapping = map[int]int{}
			for tool, slot := range hub.mapping {
				place.Mapping[tool] = slot
			}
		}
	}
	return place
}

// power_look writes down the newest place whose moves are finished, and
// where the bed stands when it stands somewhere else: in a pause, or in a
// change of filament.
func (self *S1Print) power_look(eventtime float64) float64 {
	next := eventtime + power_look_time
	defer func() {
		if err := recover(); err != nil {
			if err == "exit" {
				panic(err)
			}
			logger.Errorf("power loss record: %v", err)
		}
	}()
	p := &self.power
	if p.id == 0 || p.resuming {
		return next
	}
	toolhead := MustLookupToolhead(self.printer)
	print_time, est, empty := toolhead.Check_busy(eventtime)
	var place *power_place
	for len(p.waiting) > 0 && p.waiting[0].print_time <= est { // NaN is not
		place = p.waiting[0]
		p.waiting = p.waiting[1:]
	}
	if place == nil {
		z := toolhead.Commanded_pos[2]
		if p.written != nil && empty && print_time <= est && math.Abs(p.written.Z-z) > 0.001 {
			c := *p.written
			c.Z = z
			self.power_write(&c, eventtime)
		}
		return next
	}
	if p.written != nil && eventtime-p.wrote_at < power_write_time && math.Abs(place.Z-p.written.Z) < power_new_height {
		return next
	}
	self.power_write(place, eventtime)
	return next
}

func (self *S1Print) power_write(place *power_place, eventtime float64) {
	p := &self.power
	if len(p.disk) > 2 { // the storage is slow: the next one will do
		return
	}
	var job *power_job
	if j := self.power_job(); j != nil {
		if raw, err := json.Marshal(j); err == nil && string(raw) != p.job {
			p.job, job = string(raw), j
		}
	}
	p.written, p.wrote_at = place, eventtime
	self.power_disk(func() {
		if job != nil {
			if err := power_store(power_job_path(), job); err != nil {
				logger.Warnf("power loss record: %v", err)
				return
			}
		}
		if err := power_store(power_path(), place); err != nil {
			logger.Warnf("power loss record: %v", err)
		}
	})
}

func (self *S1Print) power_job() *power_job {
	sd, _ := self.printer.Lookup_object("virtual_sdcard", nil).(*VirtualSD)
	stats, _ := self.printer.Lookup_object("print_stats", nil).(*PrintStats)
	if sd == nil || stats == nil || sd.Current_file == nil {
		return nil
	}
	job := &power_job{Version: power_version, Id: self.power.id, Path: sd.File_path(), Name: stats.filename, Size: sd.File_size}
	if info, err := sd.Current_file.Stat(); err == nil {
		job.Changed = info.ModTime().Unix()
	}
	if bed_mesh, _ := self.printer.Lookup_object("bed_mesh", nil).(*BedMesh); bed_mesh != nil && bed_mesh.Get_mesh() != nil {
		job.Mesh, job.Points, job.Profile = bed_mesh.Get_mesh().Mesh_params, bed_mesh.Get_mesh().Probed_matrix, bed_mesh.Pmgr.Current_profile
	}
	if objects, _ := self.printer.Lookup_object("exclude_object", nil).(*ExcludeObject); objects != nil {
		job.Objects, job.Excluded = objects.objects, objects.excluded_objects
	}
	return job
}

// power_paused writes down the exact place of a pause.
func (self *S1Print) power_paused([]interface{}) error {
	p := &self.power
	sd, _ := self.printer.Lookup_object("virtual_sdcard", nil).(*VirtualSD)
	if p.id == 0 || p.written == nil || sd == nil || self.gcode_move == nil {
		return nil
	}
	state := self.gcode_move.Saved_states["PAUSE_STATE"]
	if state == nil {
		return nil
	}
	position := sd.File_position
	if sd.Cmd_from_sd {
		position = sd.Next_file_position
	}
	place := self.power_take(position, state)
	if hub, _ := self.printer.Lookup_object("filament_hub", nil).(*S1Hub); hub != nil && hub.parked() {
		// over the chute already: the way back is the hub's
		back := *state
		back.Last_position = append([]float64{}, state.Last_position...)
		for i, v := range []float64{hub.watch.back.x, hub.watch.back.y, hub.watch.back.z} {
			back.Last_position[i] = v + state.Base_position[i]
		}
		place.State = &back
	}
	if place.Nozzle <= 0 {
		place.Nozzle = p.written.Nozzle
	}
	p.waiting = nil
	self.power_write(place, self.printer.Get_reactor().Monotonic())
	return nil
}

// ---- after the cut -----------------------------------------------------------

// power_offer is the answer to "is there a print to go on with?".
func (self *S1Print) power_offer() map[string]interface{} {
	none := map[string]interface{}{"hasResume": 0}
	if self.power.id != 0 || self.power.resuming {
		return none
	}
	job, place := power_load()
	if job == nil {
		return none
	}
	info, err := os.Stat(job.Path)
	if err != nil || info.Size() != job.Size {
		return none
	}
	return map[string]interface{}{"hasResume": 1, "gcodePath": job.Path, "progress": float64(place.Position) / float64(job.Size),
		"printTime": math.Max(0, math.Round(place.Total-place.Paused-place.Init)), "total_layer": place.Layers, "current_layer": place.Layer,
		"nozzle": place.Nozzle, "bed": place.Bed, "z": place.Z}
}

func power_int(v interface{}) int { return int(math.Round(hub_num(v))) }

// power_mesh builds the map of the bed again.  JSON knows no whole numbers.
func power_mesh(params map[string]interface{}, points [][]float64) (mesh *ZMesh, err error) {
	defer func() {
		if r := recover(); r != nil {
			mesh, err = nil, fmt.Errorf("the bed map on record cannot be used: %v", r)
		}
	}()
	p := map[string]interface{}{}
	for name, v := range params {
		p[name] = v
	}
	for _, name := range []string{"x_count", "y_count", "mesh_x_pps", "mesh_y_pps"} {
		p[name] = power_int(p[name])
	}
	mesh = NewZMesh(p)
	mesh.Build_mesh(points)
	return mesh, nil
}

func (self *S1Print) Cmd_SDCARD_RESUME_PRINT(argv interface{}) error {
	if s1_number(argv.(*GCodeCommand).Get_commandline(), "enable", 0) == 0 {
		if self.power.id == 0 {
			self.power_disk(power_drop)
		}
		return nil
	}
	self.power_go_on()
	return nil
}

// power_go_on:
//
//  1. warm the bed, then the nozzle until the plastic it sits in lets go
//  2. take the height from the record, lift, home X and Y
//  3. heat up over the waste chute, put everything back as it was
//  4. resume, as after a pause: load or push filament, wipe, back to the part
func (self *S1Print) power_go_on() {
	hub, _ := self.printer.Lookup_object("filament_hub", nil).(*S1Hub)
	sd, _ := self.printer.Lookup_object("virtual_sdcard", nil).(*VirtualSD)
	stats, _ := self.printer.Lookup_object("print_stats", nil).(*PrintStats)
	pr, _ := self.printer.Lookup_object("pause_resume", nil).(*PauseResume)
	if hub == nil || sd == nil || stats == nil || pr == nil || self.gcode_move == nil {
		panic("this printer's config has no filament hub, print file reader or pause: the print cannot be continued")
	}
	if self.power.id != 0 || hub.printing() {
		panic("a print is running")
	}
	job, place := power_load()
	if job == nil {
		panic("There is no interrupted print to continue")
	}
	info, err := os.Stat(job.Path)
	if err != nil {
		panic("The print cannot be continued: its file is gone")
	}
	if info.Size() != job.Size || job.Changed != 0 && info.ModTime().Unix() != job.Changed {
		panic("The print cannot be continued: its file has changed")
	}
	hub.need("TO_THROW_POSITION", "WIPE_ENTER", "WIPE_NOZZLE1", "WIPE_STOP", "WIPE_EXIT")
	reactor := self.printer.Get_reactor()
	if place.Ace {
		for end := reactor.Monotonic() + power_ace_patience; !hub.has_slots(place.Slot, place.Mapping); {
			if reactor.Monotonic() > end {
				panic("The print cannot be continued: the ACE does not answer")
			}
			reactor.Pause(reactor.Monotonic() + 0.5)
		}
	}
	var mesh *ZMesh
	if job.Mesh != nil {
		if mesh, err = power_mesh(job.Mesh, job.Points); err != nil {
			panic(err.Error())
		}
	}

	p := &self.power
	p.resuming, self.cancelled = true, false
	finished := false
	defer func() {
		p.resuming, self.stage = false, ""
		if finished || self.cancelled {
			return // a cancel tidies up by itself, and drops the record
		}
		// It did not work out.  The record stays for another try, and
		// nothing may look like a print that only has to be resumed.
		p.keep = true
		self.power_job_over(nil)
		hub.watch.back = nil
		hub.print_with_ace = false
		pr.Is_paused, pr.Sd_paused, pr.Pause_command_sent = false, false, false
		sd.Reset_file()
		self.handle_job_stopped(nil)
	}()

	// From here on the job is there again, as a paused one, so that it is
	// on the screens and can be stopped.
	if err := sd.Load_file(nil, job.Path, true); err != nil {
		panic(err.Error())
	}
	now := reactor.Monotonic()
	stats.filename = job.Name
	stats.print_start_time, stats.last_pause_time = now-math.Max(place.Total, 0.001), now
	stats.prev_pause_duration, stats.init_duration, stats.filament_used = place.Paused, place.Init, place.Used
	stats.state = "paused"
	sd.layerCount, sd.currLayer = place.Layers, place.Layer
	sd.File_position, sd.Next_file_position, sd.job_fresh = place.Position, place.Position, false
	pr.Is_paused, pr.Sd_paused, pr.Pause_command_sent = true, true, true
	p.id, p.job, p.last, p.waiting, p.top, p.taken_z = job.Id, "", nil, nil, place.Top, math.NaN()
	p.written, p.wrote_at = place, now

	toolhead := MustLookupToolhead(self.printer)
	self.say("continuing the print that lost power, at %.1f mm", place.Z)
	if place.Bed > 0 {
		self.run("M140 S%.0f", place.Bed)
		if !self.wait("heater_bed", place.Bed, s1_wait_reach) {
			return
		}
	}
	free := math.Min(place.Nozzle, math.Max(power_free_temp, place.Nozzle-power_free_below))
	self.run("M104 S%.0f", free)
	if !self.wait("extruder", free, s1_wait_reach) {
		return
	}
	homed, _ := toolhead.Get_status(reactor.Monotonic())["homed_axes"].(string)
	if !strings.Contains(homed, "z") {
		pos := toolhead.Get_position()
		pos[2] = place.Z
		toolhead.Set_position(pos, []int{2})
	}
	z := math.Min(math.Max(toolhead.Get_position()[2], place.Top)+power_lift, self.z_max-0.5)
	if z > toolhead.Get_position()[2] {
		toolhead.Manual_move([]interface{}{nil, nil, z}, 8.)
	}
	self.run("G28 X Y")
	if self.cancelled {
		return
	}
	self.run("G90\nTO_THROW_POSITION")
	self.run("M104 S%.0f", place.Nozzle)
	if !self.wait("extruder", place.Nozzle, s1_wait_settle) {
		return
	}

	// everything as it was
	if bed_mesh, _ := self.printer.Lookup_object("bed_mesh", nil).(*BedMesh); bed_mesh != nil && mesh != nil {
		bed_mesh.Pmgr.Current_profile = job.Profile
		bed_mesh.Set_mesh(mesh)
	}
	if objects, _ := self.printer.Lookup_object("exclude_object", nil).(*ExcludeObject); objects != nil {
		objects._reset_state()
		for _, definition := range job.Objects {
			if _, ok := definition["name"].(string); ok {
				objects._add_object_definition(definition)
			}
		}
		for _, name := range job.Excluded {
			objects._exclude_object(name)
		}
		objects.current_object = place.Object
	}
	self.run("SET_PRESSURE_ADVANCE ADVANCE=%.5f SMOOTH_TIME=%.4f", place.Advance, place.Smooth)
	if place.Limits[0] > 0 && place.Limits[1] > 0 {
		self.run("SET_VELOCITY_LIMIT VELOCITY=%.3f ACCEL=%.3f ACCEL_TO_DECEL=%.3f SQUARE_CORNER_VELOCITY=%.3f",
			place.Limits[0], place.Limits[1], place.Limits[2], place.Limits[3])
	}
	for name, speed := range place.Fans {
		self.run("SET_FAN_SPEED FAN=%s SPEED=%.3f", name, speed)
	}
	if self.has("M106") {
		self.run("M106 S%.0f", place.Fan*255)
	}
	hub.stop_print, hub.ending, hub.last_error = false, false, ""
	hub.print_with_ace = place.Ace
	hub.watch_new_job()
	hub.t_index, hub.pending_slot, hub.mapping = -1, -1, nil
	if place.Ace {
		hub.mapping = place.Mapping
		if place.Slot >= 0 && (hub.filament_present != 1 || hub.cur_slot != place.Slot) {
			hub.pending_slot = place.Slot
		}
	}
	state := place.State
	back := &hub_place{x: state.Last_position[0] - state.Base_position[0], y: state.Last_position[1] - state.Base_position[1],
		z: state.Last_position[2] - state.Base_position[2]}
	hub.watch.back = back
	self.gcode_move.Saved_states["PAUSE_STATE"] = state
	if self.cancelled {
		return
	}
	finished = true
	p.resuming = false
	self.run("RESUME")
}
