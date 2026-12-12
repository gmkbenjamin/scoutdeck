//go:build windows

// Package proc holds small helpers for starting child processes.
package proc

import (
	"os/exec"
	"syscall"
)

const createNoWindow = 0x08000000 // CREATE_NO_WINDOW

// NoWindow keeps Windows from opening a console window for a command-line
// child such as ffmpeg or ssh. ScoutDeck started from Explorer has no console
// of its own, so each such child would otherwise pop one up.
func NoWindow(cmd *exec.Cmd) *exec.Cmd {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNoWindow
	return cmd
}
