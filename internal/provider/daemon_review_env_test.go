package provider

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestDaemonReviewSettingsStayInDaemon(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := []string{
		"BRIDGECTL_VERIFIED_CODEX_APPROVALS=1",
		"BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS=1",
		"BRIDGECTL_CLAUDE_EXACT_APPROVALS=1",
		"KEEP=1",
	}
	p := &StdioProvider{cfg: StdioConfig{ProviderID: "fixture", Binary: binary}}
	cmd, err := p.BuildCommand(context.Background(), bridge.SessionConfig{Env: env})
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range [][]string{FilterEnv(env), cmd.Env} {
		if !slices.Contains(got, "KEEP=1") || slices.ContainsFunc(got, daemonReviewSetting) {
			t.Fatal("child inherited daemon approval controls")
		}
	}
	if env[0] != "BRIDGECTL_VERIFIED_CODEX_APPROVALS=1" {
		t.Fatal("modified caller environment")
	}
}
