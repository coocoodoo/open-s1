//go:build !linux

package main

import "os/exec"

func enterIdlePriority() {}

func dieWithParent(*exec.Cmd) {}
