package localserver

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const updateLockName = "update.lock"

// AcquireUpdateLease holds an exclusive state-directory lease until the
// returned function is called or the process exits. The server checks this
// lease before accepting a new session, including after a package hook has
// restarted it.
func AcquireUpdateLease(stateDir string) (func(), error) {
	if stateDir == "" {
		stateDir = StateDir()
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create update state directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(stateDir, updateLockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open update lease: %w", err)
	}
	locked, err := tryUpdateLeaseLock(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("acquire update lease: %w", err)
	}
	if !locked {
		_ = f.Close()
		return nil, fmt.Errorf("another bridgectl update is already in progress")
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = releaseUpdateLeaseLock(f)
			_ = f.Close()
		})
	}, nil
}

// UpdateLeaseActive reports whether another process currently holds the
// update lease. A missing lease file means there is no update in progress.
func UpdateLeaseActive(stateDir string) (bool, error) {
	if stateDir == "" {
		stateDir = StateDir()
	}
	f, err := os.OpenFile(filepath.Join(stateDir, updateLockName), os.O_RDWR, 0o600)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open update lease: %w", err)
	}
	defer func() { _ = f.Close() }()
	locked, err := tryUpdateLeaseLock(f)
	if err != nil {
		return false, fmt.Errorf("check update lease: %w", err)
	}
	if !locked {
		return true, nil
	}
	if err := releaseUpdateLeaseLock(f); err != nil {
		return false, fmt.Errorf("release update lease probe: %w", err)
	}
	return false, nil
}
