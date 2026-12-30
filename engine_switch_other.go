//go:build !linux

package main

import (
	"errors"
	"time"
)

// Off the printer there is no engine to switch; tests put their own in.
func engineProcsOS() []engineProc { return nil }

func holdWatchdogOS() (func(), error) { return nil, errors.New("not on the printer") }

func startOpenEngineOS(dir, socket string) error { return errors.New("not on the printer") }

func resetChipsOS(dir string, limit time.Duration) error { return errors.New("not on the printer") }
