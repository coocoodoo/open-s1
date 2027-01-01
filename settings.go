package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// OpenS1Settings stores the user's choices on /userdata/opens1/settings.json
type OpenS1Settings struct {
	AdaptiveMeshEnabled  bool    `json:"adaptive_mesh_enabled"`
	PrintAutoLevel       bool    `json:"print_auto_level"`    // engine levels the full bed before each print
	PrintFlowCal         bool    `json:"print_flow_cal"`      // engine calibrates pressure advance before each print
	PrintVibrationCal    bool    `json:"print_vibration_cal"` // engine measures resonance before each print
	AutoCalibrate        bool    `json:"auto_calibrate"`      // do what is needed before each print
	AutoLevel            bool    `json:"auto_level"`          // parts of it that may run
	AutoFlow             bool    `json:"auto_flow"`
	AutoVibration        bool    `json:"auto_vibration"`
	CleanNozzle          bool    `json:"clean_nozzle"`      // wipe and press the nozzle clean before measuring the bed
	QuickBedCheck        bool    `json:"quick_bed_check"`   // touch only the points around the part when the saved bed map still fits
	AreaLeveling         bool    `json:"area_leveling"`     // measure the bed only under the part, not all of it
	IdleHeatMinutes      int     `json:"idle_heat_minutes"` // heaters left on without a job are switched off after this long; 0 = never
	FirstLayerTrim       float64 `json:"first_layer_trim"`  // mm added to the Z offset of every print
	MeshGridSize         int     `json:"mesh_grid_size"`    // 5, 6, 7, 8, or 9 (NxN)
	SpeedMode            string  `json:"speed_mode"`        // silent, standard, sport, ludicrous
	UTCOffsetMin         int     `json:"utc_offset_min"`    // the user's time zone, sent by the web page
	UTCOffsetKnown       bool    `json:"utc_offset_known"`
	AceAutoRefill        bool    `json:"ace_auto_refill"`       // auto-switch to same color/material slot
	AceFlushMultiplier   float64 `json:"ace_flush_multiplier"`  // 0.3..2.0 (stock 1.5 wastes filament!)
	AceClogDetect        bool    `json:"ace_clog_detect"`       // optical filament encoder check
	FinishTune           bool    `json:"finish_tune"`           // a tune on the motors after a print that ended well
	FinishTuneName       string  `json:"finish_tune_name"`      // which one, see finishTunes
	TightenSpool         bool    `json:"tighten_spool"`         // unload in short pieces, so that no loose turns form on the spool
	TimelapseEnabled     bool    `json:"timelapse_enabled"`     // capture frames per layer
	TimelapseMode        string  `json:"timelapse_mode"`        // smooth or park
	TimelapseFPS         int     `json:"timelapse_fps"`         // playback FPS (15..30)
	SpaghettiEnabled     bool    `json:"spaghetti_enabled"`     // 100% local CV anomaly monitor
	SpaghettiSensitivity int     `json:"spaghetti_sensitivity"` // 1..100 (default 60)
	SpaghettiAutoPause   bool    `json:"spaghetti_auto_pause"`  // auto PAUSE on sustained anomaly
	UpdateMode           string  `json:"update_mode"`           // off, tell or auto, see updates.go
	FirstLayerCheck      bool    `json:"first_layer_check"`     // stop before layer 2 and look with the camera, see layer_check.go
	FailureAI            string  `json:"failure_ai"`            // address of a server that looks for failures, see failure_ai.go
	LightOnPrint         bool    `json:"light_on_print"`        // the light goes on when a print is prepared, see auto_extras.go
	LightOffMinutes      int     `json:"light_off_minutes"`     // and off this long after it; 0 = never
	AirFilter            string  `json:"air_filter"`            // off, after or during prints with filaments that smell
	ScreenMinutes        int     `json:"screen_minutes"`        // the touchscreen rests after this long without a touch; 0 = never, see screen_rest.go
	ScreenRest           string  `json:"screen_rest"`           // what it does then: dim or off
	ScreenBright         int     `json:"screen_bright"`         // percent
}

type SettingsStore struct {
	mu     sync.RWMutex
	saveMu sync.Mutex // one save at a time, each with the newest settings
	saver  saver
	path   string
	data   OpenS1Settings
}

