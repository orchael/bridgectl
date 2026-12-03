//go:build !windows

package localserver

import (
	"os"
	"syscall"
)

// lockFileExclusive blocks until it holds an exclusive lock on f. The lock is
// per open file description, so separate opens (or processes) exclude each
// other.
func lockFileExclusive(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

func unlockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
