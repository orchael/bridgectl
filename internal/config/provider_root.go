package config

import (
	"os"
	"path/filepath"
)

// DefaultProviderRoot returns the user-owned provider runtime directory used
// when runtime.provider_root is not configured: $XDG_DATA_HOME/bridgectl/providers,
// or ~/.local/share/bridgectl/providers when XDG_DATA_HOME is unset. Both
// `bridgectl update agents` and the server use it, so CLIs installed by one
// are found by the other. The home directory comes from HOME, then the
// platform lookup (USERPROFILE on Windows). It returns "" when no home
// directory is known.
func DefaultProviderRoot() string {
	return defaultProviderRoot(os.Getenv, os.UserHomeDir)
}

func defaultProviderRoot(getenv func(string) string, userHomeDir func() (string, error)) string {
	if data := getenv("XDG_DATA_HOME"); data != "" {
		return filepath.Join(data, "bridgectl", "providers")
	}
	home := getenv("HOME")
	if home == "" {
		if dir, err := userHomeDir(); err == nil {
			home = dir
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "bridgectl", "providers")
}
