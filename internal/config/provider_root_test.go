package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultProviderRoot(t *testing.T) {
	noHomeDir := func() (string, error) { return "", os.ErrNotExist }
	tests := []struct {
		name    string
		env     map[string]string
		homeDir func() (string, error)
		want    string
	}{
		{"xdg data home wins", map[string]string{"XDG_DATA_HOME": "/xdg", "HOME": "/home/u"}, noHomeDir, filepath.Join("/xdg", "bridgectl", "providers")},
		{"home fallback", map[string]string{"HOME": "/home/u"}, noHomeDir, filepath.Join("/home/u", ".local", "share", "bridgectl", "providers")},
		// On Windows HOME is usually unset; os.UserHomeDir reads USERPROFILE.
		{"platform home dir", map[string]string{}, func() (string, error) { return "/profile", nil }, filepath.Join("/profile", ".local", "share", "bridgectl", "providers")},
		{"no home", map[string]string{}, noHomeDir, ""},
		// The XDG spec says relative XDG_* paths are invalid and must be
		// ignored; a relative root would resolve against the wrong directory.
		{"relative xdg data home ignored", map[string]string{"XDG_DATA_HOME": "data", "HOME": "/home/u"}, noHomeDir, filepath.Join("/home/u", ".local", "share", "bridgectl", "providers")},
		{"relative home ignored", map[string]string{"HOME": "home"}, noHomeDir, ""},
		{"relative home falls back to platform home", map[string]string{"HOME": "home"}, func() (string, error) { return "/profile", nil }, filepath.Join("/profile", ".local", "share", "bridgectl", "providers")},
		{"relative platform home ignored", map[string]string{}, func() (string, error) { return "profile", nil }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := defaultProviderRoot(func(k string) string { return tt.env[k] }, tt.homeDir)
			if got != tt.want {
				t.Fatalf("defaultProviderRoot() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDefaultProviderRootUsesProcessEnv(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "/data")
	if got, want := DefaultProviderRoot(), filepath.Join("/data", "bridgectl", "providers"); got != want {
		t.Fatalf("DefaultProviderRoot() = %q, want %q", got, want)
	}
}
