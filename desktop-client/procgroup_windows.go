//go:build windows

package main

import "os/exec"

// prepareProcessGroup is a no-op on Windows: there is no process-group flag
// on CreateProcess that this client needs, and Job objects would be a larger
// change than the timeout contract requires.
func prepareProcessGroup(cmd *exec.Cmd) {}

// killProcessGroup terminates the child. A grandchild survives, which the
// config's own timeouts are expected to cover.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
