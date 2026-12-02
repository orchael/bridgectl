//go:build linux

package scopedseal

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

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

// killAndConfirmEmpty is a low-level, unregistered lifecycle primitive. It
// does not establish trusted hierarchy ownership, boot continuity or a receipt.
// Missing, disconnected or unreadable state remains an error.
//
//nolint:unused // Kept unwired until the protected runtime is verified.
func (c *cgroupHandle) killAndConfirmEmpty(ctx context.Context) error {
	if ctx == nil {
		return ErrPending
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.checkLinked(); err != nil {
		return err
	}
	if err := c.kill(); err != nil {
		return err
	}
	return waitCgroupEmpty(ctx, func() (bool, error) {
		if err := c.checkLinked(); err != nil {
			return false, err
		}
		populated, err := c.populated()
		if err != nil {
			return false, err
		}
		if err := c.checkLinked(); err != nil {
			return false, err
		}
		return populated, nil
	})
}

func (c *cgroupHandle) checkLinked() error {
	var st unix.Stat_t
	var fs unix.Statfs_t
	if unix.Fstat(c.fd, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Nlink == 0 || unix.Fstatfs(c.fd, &fs) != nil || uint64(fs.Type) != uint64(unix.CGROUP2_SUPER_MAGIC) {
		return ErrPending
	}
	return nil
}

func waitCgroupEmpty(ctx context.Context, populated func() (bool, error)) error {
	if ctx == nil || populated == nil {
		return ErrPending
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		active, err := populated()
		if err != nil {
			return err
		}
		if !active {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
