//go:build !windows

package localserver

import (
	"os/exec"
	"syscall"
)

// probeTree groups everything a probe starts so it can be killed together:
// a process group on Unix.
type probeTree struct {
	cmd *exec.Cmd
}

func newProbeTree(cmd *exec.Cmd) *probeTree {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return &probeTree{cmd: cmd}
}

// attach is a no-op on Unix: Setpgid already placed the launcher in its own
// group, which its children inherit.
func (t *probeTree) attach(*exec.Cmd) {}

// close kills whatever is left in the group, including children of a
// launcher that has already exited.
func (t *probeTree) close() {
	if t.cmd.Process != nil {
		_ = syscall.Kill(-t.cmd.Process.Pid, syscall.SIGKILL)
	}
}
