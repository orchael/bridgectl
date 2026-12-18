//go:build windows

package localserver

import "os/exec"

// isolateProbe relies on exec.Cmd's default kill plus WaitDelay on Windows.
func isolateProbe(*exec.Cmd) {}

// reapProbe has no process group to clean up on Windows.
func reapProbe(*exec.Cmd) {}
