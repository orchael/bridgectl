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
// platform lookup (USERPROFILE on Windows). Relative values are ignored, and
// it returns "" when no absolute home directory is known.
func DefaultProviderRoot() string {
	return defaultProviderRoot(os.Getenv, os.UserHomeDir)
}

func defaultProviderRoot(getenv func(string) string, userHomeDir func() (string, error)) string {
	// Relative values are ignored: the XDG spec treats relative XDG_* paths
	// as invalid, and a relative root would resolve against whatever
	// directory the daemon or probe happens to run in.
	if data := getenv("XDG_DATA_HOME"); filepath.IsAbs(data) {
		return filepath.Join(data, "bridgectl", "providers")
	}
	home := getenv("HOME")
	if !filepath.IsAbs(home) {
		home = ""
		if dir, err := userHomeDir(); err == nil && filepath.IsAbs(dir) {
			home = dir
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "bridgectl", "providers")
}
