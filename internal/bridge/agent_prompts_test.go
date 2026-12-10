package bridge

import (
	"errors"
	"path/filepath"
	"testing"
)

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
}
