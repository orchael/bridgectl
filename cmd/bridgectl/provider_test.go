package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

func TestPrintProviders(t *testing.T) {
	tests := []struct {
		name string
		resp *bridgev1.ListProvidersResponse
		want string
	}{
		{
			name: "sorted provider names",
			resp: &bridgev1.ListProvidersResponse{Providers: []*bridgev1.ProviderInfo{
				{Provider: "z-custom", Available: false},
				{Provider: "claude", Available: true},
			}},
			want: "claude\nz-custom\n",
		},
		{name: "none registered", resp: &bridgev1.ListProvidersResponse{}, want: "No providers registered.\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			if err := printProviders(cmd, tt.resp); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); got != tt.want {
				t.Errorf("printProviders = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProviderListRejectsArguments(t *testing.T) {
	cmd := newProviderCmd()
	cmd.SetArgs([]string{"list", "unexpected"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected an error for unexpected argument")
	}
}

func TestProviderListWithoutRunningServer(t *testing.T) {
	stateDir := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("PATH", binDir)
	for _, name := range []string{"claude", "codex", "opencode", "agy"} {
		writeFakeProviderBinary(t, binDir, name)
	}

	var out bytes.Buffer
	cmd := newProviderCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	want := "claude\nclaude-edit\nclaude-review\ncodex\ncodex-app-server\ncodex-edit\ncodex-review\necho\ngemini\nopencode\n"
	if got := out.String(); got != want {
		t.Errorf("offline provider list = %q, want %q", got, want)
	}
}

func TestProviderListWithoutServerUsesConfig(t *testing.T) {
	stateDir := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("PATH", binDir)
	writeFakeProviderBinary(t, binDir, "codex")
	configPath := filepath.Join(stateDir, "bridge.yaml")
	configYAML := "providers:\n  claude:\n    binary: /opt/claude\n    stream_json: true\n  custom:\n    binary: /opt/custom\n"
	if err := os.WriteFile(configPath, []byte(configYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	cmd := newProviderCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	want := "claude\ncodex\ncodex-app-server\ncodex-edit\ncodex-review\ncustom\necho\n"
	if got := out.String(); got != want {
		t.Errorf("configured offline provider list = %q, want %q", got, want)
	}
}

func TestProviderListDoesNotFallbackWhenServerIsListening(t *testing.T) {
	for _, mode := range []string{"local", "secure"} {
		t.Run(mode, func(t *testing.T) {
			stateDir := t.TempDir()
			t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			if err := os.WriteFile(filepath.Join(stateDir, "server.addr"), []byte(listener.Addr().String()), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(stateDir, "server.mode"), []byte(mode), 0o600); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			cmd := newProviderCmd()
			cmd.SetOut(&out)
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			cmd.SetArgs([]string{"list"})
			err = cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), "failed its health check") {
				t.Fatalf("list with listening %s server: got %v, want health check error", mode, err)
			}
			if out.Len() != 0 {
				t.Fatalf("list printed offline providers for listening server: %q", out.String())
			}
		})
	}
}

func writeFakeProviderBinary(t *testing.T, dir, name string) {
	t.Helper()
	content := []byte("#!/bin/sh\n")
	if runtime.GOOS == "windows" {
		name += ".cmd"
		content = []byte("@echo off\r\n")
	}
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o755); err != nil {
		t.Fatal(err)
	}
}
