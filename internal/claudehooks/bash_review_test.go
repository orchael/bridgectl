package claudehooks

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/stretchr/testify/require"
)

func TestLongBashExactDecision(t *testing.T) {
	for _, test := range []string{"approve_once", "reject", "stdout failure", "new prompt", "local answer"} {
		t.Run(test, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			o, err := NewWithOptions(ctx, "/bin/bridgectl", Options{RemoteApproval: true, ExactApprovals: true})
			require.NoError(t, err)
			command := "git log -- " + strings.Repeat("a b ", 70)
			var out bytes.Buffer
			var stdout io.Writer = &out
			if test == "stdout failure" {
				stdout = failingWriter{}
			}
			helper, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			go func() {
				done <- ReportTo(helper, o.ConfigPath, strings.NewReader(permissionInput(command)), stdout)
			}()
			u := nextUpdate(t, o)
			require.NotNil(t, u.Pending)
			require.Empty(t, u.Pending.Summary)
			require.False(t, u.Evidence.Capability.StructuredApprovalSupported)
			require.False(t, u.Evidence.Capability.PendingSummarySupported)
			p := o.PendingExact("s")
			require.NotNil(t, p)
			require.Equal(t, u.Pending.ID, p.ID)
			require.Equal(t, command, p.Command)
			require.Equal(t, "/repo", p.WorkingDirectory)
			require.Equal(t, "push", p.Justification)
			require.Equal(t, "single_command", p.PermissionScope)
			require.Equal(t, []string{"approve_once", "reject"}, p.AvailableDecisions)
			require.Len(t, p.Digest, 64)

			require.ErrorIs(t, o.Decide(p.ID, "accept"), bridge.ErrRemoteResponseUnsupported)
			require.ErrorIs(t, o.Decide(p.ID, "cancel"), bridge.ErrRemoteResponseUnsupported)
			decide := func(choice string) error {
				return o.DecideExactApproval(ctx, "s", p.ID, p.Revision, p.Digest, choice)
			}
			require.ErrorIs(t, decide("always"), bridge.ErrInvalidResponse)
			require.ErrorIs(t, o.DecideExactApproval(ctx, "s", p.ID, p.Revision+1, p.Digest, "reject"), bridge.ErrStaleAgentRequest)
			require.ErrorIs(t, o.DecideExactApproval(ctx, "s", p.ID, p.Revision, "wrong", "approve_once"), bridge.ErrStaleAgentRequest)
			switch test {
			case "approve_once", "reject":
				require.NoError(t, decide(test))
				require.NoError(t, <-done)
				if test == "reject" {
					require.Contains(t, out.String(), `"behavior":"deny"`)
					require.Contains(t, out.String(), `"interrupt":true`)
				} else {
					require.Contains(t, out.String(), `"behavior":"allow"`)
				}
				require.NotContains(t, out.String(), "updatedPermissions")
			case "stdout failure":
				require.Error(t, decide("approve_once"))
				require.Error(t, <-done)
			case "new prompt":
				input := `{"session_id":"s","hook_event_name":"UserPromptSubmit","prompt":"next"}`
				require.NoError(t, Report(ctx, o.ConfigPath, strings.NewReader(input)))
				require.NoError(t, <-done)
				require.Empty(t, out.String())
			case "local answer":
				stop()
				require.NoError(t, <-done)
				require.Eventually(t, func() bool { return o.PendingExact("s") == nil }, 2*time.Second, 10*time.Millisecond)
				require.Empty(t, out.String())
			}
			require.Nil(t, o.PendingExact("s"))
			require.ErrorIs(t, decide("approve_once"), bridge.ErrStaleAgentRequest)
		})
	}
}

func TestExactBashEscapedPermissionRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	o, err := NewWithOptions(ctx, "/bin/bridgectl", Options{RemoteApproval: true, ExactApprovals: true})
	require.NoError(t, err)

	// Claude can send literal HTML characters. The marshaled /permission
	// request exceeds 64 KiB even though the incoming frame is under 12 KiB.
	command := "printf '%s' '" + strings.Repeat("<>&", 2726) + "'"
	require.Len(t, command, 8192)
	cwd := "/" + strings.Repeat("&", 2047)
	description := strings.Repeat(">", 512)
	input := `{"session_id":"s","hook_event_name":"PermissionRequest","tool_name":"Bash",` +
		`"reason":"` + strings.Repeat("<", 1000) + `","cwd":"` + cwd + `",` +
		`"tool_input":{"command":"` + command + `","description":"` + description + `"}}`
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- ReportTo(ctx, o.ConfigPath, strings.NewReader(input), &out)
	}()
	require.NotNil(t, nextUpdate(t, o).Pending)
	p := o.PendingExact("s")
	require.NotNil(t, p)
	require.Equal(t, command, p.Command)
	require.Equal(t, cwd, p.WorkingDirectory)
	require.Equal(t, description, p.Justification)
	require.NoError(t, o.DecideExactApproval(ctx, "s", p.ID, p.Revision, p.Digest, "approve_once"))
	require.NoError(t, <-done)
	require.Contains(t, out.String(), `"behavior":"allow"`)
	require.Nil(t, o.PendingExact("s"))
}

func TestLongBashRequiresExactSafeFields(t *testing.T) {
	command := strings.Repeat("x", 201)
	base := permissionInput(command)
	for name, input := range map[string]string{
		"control":      permissionInput(command + "\nls"),
		"bidi":         permissionInput(command + "\u202e"),
		"separator":    permissionInput(command + "\u2028"),
		"redacted":     permissionInput(command + " password=example-secret"),
		"oversized":    permissionInput(strings.Repeat("x", 8193)),
		"relative cwd": strings.Replace(base, "/repo", "repo", 1),
		"extra field":  strings.Replace(base, `"command":`, `"dangerouslyDisableSandbox":true,"command":`, 1),
		"duplicate":    strings.Replace(base, `"command":`, `"command":"other","command":`, 1),
		"case alias":   strings.Replace(base, `"cwd":`, `"CWD":"/other","cwd":`, 1),
		"description":  strings.Replace(base, `"push"`, `"a\tb"`, 1),
		"subagent":     strings.Replace(base, `"cwd":`, `"agent_id":"other","cwd":`, 1),
		"metadata":     strings.Replace(base, `"cwd":`, `"reason":"`+strings.Repeat("<", 1400)+`","cwd":`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			o, err := NewWithOptions(ctx, "/bin/bridgectl", Options{RemoteApproval: true, ExactApprovals: true})
			require.NoError(t, err)
			var out bytes.Buffer
			require.NoError(t, ReportTo(ctx, o.ConfigPath, strings.NewReader(input), &out))
			require.NoError(t, ctx.Err())
			require.Empty(t, out.String())
			require.Nil(t, o.PendingExact("s"))
			u := nextUpdate(t, o)
			require.NotNil(t, u.Pending)
			require.Empty(t, u.Pending.Summary)
			require.False(t, u.Evidence.Capability.StructuredApprovalSupported)
		})
	}
}

func TestBashReceiverSummaryBoundary(t *testing.T) {
	prefix := "Run once in /repo: "
	r := permissionRequest{Cwd: "/repo", Command: strings.Repeat("x", 200-len(prefix))}
	r.Summary = prefix + r.Command
	require.True(t, r.validBash(false))
	require.True(t, r.validBash(true))
	r.Command += "x"
	require.False(t, r.validBash(true)) // no truncated summary
	r.Summary = ""
	require.False(t, r.validBash(false))
	require.True(t, r.validBash(true))
	r.Command = strings.Repeat("x", 8192)
	require.True(t, r.validBash(true))
	r.Command += "x"
	require.False(t, r.validBash(true))
}
