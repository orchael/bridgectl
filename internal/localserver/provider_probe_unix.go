//go:build !windows

package localserver

import (
	"os/exec"
	"syscall"
)

// ProbeTree groups everything a probe starts so it can be killed together:
// a process group on Unix.
type ProbeTree struct {
	cmd *exec.Cmd
}

// NewProbeTree prepares cmd, which must not have started, for tree cleanup.
func NewProbeTree(cmd *exec.Cmd) *ProbeTree {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return &ProbeTree{cmd: cmd}
}

// Close kills whatever is left in the group, including children of a
// launcher that has already exited.
func (t *ProbeTree) Close() {
	if t.cmd.Process != nil {
		_ = syscall.Kill(-t.cmd.Process.Pid, syscall.SIGKILL)
	}
}
