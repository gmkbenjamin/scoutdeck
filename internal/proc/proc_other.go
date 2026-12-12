//go:build !windows

// Package proc holds small helpers for starting child processes.
package proc

import "os/exec"

// NoWindow keeps Windows from opening a console window for a command-line
// child; elsewhere it does nothing.
func NoWindow(cmd *exec.Cmd) *exec.Cmd { return cmd }
