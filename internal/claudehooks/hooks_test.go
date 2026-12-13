package claudehooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestStopFinalMessageOmissionBoundary(t *testing.T) {
	for _, size := range []int{2048, 2049} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			o, err := New(ctx, "/bin/bridgectl")
			if err != nil {
				t.Fatal(err)
			}
			original := strings.Repeat("a", size)
			raw, _ := json.Marshal(map[string]string{"session_id": "s", "hook_event_name": "Stop", "last_assistant_message": original})
			if err := ReportTo(ctx, o.ConfigPath, strings.NewReader(string(raw)), io.Discard); err != nil {
				t.Fatal(err)
			}
			got := nextUpdate(t, o).Evidence.FinalMessage
			want := original
			if size > 2048 {
				want = "[final answer omitted: exceeds size limit]"
			}
			if got != want {
				t.Fatalf("final message size %d = %q", size, got)
			}
		})
	}
}

// Session reporting must work locally without enrollment or telemetry.
func TestHookReportingLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o, err := New(ctx, "/path with spaces/bridgectl")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		event, tool, id string
		state           bridge.InteractionStateValue
	}{
		{"SessionStart", "", "", bridge.InteractionIdle},
		{"UserPromptSubmit", "", "", bridge.InteractionWorking},
		{"PreToolUse", "AskUserQuestion", "question-1", bridge.InteractionWaitingForInput},
		{"PostToolUse", "AskUserQuestion", "question-1", bridge.InteractionWorking},
		{"PermissionRequest", "Bash", "tool-2", bridge.InteractionWaitingForApproval},
		{"PostToolUseFailure", "Bash", "tool-2", bridge.InteractionWorking},
		{"Interrupt", "", "", bridge.InteractionIdle},
		{"UserPromptSubmit", "", "", bridge.InteractionWorking},
		{"Stop", "", "", bridge.InteractionIdle},
		{"SessionEnd", "", "", bridge.InteractionUnknown},
	} {
		payload, _ := json.Marshal(map[string]string{"session_id": "native-session", "hook_event_name": step.event, "tool_name": step.tool, "tool_use_id": step.id, "prompt": "private prompt", "last_assistant_message": "private answer"})
		if err := Report(ctx, o.ConfigPath, strings.NewReader(string(payload))); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-o.Updates:
			if got.State != step.state {
				t.Fatalf("%s: state = %s, want %s", step.event, got.State, step.state)
			}
			if got.Evidence.Source != "claude-hooks" || !got.Evidence.Capability.InteractionStateSupported {
				t.Fatalf("missing evidence: %+v", got)
			}
			if got.Evidence.Capability.RemoteResponseSupported || got.Evidence.Capability.StructuredApprovalSupported {
				t.Fatal("observer advertised response capability")
			}
			if step.state == bridge.InteractionWaitingForInput || step.state == bridge.InteractionWaitingForApproval {
				if got.Pending == nil || got.Pending.ID == "" || got.Pending.Summary != "" {
					t.Fatalf("unsafe or missing pending identity: %+v", got.Pending)
				}
			} else if got.Pending != nil {
				t.Fatalf("stale request: %+v", got.Pending)
			}
		case <-time.After(time.Second):
			t.Fatalf("no update for %s", step.event)
		}
	}
	settings, err := os.ReadFile(o.SettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(settings), "private") || !strings.Contains(string(settings), "report-claude-hook") {
		t.Fatalf("invalid settings")
	}
	cancel()
	select {
	case <-o.Done:
	case <-time.After(time.Second):
		t.Fatal("observer did not stop")
	}
	if _, err := os.Stat(o.SettingsPath); !os.IsNotExist(err) {
		t.Fatalf("settings not cleaned up: %v", err)
	}
}

