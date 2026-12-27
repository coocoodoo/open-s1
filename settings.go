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
	FirstLayerTrim       float64 `json:"first_layer_trim"`    // mm added to the Z offset of every print
	MeshGridSize         int     `json:"mesh_grid_size"`      // 5, 6, 7, 8, or 9 (NxN)
	SpeedMode            string  `json:"speed_mode"`          // silent, standard, sport, ludicrous
	UTCOffsetMin         int     `json:"utc_offset_min"`      // the user's time zone, sent by the web page
	UTCOffsetKnown       bool    `json:"utc_offset_known"`
	AceAutoRefill        bool    `json:"ace_auto_refill"`       // auto-switch to same color/material slot
	AceFlushMultiplier   float64 `json:"ace_flush_multiplier"`  // 0.3..2.0 (stock 1.5 wastes filament!)
	AceClogDetect        bool    `json:"ace_clog_detect"`       // optical filament encoder check
	TimelapseEnabled     bool    `json:"timelapse_enabled"`     // capture frames per layer
	TimelapseMode        string  `json:"timelapse_mode"`        // smooth or park
	TimelapseFPS         int     `json:"timelapse_fps"`         // playback FPS (15..30)
	SpaghettiEnabled     bool    `json:"spaghetti_enabled"`     // 100% local CV anomaly monitor
	SpaghettiSensitivity int     `json:"spaghetti_sensitivity"` // 1..100 (default 60)
	SpaghettiAutoPause   bool    `json:"spaghetti_auto_pause"`  // auto PAUSE on sustained anomaly
}

type SettingsStore struct {
	mu   sync.RWMutex
	path string
	data OpenS1Settings
}

func defaultSettings() OpenS1Settings {
	return OpenS1Settings{
		AdaptiveMeshEnabled:  false,
		MeshGridSize:         5,
		SpeedMode:            "standard",
		AceAutoRefill:        true,
		AceFlushMultiplier:   1.0,
		AceClogDetect:        true,
		TimelapseEnabled:     false,
		TimelapseMode:        "smooth",
		TimelapseFPS:         24,
		SpaghettiEnabled:     false,
		SpaghettiSensitivity: 60,
		SpaghettiAutoPause:   false,
	}
}

func NewSettingsStore(otaDir string) *SettingsStore {
	st := &SettingsStore{
		path: filepath.Join(otaDir, "settings.json"),
		data: defaultSettings(),
	}
	if b, err := os.ReadFile(st.path); err == nil {
		var loaded OpenS1Settings
		if json.Unmarshal(b, &loaded) == nil {
			if loaded.MeshGridSize < 5 || loaded.MeshGridSize > 9 {
				loaded.MeshGridSize = 5
			}
			if loaded.SpeedMode == "" {
				loaded.SpeedMode = "standard"
			}
			if loaded.AceFlushMultiplier <= 0 {
				loaded.AceFlushMultiplier = 1.0
			}
			if loaded.TimelapseMode == "" {
				loaded.TimelapseMode = "smooth"
			}
			if loaded.TimelapseFPS <= 0 {
				loaded.TimelapseFPS = 24
			}
			if loaded.SpaghettiSensitivity <= 0 {
				loaded.SpaghettiSensitivity = 60
			}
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
	out := s.data
	s.mu.Unlock()

	_ = os.MkdirAll(filepath.Dir(s.path), 0755)
	if b, err := json.MarshalIndent(out, "", "  "); err == nil {
		_ = writeFileAtomic(s.path, b) // a power cut must not leave half a file: that would reset everything
	}
	return out
}
