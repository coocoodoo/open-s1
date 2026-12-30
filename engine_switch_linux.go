//go:build linux

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// watchdogWake is how long a held watchdog stays held at most, whatever happens to Open S1.
var watchdogWake = 40 * time.Second

// processes calls fn with the id and the words of the command line of every process.
func processes(fn func(pid int, argv []string)) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		fn(pid, strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00"))
	}
}

func engineProcsOS() []engineProc {
	var out []engineProc
	processes(func(pid int, argv []string) {
		if filepath.Base(argv[0]) != "gklib" {
			return
		}
		dir, _ := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
		out = append(out, engineProc{PID: pid, Dir: dir})
	})
	return out
}

// holdWatchdogOS stops the watchdog script where it stands. The script itself is not changed.
func holdWatchdogOS() (func(), error) {
	var pids []int
	processes(func(pid int, argv []string) {
		for _, word := range argv {
			if strings.HasSuffix(word, "watchdog.sh") {
				pids = append(pids, pid)
				return
			}
		}
	})
	if len(pids) == 0 {
		return nil, errors.New("no watchdog.sh is running")
	}
	// Should Open S1 itself end while the watchdog is held, nothing would ever let it go on, and
	// nothing would restart Open S1 either. So something that does not depend on Open S1 wakes
	// it after 40 seconds, whatever happens here. Waking a watchdog that runs does nothing.
	wake := "sleep " + strconv.Itoa(int(watchdogWake.Seconds()))
	for _, pid := range pids {
		wake += "; kill -CONT " + strconv.Itoa(pid)
	}
	alarm := exec.Command("sh", "-c", wake)
	alarm.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := alarm.Start(); err != nil {
		return nil, fmt.Errorf("no way to make sure the watchdog goes on: %v", err)
	}
	go func() { _ = alarm.Wait() }()
	for _, pid := range pids {
		_ = syscall.Kill(pid, syscall.SIGSTOP)
	}
	return func() {
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGCONT)
		}
	}, nil
}

// startOpenEngineOS starts the open engine as a process of its own, so that it outlives a restart
// of Open S1. It is named gklib like the stock one: that is the name the watchdog looks for.
func startOpenEngineOS(dir, socket string) error {
	// The engine keeps its own log, cut off at a few megabytes. What it prints besides is the
	// same once more and would fill the printer's memory, so only what it says when it falls
	// over is kept.
	out, err := os.OpenFile(openEngineErr, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	defer out.Close()
	cmd := exec.Command(filepath.Join(dir, "gklib"), "-a", socket, "-l", openEngineLog, "printer.cfg")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "USE_MUTABLE_CONFIG=1", "LD_LIBRARY_PATH="+dir+":"+os.Getenv("LD_LIBRARY_PATH"))
	cmd.Stdout, cmd.Stderr = nil, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// resetChipsOS runs the open engine's program in the mode in which it only restarts the printer's
// chips and ends (K3C_RESET_CHIPS). It talks to the chips the way an engine does, so no engine
// may run meanwhile. It works on the settings copies of the last switch.
func resetChipsOS(dir string, limit time.Duration) error {
	if !fileExists(filepath.Join(dir, "gklib")) || !fileExists(filepath.Join(dir, "printer.cfg")) {
		return errors.New("the open engine or its settings are not on the printer")
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "gklib"), "-a", chipResetSocket, "-l", chipResetLog, "printer.cfg")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "K3C_RESET_CHIPS=1", "USE_MUTABLE_CONFIG=1", "LD_LIBRARY_PATH="+dir+":"+os.Getenv("LD_LIBRARY_PATH"))
	var said tailBuffer
	cmd.Stdout, cmd.Stderr = nil, &said
	err := cmd.Run()
	_ = os.Remove(chipResetSocket)
	if ctx.Err() != nil {
		return fmt.Errorf("it took longer than %d seconds", int(limit.Seconds()))
	}
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(said.String()))
	}
	return nil
}

// tailBuffer keeps the last few hundred bytes of what is written to it.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 400 {
		t.b = t.b[len(t.b)-400:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }
