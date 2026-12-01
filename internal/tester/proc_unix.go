//go:build unix

package tester

import (
	"os/exec"
	"syscall"
)

// ownGroup starts cmd in its own process group and makes a cancel (the
// timeout) kill the whole group, not only the shell.
func ownGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Cancel = func() error {
		killGroup(cmd)
		return nil
	}
}

// killGroup kills whatever is left in cmd's process group.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
