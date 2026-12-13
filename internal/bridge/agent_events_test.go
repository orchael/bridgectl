package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentEventJournalReplayRetentionAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	first := AgentEvent{SessionID: "session", Provider: "codex", EventID: "bf15351a-47ef-4bbc-b85f-abd6a73f93a0", Source: "provider", Type: "turn.started", Payload: map[string]string{"note": "Bearer secret123"}}
	a, err := store.AppendAgentEvent(first)
	if err != nil {
		t.Fatal(err)
	}
	if a.Sequence != 1 {
		t.Fatalf("sequence = %d", a.Sequence)
	}
	again, err := store.AppendAgentEvent(first)
	if err != nil || again.Sequence != 1 {
		t.Fatalf("duplicate = %+v, %v", again, err)
	}
	first.Type = "turn.completed"
	if _, err := store.AppendAgentEvent(first); !errors.Is(err, ErrAgentEventConflict) {
		t.Fatalf("conflict = %v", err)
	}
	for i := 0; i < agentEventRetention+2; i++ {
		if _, err := store.AppendAgentEvent(AgentEvent{SessionID: "session", Provider: "codex", Source: "provider", Type: "assistant.message"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	page, err := store.LoadAgentEvents("session", 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !page.Gap || page.OldestSequence != 4 || page.LastSequence != 1027 || len(page.Events) != 2 || page.Events[0].Sequence != 4 {
		t.Fatalf("page = %+v", page)
	}
	page, err = store.LoadAgentEvents("session", page.NextSequence, 2)
	if err != nil || page.Gap || page.Events[0].Sequence != 6 {
		t.Fatalf("replay = %+v, %v", page, err)
	}
}

func TestClaudeStopFailureSettlesPromptLedgerWithoutNativeAck(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	request := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "Review"}
	prompt, claimed, err := store.ClaimAgentPrompt(request)
	if err != nil || !claimed {
		t.Fatalf("claim = %+v %t %v", prompt, claimed, err)
	}
	prompt.Status, prompt.TurnID = "delivered", "turn"
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	sup := &Supervisor{store: store, history: map[string]SessionInfo{"s": {SessionID: "s"}}}
	event, err := sup.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "claude", TaskID: "task", PromptID: "p", TurnID: "turn", Source: "provider-hook", Verification: "observed_transition", Type: "turn.failed"})
	if err != nil || event.Verification != "observed_transition" {
		t.Fatalf("hook failure = %+v %v", event, err)
	}
	got, err := sup.GetAgentPrompt("s", "p")
	if err != nil || got.Status != "failed" {
		t.Fatalf("prompt ledger = %+v %v", got, err)
	}
	result, err := sup.GetAgentTurnResult("s", "turn")
	if err != nil || result.Status != "failed" {
		t.Fatalf("turn result = %+v %v", result, err)
	}
	retry, err := sup.SendAgentPrompt(context.Background(), request)
	if err != nil || retry.Status != "failed" {
		t.Fatalf("duplicate submission = %+v %v", retry, err)
	}
}

func TestAgentEventJournalRedactsAndBounds(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	event, err := store.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "codex", Source: "provider", Type: "assistant.message", Payload: map[string]string{"text": "token=sk-test-abcdefghijklmnopqrstuvwxyz123456"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(event.Payload["text"], "sk-test-") {
		t.Fatal("secret was retained")
	}
	page, err := store.LoadAgentEvents("s", 0, 1)
	if err != nil || len(page.Events) != 1 || strings.Contains(page.Events[0].Payload["text"], "sk-test-") {
		t.Fatalf("persisted secret: %+v, %v", page, err)
	}
	if _, err := store.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "codex", Source: "provider", Type: "assistant.message", Payload: map[string]string{"text": strings.Repeat("a", 2049)}}); !errors.Is(err, ErrAgentEventInvalid) {
		t.Fatalf("oversize = %v", err)
	}
	escaped, err := store.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "codex", Source: "provider", Type: "assistant.message", Payload: map[string]string{"text": strings.Repeat("<", 1000)}})
	if err != nil || escaped.Payload["text"] != "[omitted: event size limit]" {
		t.Fatalf("escaped assistant message = %+v, %v", escaped, err)
	}
}

