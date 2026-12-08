//go:build windows

package main

import "os/exec"

func setDetachedProcess(_ *exec.Cmd) {
	// On Windows, child processes are already independent.
	// TODO(windows): Consider CREATE_NEW_PROCESS_GROUP and DETACHED_PROCESS
	// flags for more robust process isolation.
}

// killProcessTree kills the child; Windows has no process-group kill here.
func killProcessTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
