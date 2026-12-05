//go:build !linux

package main

import "os/exec"

// На других ОС разрешены только офлайн-команды cep-cli.
func protectChild(cmd *exec.Cmd) {}
