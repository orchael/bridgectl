package config

import (
	"path/filepath"
	"testing"
)

func TestDefaultProviderRoot(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"xdg data home wins", map[string]string{"XDG_DATA_HOME": "/xdg", "HOME": "/home/u"}, filepath.Join("/xdg", "bridgectl", "providers")},
		{"home fallback", map[string]string{"HOME": "/home/u"}, filepath.Join("/home/u", ".local", "share", "bridgectl", "providers")},
		{"no home", map[string]string{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := defaultProviderRoot(func(k string) string { return tt.env[k] })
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
