package main

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"
)

const schedIdle = 5 // SCHED_IDLE: runs only when nothing else wants the CPU

// dieWithParent makes the kernel end the child when the thread that started it ends, so the
// caller must keep its thread locked while the child runs.
func dieWithParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}

// enterIdlePriority moves every thread of this process to the idle scheduling class. Threads
// started later inherit it. It also volunteers the process as the first out-of-memory victim.
func enterIdlePriority() {
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0644)
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return
	}
	for _, t := range tasks {
		tid, err := strconv.Atoi(t.Name())
		if err != nil {
			continue
		}
		_ = syscall.Setpriority(syscall.PRIO_PROCESS, tid, 19)
		var param struct{ priority int32 }
		_, _, _ = syscall.Syscall(syscall.SYS_SCHED_SETSCHEDULER, uintptr(tid), schedIdle, uintptr(unsafe.Pointer(&param)))
	}
}