func TestConcurrentRequestsAndStaleEvents(t *testing.T) {
	s := &state{pending: map[string]pending{}, tools: map[string]string{}}
	apply := func(name, tool, id, agent string) bridge.Interaction {
		t.Helper()
		got, ok := s.apply(Event{SessionID: "s", Name: name, Tool: tool, ToolID: id, AgentID: agent})
		if !ok {
			t.Fatalf("ignored %s", name)
		}
		return got
	}
	apply("SessionStart", "", "", "")
	apply("PreToolUse", "Bash", "one", "")
	// Claude's PermissionRequest omits tool_use_id; correlate the preceding call.
	first := apply("PermissionRequest", "Bash", "", "")
	if repeated := apply("PermissionRequest", "Bash", "", ""); repeated.Pending.ID != first.Pending.ID {
		t.Fatal("request identity changed on duplicate")
	}
	apply("PreToolUse", "Read", "two", "child")
	if got := apply("PostToolUse", "Read", "two", "child"); got.State != bridge.InteractionWaitingForApproval {
		t.Fatal("unrelated subagent cleared approval")
	}
	if got := apply("SubagentStop", "", "", "child"); got.Pending.ID != first.Pending.ID {
		t.Fatal("subagent stop cleared parent request")
	}
	if got := apply("PostToolUseFailure", "Bash", "one", ""); got.State != bridge.InteractionWorking || got.Pending != nil {
		t.Fatal("denial did not clear request")
	}
	_, _ = s.apply(Event{SessionID: "s", Name: "UserPromptSubmit", PromptID: "new"})
	if _, ok := s.apply(Event{SessionID: "s", Name: "Stop", PromptID: "old"}); ok {
		t.Fatal("old turn overwrote current state")
	}
	if _, ok := s.apply(Event{SessionID: "other", Name: "Stop"}); ok {
		t.Fatal("another session overwrote current state")
	}
	if got := apply("Stop", "", "", ""); got.State != bridge.InteractionIdle {
		t.Fatal("completed turn is not idle")
	}
	_, _ = s.apply(Event{SessionID: "s", Name: "UserPromptSubmit", PromptID: "remote", ProviderPromptID: "native"})
	if _, ok := s.apply(Event{SessionID: "s", Name: "Stop", ProviderPromptID: "stale"}); ok {
		t.Fatal("stale provider prompt overwrote current turn")
	}
	if got, ok := s.apply(Event{SessionID: "s", Name: "Stop", ProviderPromptID: "native"}); !ok || got.State != bridge.InteractionIdle {
		t.Fatalf("matching provider prompt did not complete: %+v, %t", got, ok)
	}
	if got, ok := s.apply(Event{SessionID: "s", Name: "Notification", Notification: "idle_prompt"}); !ok || got.Pending != nil || got.State != bridge.InteractionIdle {
		t.Fatal("idle notification fabricated input request")
	}
}

func TestElicitationAndResume(t *testing.T) {
	s := &state{pending: map[string]pending{}, tools: map[string]string{}}
	_, _ = s.apply(Event{SessionID: "s", Name: "SessionStart"})
	got, _ := s.apply(Event{SessionID: "s", Name: "Elicitation", Server: "private-server", ElicitationID: "e1"})
	if got.State != bridge.InteractionWaitingForInput || strings.Contains(got.Pending.ID, "private-server") {
		t.Fatalf("bad elicitation: %+v", got)
	}
	got, _ = s.apply(Event{SessionID: "s", Name: "ElicitationResult", Server: "private-server", ElicitationID: "e1"})
	if got.Pending != nil || got.State != bridge.InteractionWorking {
		t.Fatal("elicitation unresolved")
	}
	got, _ = s.apply(Event{SessionID: "resumed", Name: "SessionStart", Source: "resume"})
	if got.Pending != nil || got.State != bridge.InteractionIdle {
		t.Fatal("resume retained old state")
	}
	if _, ok := s.apply(Event{SessionID: "s", Name: "PermissionRequest", Tool: "Bash"}); ok {
		t.Fatal("previous native session overwrote resumed state")
	}
}

func TestParallelToolsCorrelatePermissionWithoutToolID(t *testing.T) {
	s := &state{pending: map[string]pending{}, tools: map[string]string{}}
	_, _ = s.apply(Event{SessionID: "s", Name: "SessionStart"})
	_, _ = s.apply(Event{SessionID: "s", Name: "PreToolUse", Tool: "Bash", ToolID: "first", ToolKey: "first-input"})
	_, _ = s.apply(Event{SessionID: "s", Name: "PreToolUse", Tool: "Bash", ToolID: "second", ToolKey: "second-input"})
	_, _ = s.apply(Event{SessionID: "s", Name: "PermissionRequest", Tool: "Bash", ToolKey: "first-input"})
	got, _ := s.apply(Event{SessionID: "s", Name: "PostToolUse", Tool: "Bash", ToolID: "second", ToolKey: "second-input"})
	if got.State != bridge.InteractionWaitingForApproval {
		t.Fatal("unrelated Bash completion cleared first approval")
	}
	got, _ = s.apply(Event{SessionID: "s", Name: "PostToolUseFailure", Tool: "Bash", ToolID: "first", ToolKey: "first-input"})
	if got.Pending != nil || got.State != bridge.InteractionWorking {
		t.Fatal("matching completion left approval pending")
	}
}

