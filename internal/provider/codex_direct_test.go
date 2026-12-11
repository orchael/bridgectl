package provider

import (
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestStructuredCodexOptionsPreserveRestrictions(t *testing.T) {
	app := exec.Command("codex", "app-server", "--listen", "ws://127.0.0.1:1")
	tui := exec.Command("codex", "--sandbox", "read-only", "--ask-for-approval=on-request", "--model", "gpt-test", "-c", "check_for_update_on_startup=false")
	if err := applyStructuredCodexOptions(app, tui); err != nil {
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
			if err := applyStructuredCodexOptions(exec.Command("codex", "app-server"), exec.Command("codex", args...)); err == nil {
				t.Fatal("unsupported or unsafe setting was silently dropped")
			}
		})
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
