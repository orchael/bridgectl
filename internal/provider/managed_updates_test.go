package provider

import (
	"os"
	"slices"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestManagedUpdatesAreChildScoped(t *testing.T) {
	clearUnprotectedEnv(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, agent, key string
	}{
		{"claude", "", "DISABLE_AUTOUPDATER"},
		{"claude-chat", "", "DISABLE_AUTOUPDATER"},
		{"custom", "claude", "DISABLE_AUTOUPDATER"},
		{"opencode", "", "OPENCODE_DISABLE_AUTOUPDATE"},
		{"other", "", ""},
	} {
		t.Run(tc.id, func(t *testing.T) {
			p := NewStdioProvider(StdioConfig{ProviderID: tc.id, Agent: tc.agent, Binary: binary})
			env := []string{"DISABLE_AUTOUPDATER=0", "OPENCODE_DISABLE_AUTOUPDATE=0", "KEEP=yes"}
			want := slices.Clone(env)
			if tc.key != "" {
				want[slices.Index(want, tc.key+"=0")] = tc.key + "=1"
			}
			original := slices.Clone(env)
			cmd, err := p.BuildCommand(t.Context(), bridge.SessionConfig{Env: env})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cmd.Env, want) || !slices.Equal(env, original) || len(cmd.Args) != 1 {
				t.Fatal("launch changed the wrong environment or arguments")
			}
		})
	}
}

func TestManagedCodexUpdateOverridePrecedesPrompt(t *testing.T) {
	clearUnprotectedEnv(t)
	root := t.TempDir()
	args := []string{"--config=check_for_update_on_startup=true", "--", "check_for_update_on_startup=true"}
	p := NewCodexAppServerProvider(StdioConfig{ProviderID: "codex-app-server", Binary: "/bin/codex", DefaultArgs: args})
	cfg := bridge.SessionConfig{Env: []string{"HOME=" + root, "OPENAI_API_KEY=test-only"}}
	app, tui, err := p.launchCommands(t.Context(), cfg, "unix:///test.sock")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{args[0], "-c", "check_for_update_on_startup=false"}
	if !slices.Equal(app.Args[4:], want) || !slices.Equal(tui.Args[1:], append(want, "--", args[2])) {
		t.Fatalf("unexpected companion or terminal flags: %v %v", app.Args, tui.Args)
	}
}

func TestManagedUpdateSettingsForNativeLaunchers(t *testing.T) {
	clearUnprotectedEnv(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := bridge.SessionConfig{SessionID: "managed", RepoPath: t.TempDir(), Env: []string{"HOME=" + t.TempDir(), "OPENAI_API_KEY=test-only"}}
	claude := NewClaudeHooksProvider(StdioConfig{ProviderID: "claude", Binary: binary})
	cmd, err := claude.BuildCommand(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if envValue(cmd.Env, "DISABLE_AUTOUPDATER") != "1" {
		t.Fatal("interactive Claude child can still self-update")
	}
	opencode := NewOpenCodeServerProvider(OpenCodeServerConfig{ProviderID: "opencode-server", Binary: binary})
	cmd, err = opencode.BuildCommand(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if envValue(cmd.Env, "OPENCODE_DISABLE_AUTOUPDATE") != "1" {
		t.Fatal("OpenCode server child can still self-update")
	}
	codex := NewCodexDirectProvider(StdioConfig{ProviderID: "codex", Binary: binary})
	cmd, err = codex.BuildCommand(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cmd.Args[4:], []string{"-c", "check_for_update_on_startup=false"}) {
		t.Fatalf("unexpected direct app-server flags: %v", cmd.Args)
	}
}

func TestCodexNodeSeparatorStaysInLauncher(t *testing.T) {
	clearUnprotectedEnv(t)
	root := t.TempDir()
	cfg := bridge.SessionConfig{Env: []string{"HOME=" + root, "OPENAI_API_KEY=test-only"}}
	for _, launcher := range [][]string{
		{"--", "/opt/codex.js"},
		{"--no-warnings", "--", "/opt/codex.js"},
		{"-r", "setup", "--", "/opt/codex.js"},
		{"--require", "setup", "/opt/codex.js"},
	} {
		p := NewCodexAppServerProvider(StdioConfig{ProviderID: "codex", Binary: "/usr/bin/node",
			DefaultArgs: append(slices.Clone(launcher), "--", "prompt", "--")})
		app, tui, err := p.launchCommands(t.Context(), cfg, "unix:///test.sock")
		if err != nil {
			t.Fatal(err)
		}
		wantTUI := append(slices.Clone(launcher), "-c", "check_for_update_on_startup=false", "--", "prompt", "--")
		wantApp := append(slices.Clone(launcher), "app-server", "--listen", "unix:///test.sock", "-c", "check_for_update_on_startup=false")
		if !slices.Equal(tui.Args[1:], wantTUI) || !slices.Equal(app.Args[1:], wantApp) {
			t.Fatalf("launcher %v: TUI %v, companion %v", launcher, tui.Args, app.Args)
		}
	}
}
