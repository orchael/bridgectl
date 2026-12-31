//go:build windows

package localserver

import (
	"os/exec"
	"strconv"
)

// ProbeTree kills a probe and everything it started. Windows has no process
// groups, so a probe that times out is ended with taskkill /T.
type ProbeTree struct{}

// NewProbeTree prepares cmd, which must not have started, for tree cleanup.
func NewProbeTree(cmd *exec.Cmd) *ProbeTree {
	cmd.Cancel = func() error {
		// taskkill walks the tree from the parent, so it must run while the
		// launcher is still alive.
		if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	return &ProbeTree{}
}

// Close does nothing on Windows: once a launcher has exited, its children can
// no longer be found from it.
func (t *ProbeTree) Close() {}
