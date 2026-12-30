//go:build linux

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// These run the parts of the engine switch that touch the system, on a Linux computer. The test
// program stands in for the engine: copied to a file named gklib and started, it does what the
// file "mode" in its folder says.

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "gklib" {
		playEngine()
		return
	}
	os.Exit(m.Run())
}

func playEngine() {
	cwd, _ := os.Getwd()
	mode, _ := os.ReadFile("mode")
	note := fmt.Sprintf("cwd=%s\nargs=%s\nreset=%s\nmutable=%s\nlibs=%s\n", cwd, strings.Join(os.Args[1:], " "),
		os.Getenv("K3C_RESET_CHIPS"), os.Getenv("USE_MUTABLE_CONFIG"), os.Getenv("LD_LIBRARY_PATH"))
	_ = os.WriteFile("started.txt", []byte(note), 0644)
	switch strings.TrimSpace(string(mode)) {
	case "reset-ok":
		os.Exit(0)
	case "reset-fails":
		fmt.Fprintln(os.Stderr, "mcu 'nozzle_mcu': no answer")
		os.Exit(3)
	}
	time.Sleep(60 * time.Second) // an engine, or one too old to know the reset mode
}

func engineFolder(t *testing.T, mode string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gklib"), raw, 0755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "printer.cfg"), []byte("[printer]\n"), 0644)
	_ = os.WriteFile(filepath.Join(dir, "mode"), []byte(mode), 0644)
	return dir
}

// procState gives the state letter of a process: T is stopped.
func procState(pid int) string {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return ""
	}
	rest := string(raw[strings.LastIndex(string(raw), ")")+1:])
	return strings.Fields(rest)[0]
}

func startWatchdog(t *testing.T) int {
	t.Helper()
	script := filepath.Join(t.TempDir(), "watchdog.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nwhile true; do sleep 0.2; done\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", script)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(cmd.Process.Pid, syscall.SIGCONT)
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	return cmd.Process.Pid
}

func eventually(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	for begin := time.Now(); time.Since(begin) < limit; time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestLinuxTheWatchdogIsHeldAndLetGo(t *testing.T) {
	pid := startWatchdog(t)
	release, err := holdWatchdogOS()
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the watchdog to stand still", 2*time.Second, func() bool { return procState(pid) == "T" })
	release()
	eventually(t, "the watchdog to go on", 2*time.Second, func() bool { return procState(pid) != "T" })
}

func TestLinuxAHeldWatchdogGoesOnByItself(t *testing.T) {
	old := watchdogWake
	watchdogWake = time.Second
	defer func() { watchdogWake = old }()
	pid := startWatchdog(t)
	if _, err := holdWatchdogOS(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the watchdog to stand still", 2*time.Second, func() bool { return procState(pid) == "T" })
	// Nobody lets it go, as if Open S1 had ended in the middle of a switch.
	eventually(t, "the watchdog to go on by itself", 5*time.Second, func() bool { return procState(pid) != "T" })
}

func TestLinuxNoWatchdogIsAnError(t *testing.T) {
	// Only when no other watchdog.sh runs on this computer.
	found := false
	processes(func(pid int, argv []string) {
		for _, word := range argv {
			found = found || strings.HasSuffix(word, "watchdog.sh")
		}
	})
	if found {
		t.Skip("a watchdog.sh is running here")
	}
	if _, err := holdWatchdogOS(); err == nil {
		t.Fatal("a watchdog was held where none runs")
	}
}

func TestLinuxTheOpenEngineIsStartedAndFound(t *testing.T) {
	dir := engineFolder(t, "engine")
	for _, p := range engineProcsOS() {
		if sameFolder(p.Dir, dir) {
			t.Fatalf("an engine runs in the new folder already: %v", p)
		}
	}
	if err := startOpenEngineOS(dir, "/tmp/opens1-test.sock"); err != nil {
		t.Fatal(err)
	}
	var mine engineProc
	eventually(t, "the engine to be found", 3*time.Second, func() bool {
		for _, p := range engineProcsOS() {
			if sameFolder(p.Dir, dir) {
				mine = p
				return true
			}
		}
		return false
	})
	defer syscall.Kill(mine.PID, syscall.SIGKILL)
	eventually(t, "the engine to say how it was started", 3*time.Second, func() bool { return fileExists(filepath.Join(dir, "started.txt")) })
	raw, _ := os.ReadFile(filepath.Join(dir, "started.txt"))
	said := string(raw)
	for _, want := range []string{
		"cwd=" + dir + "\n",
		"args=-a /tmp/opens1-test.sock -l " + openEngineLog + " printer.cfg\n",
		"reset=\n",
		"mutable=1\n",
		"libs=" + dir + ":",
	} {
		if !strings.Contains(said, want) {
			t.Fatalf("the engine was started differently: want %q in\n%s", want, said)
		}
	}
	// It is a process of its own, not of this program's group: it outlives a restart of Open S1.
	if sid, _, errno := syscall.Syscall(syscall.SYS_GETSID, uintptr(mine.PID), 0, 0); errno != 0 || int(sid) != mine.PID {
		t.Fatalf("the engine does not lead a session of its own: %d %v", sid, errno)
	}
	// Ended, it is gone from the list.
	_ = syscall.Kill(mine.PID, syscall.SIGKILL)
	eventually(t, "the ended engine to be gone", 3*time.Second, func() bool {
		for _, p := range engineProcsOS() {
			if p.PID == mine.PID {
				return false
			}
		}
		return true
	})
}

func TestLinuxTheChipsAreRestartedByTheEnginesProgram(t *testing.T) {
	dir := engineFolder(t, "reset-ok")
	if err := resetChipsOS(dir, 5*time.Second); err != nil {
		t.Fatalf("a restart that went well was reported as failed: %v", err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "started.txt"))
	if said := string(raw); !strings.Contains(said, "reset=1\n") || !strings.Contains(said, "args=-a "+chipResetSocket+" -l "+chipResetLog+" printer.cfg\n") {
		t.Fatalf("the program was not asked for a restart of the chips only:\n%s", said)
	}

	dir = engineFolder(t, "reset-fails")
	if err := resetChipsOS(dir, 5*time.Second); err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Fatalf("a failed restart: %v", err)
	}

	// A program that does not end, like an engine too old to know this mode, is ended.
	dir = engineFolder(t, "engine")
	begin := time.Now()
	if err := resetChipsOS(dir, time.Second); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("a restart that does not end: %v", err)
	}
	if took := time.Since(begin); took > 4*time.Second {
		t.Fatalf("the program was not ended in time: %v", took)
	}
	for _, p := range engineProcsOS() {
		if sameFolder(p.Dir, dir) {
			t.Fatalf("the program still runs: %v", p)
		}
	}

	if err := resetChipsOS(t.TempDir(), time.Second); err == nil {
		t.Fatal("a restart without the engine's program was reported as done")
	}
}
