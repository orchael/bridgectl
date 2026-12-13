package provider

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/claudehooks"
)

func TestClaudeProviderPreservesSettingsAndCleansUp(t *testing.T) {
	repo := t.TempDir()
	original := `{"model":"test-model","permissions":{"defaultMode":"plan"},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo existing-hook"}]}]}}`
	userPath := filepath.Join(repo, "custom.json")
	if err := os.WriteFile(userPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	p := NewClaudeHooksProvider(StdioConfig{ProviderID: "claude", Binary: "/bin/cat", DefaultArgs: []string{"--settings", "custom.json", "--verbose"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd, err := p.BuildCommand(ctx, bridge.SessionConfig{SessionID: "s", RepoPath: repo})
	if err != nil {
		t.Fatal(err)
	}
	settingsPath := cmd.Args[len(cmd.Args)-1]
	data, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	if string(settings["model"]) != `"test-model"` || !strings.Contains(string(data), "existing-hook") || !strings.Contains(string(data), "report-claude-hook") {
		t.Fatal("lost user settings/hooks")
	}
	if data, err := os.ReadFile(userPath); err != nil || string(data) != original {
		t.Fatal("changed user's settings file")
	}
	if _, err := p.WatchInteraction(ctx, "s", bridge.SessionConfig{}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.WatchInteraction(ctx, "missing", bridge.SessionConfig{}); err == nil {
		t.Fatal("missing observer accepted")
	}
	p.mu.Lock()
	o := p.sessions["s"]
	p.mu.Unlock()
	cancel()
	select {
	case <-o.Done:
	case <-time.After(time.Second):
		t.Fatal("observer not cleaned up")
	}
	if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
		t.Fatal("private settings retained")
	}
}

func TestClaudeSettingsBeforePositionalDelimiter(t *testing.T) {
	settings := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(settings, []byte(`{"hooks":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := mergeClaudeSettings([]string{"claude", "--verbose", "--", "--settings=this is prompt text"}, settings, ".")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"claude", "--verbose", "--settings", settings, "--", "--settings=this is prompt text"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("args=%v, want %v", got, want)
	}
}

var _ bridge.PendingApprovalResponder = (*ClaudeHooksProvider)(nil)

// Remote approval is available to ordinary sessions and can be disabled.
func TestClaudeRemoteApprovalConfiguration(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		if enabled {
			t.Setenv(ClaudeRemoteApprovalEnv, "1")
		} else {
			t.Setenv(ClaudeRemoteApprovalEnv, "0")
		}
		p := NewClaudeHooksProvider(StdioConfig{ProviderID: "claude", Binary: "/bin/cat"})
		ctx, cancel := context.WithCancel(context.Background())
		cmd, err := p.BuildCommand(ctx, bridge.SessionConfig{SessionID: "s", RepoPath: t.TempDir()})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		data, err := os.ReadFile(cmd.Args[len(cmd.Args)-1])
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		long := strings.Contains(string(data), `"timeout":300`)
		if long != enabled {
			cancel()
			t.Fatalf("enabled=%v but long PermissionRequest timeout=%v", enabled, long)
		}
		if !strings.Contains(string(data), `"promptSuggestionEnabled":false`) {
			t.Fatal("managed Claude composer suggestions were not disabled")
		}
		caps := p.AgentControlCapabilities("s")
		if caps.StructuredApprovalSupported != enabled || caps.StructuredQuestionsSupported != enabled || caps.StructuredPromptSupported || caps.TurnInterruptionSupported || caps.RemoteResponseSupported != enabled || caps.PendingSummarySupported != enabled {
			t.Fatalf("enabled=%v capabilities=%+v", enabled, caps)
		}
		if err := p.DecideApproval(ctx, "s", "nothing-waiting", "accept"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
			cancel()
			t.Fatalf("decision without a waiting request: %v", err)
		}
		if err := p.DecideApproval(ctx, "missing", "x", "accept"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
			cancel()
			t.Fatalf("decision for unknown session: %v", err)
		}
		cancel()
		p.mu.Lock()
		o := p.sessions["s"]
		p.mu.Unlock()
		if o != nil {
			<-o.Done
		}
		if caps := p.AgentControlCapabilities("s"); caps.StructuredApprovalSupported || caps.StructuredPromptSupported {
			t.Fatalf("stopped observer advertised approval: %+v", caps)
		}
	}
}

func TestClaudeRemotePromptRequiresBlockingHookAndSessionHandshake(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("version probe fixture uses a POSIX script")
	}
	for _, tc := range []struct {
		name    string
		version string
		node    bool
		want    bool
	}{
		{name: "older", version: "2.1.126", want: false},
		{name: "supported", version: "2.1.341", want: true},
		{name: "unrecognized", version: "unknown", want: false},
		{name: "node launcher older Claude", version: "2.1.126", node: true, want: false},
		{name: "node launcher supported Claude", version: "2.1.341", node: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoDir := t.TempDir()
			binary := filepath.Join(t.TempDir(), "claude-version")
			body := "#!/bin/sh\necho '" + tc.version + " (Claude Code)'\n"
			var args []string
			if tc.node {
				binary = filepath.Join(t.TempDir(), "node")
				body = "#!/bin/sh\nif [ \"$1\" = '--version' ]; then echo 'v24.0.0'; elif [ -f \"$1\" ] && [ \"$2\" = '--version' ]; then echo '" + tc.version + " (Claude Code)'; else exit 2; fi\n"
				args = []string{"cli.js"}
				if err := os.WriteFile(filepath.Join(repoDir, "cli.js"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(binary, []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
			p := NewClaudeHooksProvider(StdioConfig{ProviderID: "claude", Binary: binary, DefaultArgs: args})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cmd, err := p.BuildCommand(ctx, bridge.SessionConfig{SessionID: "s", RepoPath: repoDir})
			if err != nil {
				t.Fatal(err)
			}
			settingsPath := cmd.Args[len(cmd.Args)-1]
			if p.TerminalControlEnabled("s") || p.AgentControlCapabilities("s").StructuredPromptSupported {
				t.Fatal("remote prompt advertised before session hook handshake")
			}
			p.mu.Lock()
			o := p.sessions["s"]
			command := p.promptCommand["s"]
			p.mu.Unlock()
			if got := blockingPromptHookInstalled(settingsPath, command); got != tc.want {
				t.Fatalf("blocking hook installed=%t, want %t", got, tc.want)
			}
			if err := claudehooks.Report(ctx, o.ConfigPath, strings.NewReader(`{"session_id":"native-session","hook_event_name":"SessionStart"}`)); err != nil {
				t.Fatal(err)
			}
			if got := p.TerminalControlEnabled("s"); got != tc.want {
				t.Fatalf("remote prompt enabled=%t after handshake, want %t", got, tc.want)
			}
			caps := p.AgentControlCapabilities("s")
			if caps.StructuredPromptSupported != tc.want || caps.TurnInterruptionSupported != tc.want {
				t.Fatalf("unsafe capabilities: %+v", caps)
			}
			if tc.want {
				original, err := os.ReadFile(settingsPath)
				if err != nil {
					t.Fatal(err)
				}
				modified := strings.Replace(string(original), command, command+"; true", 1)
				if modified == string(original) {
					t.Fatal("generated command was not found in merged settings")
				}
				if err := os.WriteFile(settingsPath, []byte(modified), 0o600); err != nil {
					t.Fatal(err)
				}
				if p.TerminalControlEnabled("s") {
					t.Fatal("remote prompt stayed enabled after verifier command changed")
				}
				if err := os.WriteFile(settingsPath, []byte(`{"hooks":{}}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if p.TerminalControlEnabled("s") || p.AgentControlCapabilities("s").StructuredPromptSupported {
					t.Fatal("remote prompt stayed enabled after blocking hook removal")
				}
			}
		})
	}
}

// Bosun review: exercise the provider's DecideApproval path end to end with a
// waiting hook helper, not just Observer.Decide. The Supervisor gate that lets
// approvals through while a terminal writer is attached is covered by
// bridge.TestMAR66ApprovalOwnership/writer.
func TestClaudeRemoteApprovalThroughProvider(t *testing.T) {
	t.Setenv(ClaudeRemoteApprovalEnv, "1")
	p := NewClaudeHooksProvider(StdioConfig{ProviderID: "claude", Binary: "/bin/cat"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := p.BuildCommand(ctx, bridge.SessionConfig{SessionID: "s", RepoPath: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	updates, err := p.WatchInteraction(ctx, "s", bridge.SessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	configPath := p.sessions["s"].ConfigPath
	p.mu.Unlock()
	input := `{"session_id":"n","hook_event_name":"PermissionRequest","tool_name":"Bash","cwd":"/repo","tool_input":{"command":"git push"}}`
	var out strings.Builder
	done := make(chan error, 1)
	go func() { done <- claudehooks.ReportTo(ctx, configPath, strings.NewReader(input), &out) }()
	var pendingID string
	select {
	case u := <-updates:
		if !u.Evidence.Capability.StructuredApprovalSupported || u.Pending == nil {
			t.Fatalf("not actionable: %+v", u)
		}
		pendingID = u.Pending.ID
	case <-time.After(2 * time.Second):
		t.Fatal("no update")
	}
	pending, err := p.GetAgentPendingRequest("s")
	if err != nil || pending == nil || pending.ID != pendingID || pending.Command != "git push" || pending.WorkingDirectory != "/repo" || pending.Revision != 1 || len(pending.Digest) != 64 {
		t.Fatalf("exact pending = %+v, %v", pending, err)
	}
	if err := p.DecideExactApproval(ctx, "s", pendingID, pending.Revision, strings.Repeat("0", 64), "approve_once"); !errors.Is(err, bridge.ErrStaleAgentRequest) {
		t.Fatalf("modified request accepted: %v", err)
	}
	if err := p.DecideExactApproval(ctx, "s", pendingID, pending.Revision, pending.Digest, "approve_once"); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"behavior":"allow"`) {
		t.Fatalf("hook output %q", out.String())
	}
	if err := p.DecideExactApproval(ctx, "s", pendingID, pending.Revision, pending.Digest, "approve_once"); !errors.Is(err, bridge.ErrStaleAgentRequest) {
		t.Fatalf("duplicate request: %v", err)
	}
}
