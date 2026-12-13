package provider

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestCodexDirectUsesPrivateSocket(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Setenv("CODEX_HOME", t.TempDir())
	// BuildCommand validates auth but this test never starts Codex or sends a
	// provider request. Use a disposable placeholder so CI needs no credential.
	t.Setenv("CODEX_API_KEY", "test-key-not-used")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := NewCodexDirectProvider(StdioConfig{ProviderID: "codex", Binary: binary})
	_, err = p.BuildCommand(ctx, bridge.SessionConfig{SessionID: "private-socket", RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s, err := p.session("private-socket")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(s.endpoint, "unix://") {
		t.Fatalf("direct app-server exposed a nonprivate endpoint: %q", s.endpoint)
	}
	info, err := os.Stat(filepath.Dir(strings.TrimPrefix(s.endpoint, "unix://")))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("socket directory mode = %v", info.Mode())
	}
}

func TestStructuredCodexOptionsPreserveRestrictions(t *testing.T) {
	app := exec.Command("codex", "app-server", "--listen", "ws://127.0.0.1:1")
	tui := exec.Command("codex", "--sandbox", "read-only", "--ask-for-approval=on-request", "--model", "gpt-test", "-c", "check_for_update_on_startup=false")
	if err := applyStructuredCodexOptions(app, tui, ""); err != nil {
		t.Fatal(err)
	}
	want := []string{"codex", "app-server", "--listen", "ws://127.0.0.1:1", "-c", `sandbox_mode="read-only"`, "-c", `approval_policy="on-request"`, "-c", `model="gpt-test"`}
	if !reflect.DeepEqual(app.Args, want) {
		t.Fatalf("app args = %v, want %v", app.Args, want)
	}
}

func TestStructuredCodexOptionsRejectUnsupportedOrUnsafe(t *testing.T) {
	for _, args := range [][]string{{"--dangerously-bypass-approvals-and-sandbox"}, {"--ask-for-approval", "never"}, {"--sandbox", "danger-full-access"}, {"--profile", "unsafe"}, {"--model"}, {"--", "prompt"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			if err := applyStructuredCodexOptions(exec.Command("codex", "app-server"), exec.Command("codex", args...), ""); err == nil {
				t.Fatal("unsupported or unsafe setting was silently dropped")
			}
		})
	}
}

func TestStructuredCodexOptionsPreservePermissionPreset(t *testing.T) {
	for _, tc := range []struct {
		preset string
		args   []string
		want   bool
	}{
		{"review", []string{"-c", `sandbox_mode="read-only"`, "-c", `approval_policy="never"`}, true},
		{"review", []string{"-c", `sandbox_mode="read-only"`, "--sandbox", "workspace-write"}, false},
		{"review", []string{"-c", `approval_policy="never"`, "--ask-for-approval", "on-request"}, false},
		{"review", []string{"-c", `sandbox_mode="workspace-write"`}, false},
		{"edit", []string{"--config=sandbox_mode=\"read-only\""}, false},
		{"edit", []string{"--sandbox", "workspace-write", "--ask-for-approval", "on-request"}, true},
	} {
		err := applyStructuredCodexOptions(exec.Command("codex", "app-server"), exec.Command("codex", tc.args...), tc.preset)
		if (err == nil) != tc.want {
			t.Fatalf("preset=%q args=%v: err=%v want success=%t", tc.preset, tc.args, err, tc.want)
		}
	}
}

func TestCodexQuestionCapabilityRequiresExplicitDefaultModeFeature(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"codex", "app-server"}, false},
		{[]string{"codex", "app-server", "--enable", "default_mode_request_user_input"}, true},
		{[]string{"codex", "app-server", "--enable=default_mode_request_user_input", "--disable=default_mode_request_user_input"}, false},
		{[]string{"codex", "app-server", "--disable", "default_mode_request_user_input", "--enable", "default_mode_request_user_input"}, true},
	} {
		if got := codexQuestionFeatureEnabled(tc.args); got != tc.want {
			t.Fatalf("args=%v: question capability=%t, want %t", tc.args, got, tc.want)
		}
	}
}