func TestHookTransportPrivacyAndAuthentication(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o, err := New(ctx, "bridgectl")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(o.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg clientConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{o.ConfigPath, o.SettingsPath} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("unsafe permissions: %v", err)
		}
	}
	resp, err := http.Post(cfg.URL, "application/json", strings.NewReader(`{"session_id":"s","hook_event_name":"Stop"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatal("unauthenticated hook accepted")
	}
	select {
	case <-o.Updates:
		t.Fatal("unauthenticated hook changed state")
	default:
	}
	var received string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = string(body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	configPath := filepath.Join(t.TempDir(), "client.json")
	data, _ = json.Marshal(clientConfig{URL: server.URL + "/event", Token: "test-only"})
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Report(ctx, configPath, strings.NewReader(`{"session_id":"s","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"private command"},"transcript_path":"/private/path","prompt":"private prompt"}`)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(received, "private") || strings.Contains(received, "tool_input") {
		t.Fatal("private hook content left helper")
	}
	if err := Report(ctx, configPath, strings.NewReader(`{invalid`)); err == nil {
		t.Fatal("malformed hook accepted")
	}
	data, _ = json.Marshal(clientConfig{URL: "https://example.com/event", Token: "test-only"})
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Report(ctx, configPath, strings.NewReader(`{}`)); err == nil {
		t.Fatal("nonlocal receiver accepted")
	}
}

func TestRemotePromptGuardBlocksMismatchBeforeModelExecution(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o, err := New(ctx, "bridgectl")
	if err != nil {
		t.Fatal(err)
	}
	if err := o.ArmPrompt("remote-1", "Reply with BLUE"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := ReportTo(ctx, o.ConfigPath, strings.NewReader(`{"session_id":"claude-session","hook_event_name":"UserPromptSubmit","prompt":"Reply with BLUE"}`), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("matching prompt emitted hook output: %q", out.String())
	}
	select {
	case event := <-o.Updates:
		if event.Evidence.Signal != "UserPromptSubmit" || !event.Evidence.PromptVerified || event.State != bridge.InteractionWorking {
			t.Fatalf("matching hook = %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("matching hook was not observed")
	}
	if err := o.ArmPrompt("remote-2", "Reply with GREEN"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := ReportTo(ctx, o.ConfigPath, strings.NewReader(`{"session_id":"claude-session","hook_event_name":"UserPromptSubmit","prompt":"Reply with GREEX"}`), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"decision":"block"`) || strings.Contains(out.String(), "GREEX") {
		t.Fatalf("mismatch did not produce a redacted block: %q", out.String())
	}
	select {
	case event := <-o.Updates:
		if event.Evidence.Signal != "PromptRejected" || event.State != bridge.InteractionIdle {
			t.Fatalf("rejected hook = %+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("mismatched hook was not observed")
	}
	// A subsequent local submission is not subject to the consumed remote guard.
	out.Reset()
	if err := ReportTo(ctx, o.ConfigPath, strings.NewReader(`{"session_id":"claude-session","hook_event_name":"UserPromptSubmit","prompt":"Local text"}`), &out); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatal("local prompt was blocked")
	}
}

func TestNormalizedSubmittedPromptOnlyRemovesDocumentedOuterFrame(t *testing.T) {
	for _, tc := range []struct {
		input, want, form string
	}{
		{"first\nsecond", "first\nsecond", "raw"},
		{`<pasted_content id="abc-123">` + "\nfirst\nsecond\n</pasted_content>", "first\nsecond", "pasted_content"},
		{"\n\n" + `<pasted_content id="1234">` + "\nfirst\nsecond\n</pasted_content id=\"1234\">\n", "first\nsecond", "pasted_content"},
		{`<pasted_content id="bad id">` + "\nfirst\n</pasted_content>", `<pasted_content id="bad id">` + "\nfirst\n</pasted_content>", "pasted_unrecognized"},
		{`<pasted_content id="abc">` + "\nfirst\n</pasted_content>\nextra", `<pasted_content id="abc">` + "\nfirst\n</pasted_content>\nextra", "pasted_unrecognized"},
	} {
		got, form := normalizedSubmittedPrompt(tc.input)
		if got != tc.want || !strings.HasPrefix(form, tc.form) {
			t.Fatalf("form %q normalized to %q/%q", tc.form, got, form)
		}
	}
}

func TestPromptVerifierFailureBlocksOnSupportedClaudeVersions(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o, err := NewWithOptions(ctx, "bridgectl", Options{BlockPromptFailure: true, EnableInterrupt: true})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(o.SettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct {
				OnFailure string `json:"onFailure"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	if settings.Hooks["UserPromptSubmit"][0].Hooks[0].OnFailure != "block" || len(settings.Hooks["Interrupt"]) != 1 {
		t.Fatal("supported Claude hook safeguards were not configured")
	}
}

// TestPendingKindIsClassifiedFromToolName covers the fixed-vocabulary kind
// derived from the structured tool name, never from tool input or text.
func TestPendingKindIsClassifiedFromToolName(t *testing.T) {
	cases := map[string]bridge.PendingRequestKind{
		"Bash": bridge.PendingKindCommand, "Edit": bridge.PendingKindFileChange, "Write": bridge.PendingKindFileChange,
		"AskUserQuestion": bridge.PendingKindQuestion, "WebFetch": bridge.PendingKindTool, "": bridge.PendingKindOther,
	}
	for tool, want := range cases {
		s := &state{pending: map[string]pending{}, tools: map[string]string{}}
		if _, ok := s.apply(Event{SessionID: "s", Name: "SessionStart"}); !ok {
			t.Fatal("SessionStart ignored")
		}
		got, ok := s.apply(Event{SessionID: "s", Name: "PermissionRequest", Tool: tool})
		if !ok || got.Pending == nil {
			t.Fatalf("%q: no pending request", tool)
		}
		if got.Pending.Kind != want {
			t.Errorf("tool %q: kind = %q, want %q", tool, got.Pending.Kind, want)
		}
	}
}
