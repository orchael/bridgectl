package localserver

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/provider"
)

func TestAgentPermissionPresets(t *testing.T) {
	for _, tc := range []struct {
		id        string
		agent     string
		preset    string
		transport string
		want      []string
	}{
		{id: "codex", agent: "codex", preset: "inherit", transport: "stdio"},
		{id: "codex-review", agent: "codex", preset: "review", transport: "stdio", want: []string{
			"-c", `sandbox_mode="read-only"`, "-c", `approval_policy="never"`,
		}},
		{id: "codex-edit", agent: "codex", preset: "edit", want: []string{
			"-c", `sandbox_mode="workspace-write"`, "-c", `approval_policy="on-request"`,
		}},
		{id: "claude", agent: "claude", preset: "inherit", transport: "stdio"},
		{id: "claude-review", agent: "claude", preset: "review", want: []string{"--permission-mode", "plan"}},
		{id: "claude-edit", agent: "claude", preset: "edit", want: []string{"--permission-mode", "acceptEdits"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Setenv("BRIDGE_CODEX_UNPROTECTED", "false")
			root := t.TempDir()
			sc := provider.StdioConfig{
				ProviderID:  tc.id,
				Binary:      "go",
				DefaultArgs: []string{"--", "prompt"},
			}
			p := presetSessionProvider(sc, tc.transport, tc.agent, tc.preset)
			if p.ID() != tc.id {
				t.Fatalf("provider ID = %q, want %q", p.ID(), tc.id)
			}
			structured := false
			if wrapper, ok := p.(*provider.ExecutionModeProvider); ok {
				structured = true
				p = wrapper.InteractiveProvider()
			}
			switch launcher := p.(type) {
			case *provider.CodexAppServerProvider:
				structured = true
				p = launcher.CodexProvider
			case *provider.ClaudeHooksProvider:
				structured = true
				p = launcher.ClaudeProvider
			}
			if structured != (tc.transport == "") {
				t.Fatalf("structured transport = %t", structured)
			}
			cmd, err := p.BuildCommand(context.Background(), bridge.SessionConfig{
				RepoPath: root,
				Env:      []string{"HOME=" + root, "OPENAI_API_KEY=test-only"},
			})
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if tc.agent == "codex" {
				want = append(want, "-c", "check_for_update_on_startup=false")
			}
			want = append(want, "--", "prompt")
			if !reflect.DeepEqual(cmd.Args[1:], want) {
				t.Fatalf("launch args = %v, want %v", cmd.Args[1:], want)
			}
			if !reflect.DeepEqual(sc.DefaultArgs, []string{"--", "prompt"}) {
				t.Fatalf("configured arguments were mutated: %v", sc.DefaultArgs)
			}
		})
	}
}

func TestStructuredCodexReviewPresetRejectsConflictingLaunchFlag(t *testing.T) {
	root := t.TempDir()
	configured := provider.StdioConfig{ProviderID: "codex", Binary: "go", DefaultArgs: []string{"--sandbox", "workspace-write"}}
	p := presetSessionProvider(configured, "pty", "codex", "review")
	_, err := p.BuildCommand(context.Background(), bridge.SessionConfig{SessionID: "conflicting-review", RepoPath: root,
		Options: map[string]string{"execution_mode": "structured"}, Env: []string{"PATH=" + t.TempDir(), "HOME=" + root, "OPENAI_API_KEY=test-only"}})
	if err == nil || !strings.Contains(err.Error(), "permission preset") {
		t.Fatalf("structured Codex launch did not reject conflicting review flag: %v", err)
	}
}

func TestPresetRejectsUnprotectedMode(t *testing.T) {
	for _, agent := range []string{"codex", "claude"} {
		for _, preset := range []string{"review", "edit"} {
			t.Run(agent+"-"+preset, func(t *testing.T) {
				env := "BRIDGE_CODEX_UNPROTECTED"
				if agent == "claude" {
					env = "BRIDGE_CLAUDE_UNPROTECTED"
				}
				t.Setenv(env, "true")
				for _, id := range []string{agent, agent + "-" + preset} {
					p := presetSessionProvider(provider.StdioConfig{ProviderID: id, Binary: "go"}, "stdio", agent, preset)
					if err := p.Health(context.Background()); err == nil {
						t.Fatalf("%s: expected health to reject unprotected mode", id)
					}
					if _, err := p.BuildCommand(context.Background(), bridge.SessionConfig{RepoPath: t.TempDir()}); err == nil {
						t.Fatalf("%s: expected unprotected mode to be rejected", id)
					}
				}
			})
		}
	}
}

func TestPresetUsesConfiguredAgentForUnprotectedMode(t *testing.T) {
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "test-only")
	t.Setenv("BRIDGE_CODEX_UNPROTECTED", "true")
	t.Setenv("BRIDGE_CLAUDE_UNPROTECTED", "false")
	for _, preset := range []string{"inherit", "review", "edit"} {
		p := presetSessionProvider(provider.StdioConfig{ProviderID: "codex", Binary: "go"}, "stdio", "claude", preset)
		cmd, err := p.BuildCommand(context.Background(), bridge.SessionConfig{RepoPath: t.TempDir()})
		if err != nil {
			t.Fatalf("%s: %v", preset, err)
		}
		for _, arg := range cmd.Args {
			if arg == "--dangerously-bypass-approvals-and-sandbox" {
				t.Fatalf("%s: unexpected Codex bypass flag", preset)
			}
		}
		if err := p.Health(context.Background()); err != nil {
			t.Fatalf("%s: health: %v", preset, err)
		}
	}
}
