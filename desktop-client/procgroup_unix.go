//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// prepareProcessGroup puts the child in its own process group so a timeout can
// take the whole tree down. A shell script's children outlive their parent
// otherwise, and a "killed" command keeps running.
func prepareProcessGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// killProcessGroup signals the group the child leads. Falling back to the
// single process covers a platform that refused Setpgid.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		_ = cmd.Process.Kill()
	}
}
