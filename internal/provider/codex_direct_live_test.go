package provider

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/orchael/bridgectl/internal/bridge"
)

func TestIssue361RealCodexDirectApproval(t *testing.T) {
	if os.Getenv("AGENT361_DIRECT_LIVE") != "1" {
		t.Skip("set AGENT361_DIRECT_LIVE=1 for authenticated Codex direct app-server smoke")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	auth, err := resolveCodexAuth(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	seed := auth.seed
	if len(seed) == 0 {
		seed, err = os.ReadFile(filepath.Join(auth.home, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), seed, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	p := NewCodexDirectProvider(StdioConfig{ProviderID: "codex", Binary: "codex", StartupProbe: "none", DefaultArgs: []string{"--sandbox", "read-only", "--ask-for-approval", "on-request", "-c", "check_for_update_on_startup=false"}})
	cfg := bridge.SessionConfig{SessionID: "issue361-direct-live", RepoPath: t.TempDir(), Options: map[string]string{"provider": "codex", "execution_mode": "structured"}}
	cmd, err := p.BuildCommand(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = terminal.Close() }()
	defer func() { cancel(); _ = cmd.Wait() }()
	go func() { _, _ = io.Copy(io.Discard, terminal) }()
	updates, err := p.WatchInteraction(ctx, cfg.SessionID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case state := <-updates:
			if state.State == bridge.InteractionIdle {
				goto ready
			}
		case <-ctx.Done():
			t.Fatal("Codex direct thread did not become ready")
		}
	}
ready:
	if caps := p.AgentControlCapabilities(cfg.SessionID); !caps.StructuredPromptSupported {
		t.Fatalf("capabilities: %+v", caps)
	}
	events := make(chan bridge.AgentEvent, 128)
	p.SetAgentEventSink(cfg.SessionID, func(event bridge.AgentEvent) error { events <- event; return nil })
	started, err := p.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: cfg.SessionID, PromptID: "prompt", TaskID: "task", Content: "For the approval acceptance test, call exec_command with cmd exactly python3 -c 'print(\"BLUE\")', sandbox_permissions require_escalated, and justification May I run this read-only Python check? Wait for approval. Do not inspect files or use any other command. Briefly report the result and stop."})
	if err != nil || !started.ProviderAcknowledged || started.TurnID == "" {
		t.Fatalf("turn/start = %+v %v", started, err)
	}
	for {
		pending, err := p.GetAgentPendingRequest(cfg.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if pending != nil && pending.Type == bridge.PendingRequestApproval {
			t.Logf("approval request: id=%s command=%q cwd=%q decisions=%v", pending.ID, pending.Command, pending.WorkingDirectory, pending.AvailableDecisions)
			if pending.Command == "" || pending.Digest == "" {
				t.Fatal("approval lacks exact operation")
			}
			decision := "reject"
			if os.Getenv("AGENT361_DIRECT_DECISION") == "approve_once" {
				decision = "approve_once"
			}
			if err := p.DecideExactApproval(ctx, cfg.SessionID, pending.ID, pending.Revision, pending.Digest, decision); err != nil {
				t.Fatalf("%s exact request: %v", decision, err)
			}
			t.Logf("delivered exact %s decision for request %s", decision, pending.ID)
			acknowledged, completed, commandCompleted := false, false, false
			for !acknowledged || (decision == "approve_once" && (!completed || !commandCompleted)) {
				select {
				case event := <-events:
					if event.Type == "response.acknowledged" && event.RequestID == pending.ID {
						acknowledged = true
					}
					if event.Type == "tool.completed" && event.Payload["kind"] == "commandExecution" {
						commandCompleted = true
					}
					if event.Type == "turn.completed" && event.TurnID == started.TurnID {
						completed = true
					}
					if event.Type == "turn.failed" && event.TurnID == started.TurnID && decision == "approve_once" {
						t.Fatal("approved turn failed")
					}
				case <-ctx.Done():
					t.Fatalf("decision outcome missing: acknowledged=%t commandCompleted=%t turnCompleted=%t", acknowledged, commandCompleted, completed)
				}
			}
			t.Logf("provider acknowledged %s; commandCompleted=%t turnCompleted=%t", decision, commandCompleted, completed)
			return
		}
		if window, err := p.ObserveActivity(cfg.SessionID, 0, 128, 32768); err == nil {
			for _, event := range window.Events {
				if event.Kind == "outcome" || event.Kind == "result" {
					t.Fatalf("turn ended without approval: %+v", window.Events)
				}
			}
		}
		select {
		case <-ctx.Done():
			window, _ := p.ObserveActivity(cfg.SessionID, 0, 128, 32768)
			t.Fatalf("no Python approval request observed; activity=%+v", window.Events)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func TestIssue361RealCodexDirectQuestion(t *testing.T) {
	if os.Getenv("AGENT361_DIRECT_QUESTION_LIVE") != "1" {
		t.Skip("set AGENT361_DIRECT_QUESTION_LIVE=1 for authenticated Codex question smoke")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	auth, err := resolveCodexAuth(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	seed := auth.seed
	if len(seed) == 0 {
		seed, err = os.ReadFile(filepath.Join(auth.home, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), seed, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", home)
	p := NewCodexDirectProvider(StdioConfig{ProviderID: "codex", Binary: "codex", StartupProbe: "none", DefaultArgs: []string{"--sandbox", "read-only", "--ask-for-approval", "on-request", "--enable", "default_mode_request_user_input", "-c", "check_for_update_on_startup=false"}})
	cfg := bridge.SessionConfig{SessionID: "issue361-question-live", RepoPath: t.TempDir(), Options: map[string]string{"provider": "codex", "execution_mode": "structured"}}
	cmd, err := p.BuildCommand(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = terminal.Close(); cancel(); _ = cmd.Wait() }()
	go func() { _, _ = io.Copy(io.Discard, terminal) }()
	updates, err := p.WatchInteraction(ctx, cfg.SessionID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case state := <-updates:
			if state.State == bridge.InteractionIdle {
				goto ready
			}
		case <-ctx.Done():
			t.Fatal("Codex direct question thread did not become ready")
		}
	}
ready:
	if caps := p.AgentControlCapabilities(cfg.SessionID); !caps.StructuredQuestionsSupported {
		t.Fatalf("explicit question feature not advertised: %+v", caps)
	}
	events := make(chan bridge.AgentEvent, 256)
	p.SetAgentEventSink(cfg.SessionID, func(event bridge.AgentEvent) error { events <- event; return nil })
	started, err := p.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: cfg.SessionID, PromptID: "question", TaskID: "task", Content: "Use request_user_input to ask exactly one non-secret single-choice question: Which color should I report, BLUE or GREEN? Wait for my answer, then state the chosen color. Do not run commands or inspect files."})
	if err != nil || !started.ProviderAcknowledged {
		t.Fatalf("question turn start = %+v, %v", started, err)
	}
	var pending *bridge.AgentPendingRequest
	for pending == nil {
		pending, err = p.GetAgentPendingRequest(cfg.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-events:
			if event.Type == "turn.completed" || event.Type == "turn.failed" {
				t.Fatalf("turn ended without question: %+v", event)
			}
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("no typed question within deadline")
		}
	}
	if pending.Type != bridge.PendingRequestInput || pending.Digest == "" || len(pending.Choices) == 0 {
		t.Fatalf("pending question = %+v", pending)
	}
	answer := pending.Choices[0]
	if err := p.AnswerExactQuestion(ctx, cfg.SessionID, pending.ID, pending.Revision, pending.Digest, []string{answer}); err != nil {
		t.Fatal(err)
	}
	acknowledged, completed := false, false
	for !acknowledged || !completed {
		select {
		case event := <-events:
			if event.Type == "response.acknowledged" && event.RequestID == pending.ID {
				acknowledged = true
			}
			if event.Type == "turn.completed" && event.TurnID == started.TurnID {
				completed = true
			}
		case <-ctx.Done():
			t.Fatalf("question result missing: acknowledged=%t completed=%t", acknowledged, completed)
		}
	}
	t.Logf("real Codex question answered and acknowledged: choice=%q turn=%s", answer, started.TurnID)
}
