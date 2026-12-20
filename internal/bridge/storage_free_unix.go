//go:build linux || darwin || freebsd

package bridge

import "golang.org/x/sys/unix"

func checkFreeSpace(dir string) error {
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		return err
	}
	if stat.Bavail <= 0 || stat.Bsize <= 0 || uint64(stat.Bavail)*uint64(stat.Bsize) < journalReserve {
		return ErrStorageFull
	}
	return nil
}
