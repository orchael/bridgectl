package main

import (
	"bytes"
	"os"
	"path/filepath"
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
	t.Setenv("PATH", binDir)
	for _, name := range []string{"claude", "codex", "opencode", "agy"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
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
	t.Setenv("PATH", binDir)
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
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
