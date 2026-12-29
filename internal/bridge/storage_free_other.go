//go:build !linux && !darwin && !freebsd

package bridge

// Unsupported filesystems must not silently bypass the free-space gate.
func checkFreeSpace(string) error { return ErrStorageFull }
