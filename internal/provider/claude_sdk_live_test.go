package provider

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/telemetry"
)

type boundedClaudeLog struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *boundedClaudeLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.data.Len() < 4096 {
		n := 4096 - b.data.Len()
		if n > len(p) {
			n = len(p)
		}
		_, _ = b.data.Write(p[:n])
	}
	return len(p), nil
}
func (b *boundedClaudeLog) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return telemetry.DefaultRedactor(b.data.String())
}

func TestIssue361RealClaudeSDKConversation(t *testing.T) {
	if os.Getenv("AGENT361_CLAUDE_LIVE") != "1" {
		t.Skip("set AGENT361_CLAUDE_LIVE=1 with API-billed credentials")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGECTL_CLAUDE_SDK_MODULE_ROOT", root)
	p := NewClaudeSDKProvider(StdioConfig{ProviderID: "claude", Binary: "claude", StartupProbe: "none"})
	cfg := bridge.SessionConfig{SessionID: "issue361-claude-live", RepoPath: t.TempDir(), Options: map[string]string{"execution_mode": "structured"}, Env: os.Environ()}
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
	log := &boundedClaudeLog{}
	go func() { _, _ = io.Copy(log, terminal) }()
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
			t.Fatalf("Claude SDK did not become ready: %s", log.String())
		}
	}
ready:
	if caps := p.AgentControlCapabilities(cfg.SessionID); !caps.StructuredPromptSupported || !caps.StructuredMessagesSupported {
		t.Fatalf("capabilities: %+v", caps)
	}
	var events []bridge.AgentEvent
	var eventsMu sync.Mutex
	completedCh := make(chan string, 2)
	p.SetAgentEventSink(cfg.SessionID, func(e bridge.AgentEvent) error {
		eventsMu.Lock()
		events = append(events, e)
		eventsMu.Unlock()
		if e.Type == "turn.completed" {
			completedCh <- e.TurnID
		}
		return nil
	})
	first, err := p.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: cfg.SessionID, PromptID: "prompt-1", TaskID: "task", Content: "Reply with exactly HELLO, and do not use any tools."})
	if err != nil || first.TurnID == "" {
		t.Fatalf("first turn: %+v %v", first, err)
	}
	select {
	case got := <-completedCh:
		if got != first.TurnID {
			t.Fatalf("first completion was %s", got)
		}
	case <-ctx.Done():
		t.Fatal("first turn did not finish")
	}
	second, err := p.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: cfg.SessionID, PromptID: "prompt-2", TaskID: "task", Content: "Reply with exactly BYE, and do not use any tools."})
	if err != nil || second.TurnID == "" || second.TurnID == first.TurnID {
		t.Fatalf("follow-up turn: %+v %v", second, err)
	}
	select {
	case got := <-completedCh:
		if got != second.TurnID {
			t.Fatalf("second completion was %s", got)
		}
	case <-ctx.Done():
		t.Fatal("follow-up did not finish")
	}
	eventsMu.Lock()
	defer eventsMu.Unlock()
	var messages, completed int
	for _, event := range events {
		if event.Type == "assistant.message" {
			messages++
		}
		if event.Type == "turn.completed" {
			completed++
		}
	}
	if messages < 2 || completed < 2 {
		t.Fatalf("structured conversation missing output/results: %+v", events)
	}
}

func TestIssue361RealClaudeSDKQuestionAndApproval(t *testing.T) {
	t.Skip("SDK exact approvals are disabled until effective Bash cwd can be verified; use interactive Claude approval smoke tests")
	if os.Getenv("AGENT361_CLAUDE_LIVE") != "1" {
		t.Skip("set AGENT361_CLAUDE_LIVE=1 with API-billed credentials")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGECTL_CLAUDE_SDK_MODULE_ROOT", root)
	p := NewClaudeSDKProvider(StdioConfig{ProviderID: "claude", Binary: "claude", StartupProbe: "none"})
	cfg := bridge.SessionConfig{SessionID: "issue361-claude-requests", RepoPath: t.TempDir(), Options: map[string]string{"execution_mode": "structured"}, Env: os.Environ()}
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
	log := &boundedClaudeLog{}
	go func() { _, _ = io.Copy(log, terminal) }()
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
			t.Fatalf("Claude SDK not ready: %s", log.String())
		}
	}
