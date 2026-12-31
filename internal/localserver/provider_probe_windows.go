//go:build windows

package localserver

import "os/exec"

// ProbeTree is a no-op on Windows, where runtime resolution never probes
// (see runtimeBinaryCandidate).
type ProbeTree struct{}

// NewProbeTree prepares cmd, which must not have started, for tree cleanup.
func NewProbeTree(*exec.Cmd) *ProbeTree { return &ProbeTree{} }

// Close does nothing on Windows.
func (t *ProbeTree) Close() {}
