package main

import (
	"fmt"
	"strings"
)

// Commands that would wreck a job: they home, probe, calibrate, drop the motors or restart
// the engine. Blocked for the whole job, including while it is paused.
var blockedDuringJob = []string{
	"G28", "G9111", "G9112", "G9113", "M84", "M18", "BED_MESH_CALIBRATE", "SHAPER_CALIBRATE",
	"PA_AUTO_CALIBRATE", "PID_CALIBRATE", "LEVIQ", "PROBE_CALIBRATE", "Z_ENDSTOP_CALIBRATE",
	"SAVE_CONFIG", "RESTART", "FIRMWARE_RESTART", "SDCARD_PRINT_FILE",
}

// Moves and filament changes. Fine while paused (that is when spools are swapped), but they
// would drag the nozzle through the part while it is printing.
var blockedWhilePrinting = []string{
	"G0", "G1", "G2", "G3", "WIPE_", "CUT_FILAMENT", "FEED_FILAMENT", "UNWIND_", "EXTRUDE_FILAMENT",
	"CLEAN_PIPE", "TURN_OFF_HEATERS",
}

func unsafeCommand(script string, paused bool) string {
	for _, raw := range strings.Split(script, "\n") {
		word := strings.ToUpper(strings.TrimSpace(raw))
		if i := strings.IndexAny(word, " \t;"); i >= 0 {
			word = word[:i]
		}
		if word == "" {
			continue
		}
		for _, c := range blockedDuringJob {
			if word == c || (c == "LEVIQ" && strings.HasPrefix(word, c)) {
				return word
			}
		}
		if paused {
			continue
		}
		if _, isTool := parseToolCommand(word); isTool {
			return word
		}
		for _, c := range blockedWhilePrinting {
			if word == c || (strings.HasSuffix(c, "_") && strings.HasPrefix(word, c)) {
				return word
			}
		}
	}
	return ""
}

// RunUserGcode runs commands typed or tapped by a person. During a job it refuses the ones
// that would ruin it; the emergency stop, pause, cancel and live tuning always work.
func (s *OpenS1Server) RunUserGcode(script string) error {
	s.klipper.RefreshPrintState()
	if st := s.activePrintState(); st != "" {
		paused := st == "paused"
		if cmd := unsafeCommand(script, paused); cmd != "" {
			if paused {
				return fmt.Errorf("%s is blocked while a print is paused: it would lose the print position", cmd)
			}
			return fmt.Errorf("%s is blocked while printing: pause or cancel the print first", cmd)
		}
	} else if s.prep.snapshot()["active"] == true {
		if cmd := unsafeCommand(script, false); cmd != "" {
			return fmt.Errorf("%s is blocked while a print is being prepared", cmd)
		}
	}
	return s.klipper.RunGcode(script)
}