func defaultSettings() OpenS1Settings {
	return OpenS1Settings{
		AutoCalibrate:        true,
		AutoLevel:            true,
		AutoFlow:             true,
		AutoVibration:        true,
		CleanNozzle:          true,
		QuickBedCheck:        true,
		AreaLeveling:         true,
		IdleHeatMinutes:      60,
		AdaptiveMeshEnabled:  false,
		MeshGridSize:         5,
		SpeedMode:            "standard",
		AceAutoRefill:        true,
		AceFlushMultiplier:   1.0,
		AceClogDetect:        true,
		TightenSpool:         true,
		FinishTuneName:       "ode",
		TimelapseEnabled:     false,
		TimelapseMode:        "smooth",
		TimelapseFPS:         24,
		SpaghettiEnabled:     false,
		SpaghettiSensitivity: 60,
		SpaghettiAutoPause:   false,
		UpdateMode:           updatesOff,
		AirFilter:            filterOff,
		ScreenMinutes:        10,
		ScreenRest:           screenDim,
		ScreenBright:         100,
	}
}

// repair replaces what makes no sense in settings that come from a file.
func (c *OpenS1Settings) repair() {
	if c.MeshGridSize < 5 || c.MeshGridSize > 9 {
		c.MeshGridSize = 5
	}
	if c.SpeedMode == "" {
		c.SpeedMode = "standard"
	}
	if c.AceFlushMultiplier <= 0 {
		c.AceFlushMultiplier = 1.0
	}
	if _, ok := tuneByKey(c.FinishTuneName); !ok {
		c.FinishTuneName = "ode"
	}
	if c.TimelapseMode == "" {
		c.TimelapseMode = "smooth"
	}
	if c.TimelapseFPS <= 0 {
		c.TimelapseFPS = 24
	}
	if c.SpaghettiSensitivity <= 0 {
		c.SpaghettiSensitivity = 60
	}
	c.FirstLayerTrim = clampF(c.FirstLayerTrim, -maxZTrim, maxZTrim)
	c.UpdateMode = updateMode(c.UpdateMode)
	c.repairExtras()
	if server, err := notifyServer(c.FailureAI); err != nil || server != c.FailureAI {
		c.FailureAI = ""
	}
}

func (c *OpenS1Settings) repairExtras() {
	c.AirFilter = filterMode(c.AirFilter)
	c.LightOffMinutes = min(max(c.LightOffMinutes, 0), 240)
	c.ScreenMinutes = min(max(c.ScreenMinutes, 0), 240)
	if c.ScreenRest != screenOff {
		c.ScreenRest = screenDim
	}
	if c.ScreenBright <= 0 {
		c.ScreenBright = 100
	}
	c.ScreenBright = min(max(c.ScreenBright, screenLeast), 100)
}

func NewSettingsStore(otaDir string) *SettingsStore {
	st := &SettingsStore{
		path: filepath.Join(otaDir, "settings.json"),
		data: defaultSettings(),
	}
	{
		loaded := defaultSettings() // settings that are new in this version keep their default
		if loadSaved(st.path, &loaded) {
			loaded.repair()
			st.data = loaded
		}
	}
	return st
}

func (s *SettingsStore) Get() OpenS1Settings {
	if s == nil {
		return defaultSettings()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data
}

func (s *SettingsStore) Update(fn func(*OpenS1Settings)) OpenS1Settings {
	if s == nil {
		d := defaultSettings()
		fn(&d)
		return d
	}
	s.mu.Lock()
	fn(&s.data)
	// Clamp ranges cleanly
	if s.data.MeshGridSize < 5 {
		s.data.MeshGridSize = 5
	}
	if s.data.MeshGridSize > 9 {
		s.data.MeshGridSize = 9
	}
	if s.data.AceFlushMultiplier < 0.2 {
		s.data.AceFlushMultiplier = 0.2
	}
	if s.data.AceFlushMultiplier > 2.5 {
		s.data.AceFlushMultiplier = 2.5
	}
	if s.data.TimelapseFPS < 5 {
		s.data.TimelapseFPS = 5
	}
	if s.data.TimelapseFPS > 60 {
		s.data.TimelapseFPS = 60
	}
	if s.data.SpaghettiSensitivity < 10 {
		s.data.SpaghettiSensitivity = 10
	}
	if s.data.SpaghettiSensitivity > 100 {
		s.data.SpaghettiSensitivity = 100
	}
	s.data.repairExtras()
	out := s.data
	s.mu.Unlock()

	// Two changes at almost the same time: whichever saves last must save the newer settings.
	s.saver.save(func() {
		s.saveMu.Lock()
		defer s.saveMu.Unlock()
		s.mu.RLock()
		newest := s.data
		s.mu.RUnlock()
		_ = os.MkdirAll(filepath.Dir(s.path), 0755)
		if b, err := json.MarshalIndent(newest, "", "  "); err == nil {
			_ = writeFileAtomic(s.path, b) // a power cut must not leave half a file: that would reset everything
		}
	})
	return out
}
