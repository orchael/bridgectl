package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/orchael/bridgectl/internal/localserver"
)

func TestStepCALoginWarning(t *testing.T) {
	dir := t.TempDir()

	withStepCA := filepath.Join(dir, "with.yaml")
	if err := os.WriteFile(withStepCA, []byte("server:\n  listen: 0.0.0.0:9445\nstep_ca:\n  url: https://ca.example.internal\n  root: /tmp/root.crt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := stepCALoginWarning(withStepCA)
	for _, want := range []string{withStepCA, "https://ca.example.internal", "0.0.0.0:9445", "does not need Step CA", "Remove the step_ca block"} {
		if !strings.Contains(got, want) {
			t.Errorf("warning missing %q:\n%s", want, got)
		}
	}

	withoutStepCA := filepath.Join(dir, "without.yaml")
	if err := os.WriteFile(withoutStepCA, []byte("server:\n  listen: 0.0.0.0:9445\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := stepCALoginWarning(withoutStepCA); got != "" {
		t.Errorf("expected no warning without step_ca, got %q", got)
	}

	if got := stepCALoginWarning(filepath.Join(dir, "missing.yaml")); got != "" {
		t.Errorf("expected no warning for a missing config, got %q", got)
	}
}

func TestBridgeLoginWarnsAboutStepCA(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(stateDir, "bridge.yaml"), []byte("step_ca:\n  url: https://ca.example.internal\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An unusable Bridge URL makes login stop right after the advisory
	// warning, before any network or browser activity.
	cmd := newBridgeLoginCmd()
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"--bridge", "http://insecure.example"})
	_ = cmd.Execute()
	if !strings.Contains(stderr.String(), "configures step_ca (https://ca.example.internal)") {
		t.Fatalf("login did not warn about step_ca; stderr:\n%s", stderr.String())
	}
}

func writeDirectStatus(t *testing.T, stateDir, body string) {
	t.Helper()
	if err := os.WriteFile(localserver.DirectListenerStatusPath(stateDir), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDirectListenerLinesStaleWhenServerDown(t *testing.T) {
	orig := serverRunningFn
	t.Cleanup(func() { serverRunningFn = orig })
	serverRunningFn = func(string) bool { return false }

	stateDir := t.TempDir()
	writeDirectStatus(t, stateDir, `{"state":"active","listen":"0.0.0.0:9445"}`)
	lines := directListenerLines(stateDir)
	if len(lines) != 1 || !strings.Contains(lines[0], "stale status") || lineStatus(lines[0]) != "unknown" {
		t.Fatalf("expected a stale, non-warning line for a dead daemon, got %q", lines)
	}
}

func TestDirectListenerLines(t *testing.T) {
	orig := serverRunningFn
	t.Cleanup(func() { serverRunningFn = orig })
	serverRunningFn = func(string) bool { return true }

	tests := []struct {
		name       string
		status     string // "" means no status file
		want       []string
		wantStatus string
	}{
		{name: "normal daemon", status: ""},
		{
			name:       "degraded and retrying",
			status:     `{"state":"degraded","listen":"0.0.0.0:9445","reason":"step ca down","since":"2026-12-16T10:00:00Z","retrying":true}`,
			want:       []string{"direct        !", "disabled on 0.0.0.0:9445", "step ca down", "Bridge control is unaffected", "retrying in the background"},
			wantStatus: "warn",
		},
		{
			name:       "degraded needing a config change",
			status:     `{"state":"degraded","listen":"0.0.0.0:9445","reason":"provisioner password required","since":"2026-12-16T10:00:00Z","retrying":true,"action":"set step_ca.provisioner_password_file in the daemon config, then restart bridgectl server"}`,
			want:       []string{"to recover: set step_ca.provisioner_password_file"},
			wantStatus: "warn",
		},
		{
			name:       "recovered",
			status:     `{"state":"active","listen":"0.0.0.0:9445","since":"2026-12-16T10:00:00Z"}`,
			want:       []string{"direct        ✓ listening on 0.0.0.0:9445", "Step CA recovered"},
			wantStatus: "ok",
		},
		{name: "unreadable", status: "{", want: []string{"status unreadable"}, wantStatus: "warn"},
		{name: "unknown state", status: `{"state":"weird"}`, want: []string{`unknown state "weird"`}, wantStatus: "warn"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := t.TempDir()
			if tt.status != "" {
				writeDirectStatus(t, stateDir, tt.status)
			}
			lines := directListenerLines(stateDir)
			if len(tt.want) == 0 {
				if len(lines) != 0 {
					t.Fatalf("expected no lines, got %q", lines)
				}
				return
			}
			if len(lines) != 1 {
				t.Fatalf("expected one line, got %q", lines)
			}
			for _, want := range tt.want {
				if !strings.Contains(lines[0], want) {
					t.Errorf("line %q missing %q", lines[0], want)
				}
			}
			if got := lineStatus(lines[0]); got != tt.wantStatus {
				t.Errorf("lineStatus = %q, want %q", got, tt.wantStatus)
			}
		})
	}
}