func TestAgentEventJournalPreservesHookEvidenceWithoutNativeAcknowledgement(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	event, err := store.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "claude", Source: "provider-hook", Type: "prompt.verified", PromptID: "p", Verification: "observed_transition"})
	if err != nil || event.Source != "provider-hook" || event.Verification != "observed_transition" {
		t.Fatalf("hook evidence = %+v, %v", event, err)
	}
	if _, err := store.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "claude", Source: "provider-hook", Type: "prompt.acknowledged", Verification: "native_provider"}); !errors.Is(err, ErrAgentEventInvalid) {
		t.Fatalf("hook claimed native acknowledgement: %v", err)
	}
}

func TestHookContentMismatchCannotRegressToDelivered(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	prompt, _, err := store.ClaimAgentPrompt(AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "expected"})
	if err != nil {
		t.Fatal(err)
	}
	prompt.Status, prompt.Code = "delivery_unknown", "delivery_unknown"
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	s := &Supervisor{store: store}
	if _, err := s.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "claude", Source: "observation", Type: "prompt.delivery_unknown", PromptID: "p", Payload: map[string]string{"code": "hook_content_mismatch"}}); err != nil {
		t.Fatal(err)
	}
	prompt.Status, prompt.Code = "delivered", ""
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetAgentPrompt("s", "p")
	if err != nil || got.Status != "delivery_unknown" || got.Code != "hook_content_mismatch" {
		t.Fatalf("rejected prompt was promoted to delivered: %+v, %v", got, err)
	}
}

func TestObservedSDKStreamLossSettlesPromptWithoutProviderAcknowledgement(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	prompt, _, err := store.ClaimAgentPrompt(AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "review"})
	if err != nil {
		t.Fatal(err)
	}
	prompt.Status, prompt.Code = "delivery_unknown", "delivery_unknown"
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	s := &Supervisor{store: store}
	if _, err := s.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "claude", Source: "observation", Type: "turn.failed", PromptID: "p", TurnID: "turn", Payload: map[string]string{"code": "sdk_stream_ended"}}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetAgentPrompt("s", "p")
	if err != nil || got.Status != "failed" {
		t.Fatalf("stream-loss prompt = %+v, %v", got, err)
	}
}

func TestLateProviderPromptRejectionSettlesDurableLedger(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	prompt, _, err := store.ClaimAgentPrompt(AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "review"})
	if err != nil {
		t.Fatal(err)
	}
	prompt.Status = "delivery_unknown"
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	s := &Supervisor{store: store}
	if _, err := s.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "codex", Source: "provider", Type: "prompt.failed", PromptID: "p", TaskID: "task", Payload: map[string]string{"code": "provider_rejected"}}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetAgentPrompt("s", "p")
	if err != nil || got.Status != "failed" {
		t.Fatalf("late rejection = %+v, %v", got, err)
	}
}

func TestTurnCompletionAndPromptLedgerCommitAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	prompt, _, err := store.ClaimAgentPrompt(AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "review"})
	if err != nil {
		t.Fatal(err)
	}
	prompt.Status = "delivered"
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	// Simulate the process ending immediately after the journal call. No
	// Supervisor follow-up ledger write runs before the database is reopened.
	if _, err := store.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "codex", Source: "provider", Type: "turn.completed", PromptID: "p", TurnID: "t"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	got, err := reopened.GetAgentPrompt("s", "p")
	if err != nil || got.Status != "completed" || got.TurnID != "t" {
		t.Fatalf("recovered prompt ledger = %+v, %v", got, err)
	}
	page, err := reopened.LoadAgentEvents("s", 0, 10)
	if err != nil || len(page.Events) != 1 || page.Events[0].Type != "turn.completed" {
		t.Fatalf("recovered journal = %+v, %v", page, err)
	}
}