ready:
	finished := make(chan string, 4)
	var eventMu sync.Mutex
	var eventKinds []string
	p.SetAgentEventSink(cfg.SessionID, func(e bridge.AgentEvent) error {
		eventMu.Lock()
		label := e.Type
		if e.Type == "assistant.message" || e.Type == "turn.failed" {
			label += ":" + telemetry.DefaultRedactor(e.Payload["text"]+e.Payload["result"]+e.Payload["subtype"])
		}
		eventKinds = append(eventKinds, label)
		eventMu.Unlock()
		if e.Type == "turn.completed" || e.Type == "turn.failed" || e.Type == "turn.interrupted" {
			finished <- e.TurnID
		}
		return nil
	})
	start := func(id, text string) string {
		t.Helper()
		result, err := p.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: cfg.SessionID, PromptID: id, TaskID: "task", Content: text})
		if err != nil || result.TurnID == "" {
			t.Fatalf("start %s: %+v %v", id, result, err)
		}
		return result.TurnID
	}
	waitPending := func(kind bridge.PendingRequestType) *bridge.AgentPendingRequest {
		t.Helper()
		for {
			pending, err := p.GetAgentPendingRequest(cfg.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if pending != nil && pending.Type == kind {
				return pending
			}
			select {
			case got := <-finished:
				eventMu.Lock()
				observed := append([]string(nil), eventKinds...)
				eventMu.Unlock()
				t.Fatalf("turn %s finished before pending %s; events=%v", got, kind, observed)
			case <-ctx.Done():
				eventMu.Lock()
				observed := append([]string(nil), eventKinds...)
				eventMu.Unlock()
				t.Fatalf("pending %s missing: events=%v output=%s", kind, observed, log.String())
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	waitTurn := func(want string) {
		t.Helper()
		select {
		case got := <-finished:
			if got != want {
				t.Fatalf("completed %s, wanted %s", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("turn %s did not finish: %s", want, log.String())
		}
	}
	questionTurn := start("question", "Use AskUserQuestion to ask me a single-choice question: Which color, BLUE or RED? Wait for my answer. Afterward reply with the chosen color. Do not use other tools.")
	question := waitPending(bridge.PendingRequestInput)
	if question.Digest == "" || len(question.Choices) == 0 {
		t.Fatalf("question detail: %+v", question)
	}
	if err := p.AnswerExactQuestion(ctx, cfg.SessionID, question.ID, question.Revision, question.Digest, []string{question.Choices[0]}); err != nil {
		t.Fatalf("answer question: %v", err)
	}
	waitTurn(questionTurn)
	rejectTurn := start("reject", "For a permission test, use the Bash tool to run exactly python3 -c 'print(\"BLUE\")'. Wait for tool permission. If rejected, report that and stop. Do not run other commands.")
	reject := waitPending(bridge.PendingRequestApproval)
	if reject.Command == "" || reject.Digest == "" || len(reject.AvailableDecisions) == 0 {
		t.Fatalf("approval detail: %+v", reject)
	}
	if err := p.DecideExactApproval(ctx, cfg.SessionID, reject.ID, reject.Revision, reject.Digest, "reject"); err != nil {
		t.Fatalf("reject approval: %v", err)
	}
	waitTurn(rejectTurn)
	approveTurn := start("approve", "For a permission test, use the Bash tool to run exactly python3 -c 'print(\"GREEN\")'. Wait for tool permission, then briefly report the result. Do not run other commands.")
	approve := waitPending(bridge.PendingRequestApproval)
	if approve.ID == reject.ID || approve.Digest == "" {
		t.Fatalf("approval not a fresh request: %+v", approve)
	}
	if err := p.DecideExactApproval(ctx, cfg.SessionID, approve.ID, approve.Revision, approve.Digest, "approve_once"); err != nil {
		t.Fatalf("approve once: %v", err)
	}
	waitTurn(approveTurn)
}

func TestIssue361RealClaudeSDKFirstApproval(t *testing.T) {
	t.Skip("SDK exact approvals are disabled until effective Bash cwd can be verified; use interactive Claude approval smoke tests")
	if os.Getenv("AGENT361_CLAUDE_LIVE") != "1" {
		t.Skip("set AGENT361_CLAUDE_LIVE=1 with API-billed credentials")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGECTL_CLAUDE_SDK_MODULE_ROOT", root)
	p := NewClaudeSDKProvider(StdioConfig{ProviderID: "claude", Binary: "claude", StartupProbe: "none"})
	cfg := bridge.SessionConfig{SessionID: "issue361-claude-first-approval", RepoPath: t.TempDir(), Options: map[string]string{"execution_mode": "structured"}, Env: os.Environ()}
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
	log := &boundedClaudeLog{}
	go func() { _, _ = io.Copy(log, terminal) }()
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
			t.Fatalf("Claude SDK not ready: %s", log.String())
		}
	}
ready:
	var mu sync.Mutex
	var eventKinds []string
	p.SetAgentEventSink(cfg.SessionID, func(e bridge.AgentEvent) error {
		mu.Lock()
		eventKinds = append(eventKinds, e.Type)
		mu.Unlock()
		return nil
	})
	started, err := p.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: cfg.SessionID, PromptID: "approval", TaskID: "task", Content: "Use the Bash tool to run exactly python3 -c 'print(\"BLUE\")' in this temporary repository. Wait for permission. Do not use other tools."})
	if err != nil || started.TurnID == "" {
		t.Fatalf("start: %+v %v", started, err)
	}
	for {
		pending, err := p.GetAgentPendingRequest(cfg.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if pending != nil && pending.Type == bridge.PendingRequestApproval {
			if pending.Command == "" || pending.Digest == "" || len(pending.AvailableDecisions) != 2 {
				t.Fatalf("incomplete approval: %+v", pending)
			}
			decision := "reject"
			if os.Getenv("AGENT361_CLAUDE_DECISION") == "approve_once" {
				decision = "approve_once"
			}
			if err := p.DecideExactApproval(ctx, cfg.SessionID, pending.ID, pending.Revision, pending.Digest, decision); err != nil {
				t.Fatalf("%s: %v", decision, err)
			}
			t.Logf("delivered %s for exact Bash request %s", decision, pending.ID)
			return
		}
		mu.Lock()
		observed := append([]string(nil), eventKinds...)
		mu.Unlock()
		for _, kind := range observed {
			if kind == "turn.failed" || kind == "turn.completed" {
				t.Fatalf("turn ended before approval: events=%v output=%s", observed, log.String())
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("approval not requested: events=%v output=%s", observed, log.String())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
