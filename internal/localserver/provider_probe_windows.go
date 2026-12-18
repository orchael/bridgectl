//go:build windows

package localserver

import "os/exec"

// probeTree is a no-op on Windows, where runtime resolution never probes
// (see runtimeBinaryCandidate).
type probeTree struct{}

func newProbeTree(*exec.Cmd) *probeTree { return &probeTree{} }

func (t *probeTree) close() {}
