//go:build !unix

package main

import "os/exec"

func detachWebProcess(*exec.Cmd) {}

func webControlUnavailable(error) bool { return false }
