package webaccess

import (
	"fmt"
	"os"
	"path/filepath"
)

const DefaultPort = 41837

func Address(port int) string {
	return fmt.Sprintf("127.0.0.1:%d", port)
}

func Directory(stateDir string, port int) string {
	return filepath.Join(stateDir, fmt.Sprintf("web-%d", port))
}

func ControlAddress(stateDir string, port int) string {
	return filepath.Join(Directory(stateDir, port), "control.sock")
}

// CheckDirectory verifies that only the owner can reach the control socket.
func CheckDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm() != 0700 {
		return fmt.Errorf("browser state directory %s must have permissions 0700", dir)
	}
	return nil
}
