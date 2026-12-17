package config

import (
	"os"
	"path/filepath"
)

// DefaultProviderRoot returns the user-owned provider runtime directory used
// when runtime.provider_root is not configured: $XDG_DATA_HOME/bridgectl/providers,
// or ~/.local/share/bridgectl/providers when XDG_DATA_HOME is unset. Both
// `bridgectl update agents` and the server use it, so CLIs installed by one
// are found by the other. It returns "" when neither variable is set.
func DefaultProviderRoot() string {
	return defaultProviderRoot(os.Getenv)
}

func defaultProviderRoot(getenv func(string) string) string {
	if data := getenv("XDG_DATA_HOME"); data != "" {
		return filepath.Join(data, "bridgectl", "providers")
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".local", "share", "bridgectl", "providers")
	}
	return ""
}
