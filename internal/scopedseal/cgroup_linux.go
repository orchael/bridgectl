//go:build linux

package scopedseal

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// cgroupHandle is a low-level primitive, not a verified protected boundary.
// In particular it does not establish UID isolation, ancestor permissions,
// boot continuity, durable identity, or freedom from cgroup migration. It is
// deliberately not connected to Boundary or any runtime capability.
type cgroupHandle struct{ fd int }

func openCgroup(path string) (*cgroupHandle, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	var fs unix.Statfs_t
	if err = unix.Fstatfs(fd, &fs); err != nil || uint64(fs.Type) != uint64(unix.CGROUP2_SUPER_MAGIC) {
		_ = unix.Close(fd)
		return nil, errors.New("not a cgroup v2 directory")
	}
	return &cgroupHandle{fd: fd}, nil
}
func (c *cgroupHandle) close() error { return unix.Close(c.fd) }

// startAtomically asks Linux clone3(CLONE_INTO_CGROUP) to place the child
// before it executes; unsupported kernels return an error rather than falling
// back to post-start migration. This does not itself provide isolation.
//
//nolint:unused // Kept unwired until the protected runtime is verified.
func (c *cgroupHandle) startAtomically(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	if cmd.SysProcAttr.UseCgroupFD {
		return errors.New("cgroup already configured")
	}
	cmd.SysProcAttr.UseCgroupFD = true
	cmd.SysProcAttr.CgroupFD = c.fd
	return cmd.Start()
}

//nolint:unused // Kept unwired until the protected runtime is verified.
func (c *cgroupHandle) kill() error {
	fd, err := unix.Openat(c.fd, "cgroup.kill", unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "cgroup.kill")
	_, err = f.WriteString("1\n")
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

//nolint:unused // Kept unwired until the protected runtime is verified.
func (c *cgroupHandle) populated() (bool, error) {
	fd, err := unix.Openat(c.fd, "cgroup.events", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(fd), "cgroup.events")
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return false, err
	}
	if len(data) > 4096 {
		return false, errors.New("oversized cgroup events")
	}
	return parsePopulated(string(data))
}
func parsePopulated(data string) (bool, error) {
	found := false
	value := false
	for _, line := range strings.Split(data, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] != "populated" {
			continue
		}
		if found || len(fields) != 2 {
			return false, errors.New("invalid populated event")
		}
		n, err := strconv.Atoi(fields[1])
		if err != nil || (n != 0 && n != 1) {
			return false, errors.New("invalid populated value")
		}
		found = true
		value = n == 1
	}
	if !found {
		return false, errors.New("missing populated event")
	}
	return value, nil
}
