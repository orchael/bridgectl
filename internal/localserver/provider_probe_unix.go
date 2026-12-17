//go:build !windows

package localserver

import (
	"os/exec"
	"syscall"
)

// isolateProbe runs the probe in its own process group so a timeout kills
// any children a launcher script started, not just the launcher.
func isolateProbe(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
