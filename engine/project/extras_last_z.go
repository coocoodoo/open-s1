/*
# Remember the last known bed height across restarts.
#
# Copyright (C) 2026  Open S1 contributors
#
# This file may be distributed under the terms of the GNU GPLv3 license.
*/
package project

// The stock program for the Kobra S1 keeps the last Z it knew in a small
// file, one number written with "%f".  Before Z is homed it uses that number
// to decide how far the bed may still be driven down.  This file keeps the
// same record in the same place and form, so either program can pick up
// where the other left off.

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"k3c/common/logger"
)

const last_z_default_file = "/useremain/cache/last_z"

// last_z_path names the record.  LAST_Z_FILE in the environment wins, so a
// test or a second installation can keep its own.
func last_z_path() string {
	if p := os.Getenv("LAST_Z_FILE"); p != "" {
		return p
	}
	return last_z_default_file
}

// read_last_z returns the recorded height.  A missing or unreadable record
// counts as 0, as it does in the stock program.
func read_last_z() float64 {
	raw, err := os.ReadFile(last_z_path())
	if err != nil {
		return 0
	}
	z, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
	if err != nil || math.IsNaN(z) || math.IsInf(z, 0) {
		return 0
	}
	return z
}

// write_last_z replaces the record in one step, so a power cut leaves either
// the old number or the new one.
func write_last_z(z float64) error {
	path := last_z_path()
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".new")
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = f.WriteString(fmt.Sprintf("%f", z))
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

// LastZKeeper writes the bed height down whenever it has changed.
type LastZKeeper struct {
	printer  *Printer
	written  float64
	have     bool
	complain bool
}

const (
	last_z_period = 2.0  // seconds between looks
	last_z_step   = 0.05 // mm of change worth a write
)

func NewLastZKeeper(printer *Printer) *LastZKeeper {
	self := &LastZKeeper{printer: printer, complain: true}
	printer.Register_event_handler("project:ready", self.handle_ready)
	return self
}

func (self *LastZKeeper) handle_ready([]interface{}) error {
	reactor := self.printer.Get_reactor()
	reactor.Register_timer(self.look, reactor.Monotonic()+last_z_period)
	return nil
}

func (self *LastZKeeper) look(eventtime float64) float64 {
	toolhead := MustLookupToolhead(self.printer)
	status := toolhead.Get_kinematics().(IKinematics).Get_status(eventtime)
	if homed, _ := status["homed_axes"].(string); strings.Contains(homed, "z") {
		self.Note(toolhead.Get_position()[2])
	}
	return eventtime + last_z_period
}

// Note records z if it differs enough from what the record holds.
func (self *LastZKeeper) Note(z float64) {
	if self.have && math.Abs(z-self.written) < last_z_step {
		return
	}
	if err := write_last_z(z); err != nil {
		if self.complain {
			logger.Warnf("last Z is not being recorded: %v", err)
			self.complain = false
		}
		return
	}
	self.written, self.have, self.complain = z, true, true
}
