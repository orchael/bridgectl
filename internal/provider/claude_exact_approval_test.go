package provider

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/claudehooks"
	"github.com/stretchr/testify/require"
)

func TestClaudeExactApprovalsRequireBothGatesAtLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, remote, exact string
		enabled             bool
	}{
		{"default", "", "", false},
		{"disabled", "0", "1", false},
		{"explicit only", "1", "true", false},
		{"enabled", "", "1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(ClaudeRemoteApprovalEnv, tc.remote)
			t.Setenv("BRIDGECTL_CLAUDE_EXACT_APPROVALS", tc.exact)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			p := NewClaudeHooksProvider(StdioConfig{ProviderID: "claude", Binary: "/bin/cat"})
			_, err := p.BuildCommand(ctx, bridge.SessionConfig{SessionID: "s", RepoPath: t.TempDir()})
			require.NoError(t, err)
			p.mu.Lock()
			o := p.sessions["s"]
			p.mu.Unlock()
			require.NotNil(t, o)
			// A child process cannot change the daemon's session-local grant.
			t.Setenv("BRIDGECTL_CLAUDE_EXACT_APPROVALS", "0")
			command := "git log -- " + strings.Repeat("long-path/", 30)
			data, err := json.Marshal(map[string]any{
				"session_id": "native", "hook_event_name": "PermissionRequest", "tool_name": "Bash",
				"cwd": "/repo", "tool_input": map[string]string{"command": command},
			})
			require.NoError(t, err)
			var out strings.Builder
			done := make(chan error, 1)
			go func() { done <- claudehooks.ReportTo(ctx, o.ConfigPath, strings.NewReader(string(data)), &out) }()
			select {
			case u := <-o.Updates:
				require.NotNil(t, u.Pending)
				require.Empty(t, u.Pending.Summary)
				require.False(t, u.Evidence.Capability.StructuredApprovalSupported)
			case <-ctx.Done():
				t.Fatal("no permission request")
			}
			if tc.enabled {
				pending, err := p.GetAgentPendingRequest("s")
				require.NoError(t, err)
				require.NotNil(t, pending)
				require.Equal(t, command, pending.Command)
				require.ErrorIs(t, p.DecideApproval(ctx, "s", pending.ID, "accept"), bridge.ErrRemoteResponseUnsupported)
				require.NoError(t, p.DecideExactApproval(ctx, "s", pending.ID, pending.Revision, pending.Digest, "reject"))
			} else {
				require.Nil(t, o.PendingExact("s"))
			}
			require.NoError(t, <-done)
			require.NoError(t, ctx.Err())
			if tc.enabled {
				require.Contains(t, out.String(), `"behavior":"deny"`)
			} else {
				require.Empty(t, out.String())
			}
		})
	}
}
