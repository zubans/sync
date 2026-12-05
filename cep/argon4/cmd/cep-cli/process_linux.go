//go:build linux

package main

import (
	"os/exec"
	"syscall"
)

// Даже при SIGKILL управляющего процесса его транспортные дети не остаются сиротами.
func protectChild(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM} }
