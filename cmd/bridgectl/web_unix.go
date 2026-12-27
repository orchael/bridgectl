//go:build unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func detachWebProcess(child *exec.Cmd) {
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func webControlUnavailable(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}
