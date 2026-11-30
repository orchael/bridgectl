//go:build linux

package bridge

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A session leader's process group cannot prove descendant termination: a
// descendant can create another session before the group is stopped.
func TestProcessGroupDoesNotContainEscapedDescendant(t *testing.T) {
	switch os.Getenv("BRIDGE_TEST_ESCAPE_HELPER") {
	case "descendant":
		time.Sleep(20 * time.Second)
		os.Exit(0)
	case "leader":
		child := exec.Command(os.Args[0], "-test.run=^TestProcessGroupDoesNotContainEscapedDescendant$")
		child.Env = append(os.Environ(), "BRIDGE_TEST_ESCAPE_HELPER=descendant")
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		fmt.Println(child.Process.Pid)
		time.Sleep(20 * time.Second)
		os.Exit(0)
	}
	leader := exec.Command(os.Args[0], "-test.run=^TestProcessGroupDoesNotContainEscapedDescendant$")
	leader.Env = append(os.Environ(), "BRIDGE_TEST_ESCAPE_HELPER=leader")
	setNewProcessGroup(leader)
	pipe, err := leader.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = leader.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { killProcessGroup(leader.Process.Pid); _ = leader.Wait() }()
	line, err := bufio.NewReader(pipe).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid descendant PID %q: %v", line, err)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	killProcessGroup(leader.Process.Pid)
	if !processAlive(pid) {
		t.Fatal("escaped descendant unexpectedly terminated with leader's process group")
	}
}
