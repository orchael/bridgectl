package localserver

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
)

// Keep the previous endpoint (or no endpoint) visible until the complete
// replacement is closed. A sibling file keeps rename on the same filesystem.
func publishServerAddress(path, address string, rename func(string, string) error) error {
	mode := os.FileMode(0o644)
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsafe discovery address file %q", path)
		}
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// O_EXCL rejects pre-existing links. Respect the daemon's umask, including
	// the launcher's private 0077, without chmod widening the resulting mode.
	tmp := path + "." + rand.Text()
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.WriteString(address); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return rename(tmp, path)
}
