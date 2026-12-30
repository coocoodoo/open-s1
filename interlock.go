package main

import (
	"fmt"
	"log"
	"regexp"
	"strings"
)

// Commands that would wreck a job: they home, probe, calibrate, drop the motors or restart
// the engine. Blocked for the whole job, including while it is paused.
var blockedDuringJob = []string{
	"G28", "G9111", "G9112", "G9113", "M84", "M18", "BED_MESH_CALIBRATE", "SHAPER_CALIBRATE",
	"PA_AUTO_CALIBRATE", "PID_CALIBRATE", "LEVIQ", "PROBE", "Z_ENDSTOP_CALIBRATE",
	"SAVE_CONFIG", "RESTART", "FIRMWARE_RESTART", "SDCARD_PRINT_FILE", "TEST_HUB",
	"BED_MESH_CLEAR", "SET_KINEMATIC_POSITION", "FORCE_MOVE",
	// Since 1.1.13: they change the bed map under the print, drop a motor, or move the place
	// in the file that is printed.
	"BED_MESH_PROFILE", "SET_STEPPER_ENABLE", "M26", "SDCARD_RESET_FILE",
}

// reCodeWord is a command of a letter and a number. What follows may come without a space:
// "G1X10" moves like "G1 X10", and before 1.1.12 it went through while printing.
var reCodeWord = regexp.MustCompile(`^[GMT]\d+(\.\d+)?`)

// Moves and filament changes. Fine while paused (that is when spools are swapped), but they
// would drag the nozzle through the part while it is printing.
var blockedWhilePrinting = []string{
	"G0", "G1", "G2", "G3", "WIPE_", "CUT_FILAMENT", "FEED_FILAMENT", "UNWIND_", "EXTRUDE_FILAMENT",
	"CLEAN_PIPE", "TURN_OFF_HEATERS",
	// Since 1.1.13: the way to the chute leads through the part, and a print that is told to
	// count its moves or its filament differently goes anywhere.
	"TO_THROW_POSITION", "G91", "G92", "M82", "M83",
}

func unsafeCommand(script string, paused bool) string {
	for _, raw := range strings.Split(script, "\n") {
		word := strings.ToUpper(strings.TrimSpace(raw))
		if i := strings.IndexAny(word, " \t;"); i >= 0 {
			word = word[:i]
		}
		if code := reCodeWord.FindString(word); code != "" {
			word = code
		}
		if word == "" {
			continue
		}
		for _, c := range blockedDuringJob {
			if word == c || ((c == "LEVIQ" || c == "PROBE") && strings.HasPrefix(word, c)) {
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
	s.updates.used()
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
	switch strings.ToUpper(strings.TrimSpace(script)) {
	case "RESTART", "FIRMWARE_RESTART": // may hang, see engine_restart.go
		s.restartMotion()
		return nil
	}
	err := s.klipper.RunGcode(script)
	if undo := undoLines(script); err != nil && undo != "" {
		if uerr := s.klipper.RunGcode(undo); uerr != nil {
			log.Printf("[gcode] could not switch back after a refused command: %v", uerr)
		}
	}
	return err
}

// undoLines are the lines of a script that put the printer back as it was: "G90" after "G91",
// and the restore after a save. The engine ends a script at the line it refuses, a move before
// homing for example, so those lines were never reached and the printer stayed in relative mode.
func undoLines(script string) string {
	var out []string
	relative, saved := false, false
	for _, l := range strings.Split(script, "\n") {
		l = strings.TrimSpace(l)
		switch u := strings.ToUpper(l); {
		case u == "G91":
			relative = true
		case strings.HasPrefix(u, "SAVE_GCODE_STATE"):
			saved = true
		case u == "G90" && relative:
			out, relative = append(out, l), false
		case strings.HasPrefix(u, "RESTORE_GCODE_STATE") && saved:
			out, saved = append(out, l), false
		}
	}
	return strings.Join(out, "\n")
}
