//go:build windows

package localserver

import (
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// probeTree groups everything a probe starts so it can be killed together:
// a Job Object on Windows, so a .cmd launcher's node child cannot outlive
// the probe.
type probeTree struct {
	mu  sync.Mutex
	job windows.Handle
}

func newProbeTree(cmd *exec.Cmd) *probeTree {
	t := &probeTree{}
	job, err := windows.CreateJobObject(nil, nil)
	if err == nil {
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err == nil {
			t.job = job
		} else {
			_ = windows.CloseHandle(job)
		}
	}
	cmd.Cancel = func() error {
		t.terminate()
		return cmd.Process.Kill()
	}
	return t
}

// attach places the started launcher in the job; children it starts
// afterwards join the job automatically.
func (t *probeTree) attach(cmd *exec.Cmd) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job == 0 || cmd.Process == nil {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return
	}
	defer func() { _ = windows.CloseHandle(h) }()
	_ = windows.AssignProcessToJobObject(t.job, h)
}

func (t *probeTree) terminate() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		_ = windows.TerminateJobObject(t.job, 1)
	}
}

// close terminates every process left in the job and releases it.
func (t *probeTree) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.job != 0 {
		_ = windows.TerminateJobObject(t.job, 1)
		_ = windows.CloseHandle(t.job)
		t.job = 0
	}
}
