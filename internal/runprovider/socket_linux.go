//go:build linux

package runprovider

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// NewOwnedRelay validates desktopctl's run-owned socket inside a root-owned,
// non-writable directory. It does not establish a lease fence or isolation.
// The resulting handler remains unsuitable for registration until those exist.
func NewOwnedRelay(ctx context.Context, socket string, runUID uint32) (*Relay, error) {
	return newOwnedRelay(ctx, socket, runUID, 0)
}

func newOwnedRelay(ctx context.Context, socket string, runUID, directoryUID uint32) (*Relay, error) {
	if ctx == nil || ctx.Err() != nil || !filepath.IsAbs(socket) || filepath.Clean(socket) != socket || runUID == 0 {
		return nil, ErrUnavailable
	}
	parent, name := filepath.Split(socket)
	if name == "" {
		return nil, ErrUnavailable
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, filepath.Clean(parent), &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, ErrUnavailable
	}
	valid := false
	defer func() {
		if !valid {
			_ = unix.Close(fd)
		}
	}()
	var dir, entry unix.Stat_t
	if unix.Fstat(fd, &dir) != nil || dir.Uid != directoryUID || dir.Mode&unix.S_IFMT != unix.S_IFDIR || dir.Mode&07777 != 0711 {
		return nil, ErrUnavailable
	}
	if unix.Fstatat(fd, name, &entry, unix.AT_SYMLINK_NOFOLLOW) != nil || entry.Uid != runUID || entry.Nlink != 1 || entry.Mode&unix.S_IFMT != unix.S_IFSOCK || entry.Mode&07777 != 0600 {
		return nil, ErrUnavailable
	}
	r, err := newRelay(ctx, socket, directoryUID)
	if err != nil {
		return nil, ErrUnavailable
	}
	// Pin the verified directory across renames; the root-owned directory
	// prevents an unprivileged run from replacing its socket entry.
	r.socket = fmt.Sprintf("/proc/self/fd/%d/%s", fd, name)
	var once sync.Once
	r.closeDir = func() { once.Do(func() { _ = unix.Close(fd) }) }
	valid = true
	return r, nil
}
