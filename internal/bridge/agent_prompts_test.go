package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestHistoricalPromptRetryReturnsDurableOutcomeBeforeSessionGates(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	request := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "Review"}
	claimed, _, err := store.ClaimAgentPrompt(request)
	if err != nil {
		t.Fatal(err)
	}
	claimed.Status = "delivery_unknown"
	if err := store.UpdateAgentPrompt(claimed); err != nil {
		t.Fatal(err)
	}
	for _, ms := range []*managedSession{nil, {recovered: true, info: SessionInfo{State: SessionStateRunning}}, {info: SessionInfo{State: SessionStateStopped}}, {info: SessionInfo{State: SessionStateRunning, ActiveWriterClientID: "local"}}} {
		s := &Supervisor{store: store}
		if ms != nil {
			s.sessions = map[string]*managedSession{"s": ms}
		}
		got, err := s.SendAgentPrompt(context.Background(), request)
		if err != nil || got.Status != "delivery_unknown" {
			t.Fatalf("historical retry with %+v = %+v, %v", ms, got, err)
		}
	}
	conflict := request
	conflict.Content = "Different"
	if _, err := (&Supervisor{store: store}).SendAgentPrompt(context.Background(), conflict); !errors.Is(err, ErrPromptConflict) {
		t.Fatalf("historical conflict = %v", err)
	}
}

type failingPromptJournal struct{ *BoltSessionStore }

func (*failingPromptJournal) AppendAgentEvent(AgentEvent) (AgentEvent, error) {
	return AgentEvent{}, ErrAgentEventInvalid
}

type promptStartProbe struct {
	testProvider
	called bool
}

func (p *promptStartProbe) StartAgentTurn(context.Context, AgentPrompt) (AgentTurnStartResult, error) {
	p.called = true
	return AgentTurnStartResult{TurnID: "turn-1", ProviderAcknowledged: true}, nil
}

func TestPromptJournalFailurePreventsProviderDelivery(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	provider := &promptStartProbe{testProvider: testProvider{id: "fake"}}
	sup := &Supervisor{store: &failingPromptJournal{store}, sessions: map[string]*managedSession{
		"s": {info: SessionInfo{SessionID: "s", Provider: "fake", State: SessionStateRunning}, provider: provider},
	}}
	request := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "review the code"}
	if _, err := sup.SendAgentPrompt(context.Background(), request); !errors.Is(err, ErrAgentEventInvalid) {
		t.Fatalf("journal failure = %v", err)
	}
	if provider.called {
		t.Fatal("provider received prompt without a durable acceptance event")
	}
	saved, err := store.GetAgentPrompt("s", "p")
	if err != nil || saved.Status != "failed" || saved.Code != "ledger_unavailable" {
		t.Fatalf("saved prompt = %+v, %v", saved, err)
	}
	previous, err := sup.SendAgentPrompt(context.Background(), request)
	if err != nil || previous.Status != "failed" || provider.called {
		t.Fatalf("duplicate prompt = %+v, %v, provider called %v", previous, err, provider.called)
	}
}

func TestAgentPromptLedgerIdempotencyAndUnknownDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	req := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "review the code"}
	prompt, claimed, err := store.ClaimAgentPrompt(req)
	if err != nil || !claimed || prompt.Status != "accepted" {
		t.Fatalf("claim = %+v %v %v", prompt, claimed, err)
	}
	prompt.Status = "delivery_unknown"
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	duplicate, claimed, err := store.ClaimAgentPrompt(req)
	if err != nil || claimed || duplicate.Status != "delivery_unknown" {
		t.Fatalf("duplicate = %+v %v %v", duplicate, claimed, err)
	}
	req.Content = "different operation"
	if _, _, err := store.ClaimAgentPrompt(req); !errors.Is(err, ErrPromptConflict) {
		t.Fatalf("changed content = %v", err)
	}
	req.Content = "review the code"
	req.PromptID = "p2"
	if _, _, err := store.ClaimAgentPrompt(req); !errors.Is(err, ErrPromptConflict) {
		t.Fatalf("reused key = %v", err)
	}
	prompt.Status, prompt.TurnID, prompt.Code = "provider_acknowledged", "turn-1", ""
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetAgentPrompt("s", "p")
	if err != nil || got.Status != "provider_acknowledged" || got.TurnID != "turn-1" || got.Content != "" {
		t.Fatalf("persisted = %+v %v", got, err)
	}
	late := prompt
	late.Status = "delivered"
	if err := store.UpdateAgentPrompt(late); err != nil {
		t.Fatalf("late delivery overwrote acknowledgement: %v", err)
	}
	if got, err := store.GetAgentPrompt("s", "p"); err != nil || got.Status != "provider_acknowledged" {
		t.Fatalf("late delivery changed prompt: %+v, %v", got, err)
	}
}

func TestExpiredPromptDeadlineStillAllowsIdempotentReplay(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	req := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "review", ExecutionDeadline: time.Now().Add(time.Minute)}
	if _, claimed, err := store.ClaimAgentPrompt(req); err != nil || !claimed {
		t.Fatalf("first claim = %v, %v", claimed, err)
	}
	req.ExecutionDeadline = time.Now().Add(-time.Minute)
	if _, claimed, err := store.ClaimAgentPrompt(req); err != nil || claimed {
		t.Fatalf("idempotent replay after deadline = %v, %v", claimed, err)
	}
	req.PromptID, req.IdempotencyKey = "p2", "key2"
	if _, _, err := store.ClaimAgentPrompt(req); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("new expired prompt = %v", err)
	}
}
