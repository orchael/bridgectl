package localserver

import (
	"context"
	"reflect"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/provider"
)

func TestCodexPermissionPresets(t *testing.T) {
	for _, tc := range []struct {
		id        string
		preset    string
		transport string
		want      []string
	}{
		{id: "codex", preset: "inherit", transport: "stdio"},
		{id: "codex-review", preset: "read-only", transport: "stdio", want: []string{
			"-c", `sandbox_mode="read-only"`, "-c", `approval_policy="never"`,
		}},
		{id: "codex-build", preset: "workspace-write", want: []string{
			"-c", `sandbox_mode="workspace-write"`, "-c", `approval_policy="on-request"`,
		}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Setenv("BRIDGE_CODEX_UNPROTECTED", "false")
			root := t.TempDir()
			sc := provider.StdioConfig{
				ProviderID:  tc.id,
				Binary:      "go",
				DefaultArgs: []string{"--", "prompt"},
			}
			p := codexSessionProvider(sc, tc.transport, tc.preset)
			if p.ID() != tc.id {
				t.Fatalf("provider ID = %q, want %q", p.ID(), tc.id)
			}
			launcher, structured := p.(*provider.CodexAppServerProvider)
			if structured != (tc.transport == "") {
				t.Fatalf("structured transport = %t", structured)
			}
			// Use the embedded provider to inspect launch arguments without a
			// live Codex executable or an account login.
			if structured {
				p = launcher.CodexProvider
			}
			cmd, err := p.BuildCommand(context.Background(), bridge.SessionConfig{
				RepoPath: root,
				Env:      []string{"HOME=" + root, "OPENAI_API_KEY=test-only"},
			})
			if err != nil {
				t.Fatal(err)
			}
			want := append(tc.want, "--", "prompt")
			if !reflect.DeepEqual(cmd.Args[1:], want) {
				t.Fatalf("launch args = %v, want %v", cmd.Args[1:], want)
			}
			if !reflect.DeepEqual(sc.DefaultArgs, []string{"--", "prompt"}) {
				t.Fatalf("configured arguments were mutated: %v", sc.DefaultArgs)
			}
		})
	}
}
