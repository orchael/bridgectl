//go:build !windows

package localserver

import (
	"os/exec"
	"syscall"
)

// isolateProbe runs the probe in its own process group so cancellation and
// reapProbe reach any children a launcher script started.
func isolateProbe(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// reapProbe kills whatever is left in the probe's process group, including
// children of a launcher that has already exited.
func reapProbe(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
