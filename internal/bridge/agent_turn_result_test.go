package bridge

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestGetAgentTurnResultFromDurableEvents(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	s := &Supervisor{store: store, history: map[string]SessionInfo{"s": {SessionID: "s"}}}
	for _, event := range []AgentEvent{
		{SessionID: "s", Provider: "codex", Source: "provider", Type: "turn.started", TaskID: "task", PromptID: "prompt", TurnID: "turn"},
		{SessionID: "s", Provider: "codex", Source: "provider", Type: "assistant.message", TaskID: "task", PromptID: "prompt", TurnID: "turn", Payload: map[string]string{"phase": "final_answer", "text": "Tests pass."}},
		{SessionID: "s", Provider: "codex", Source: "provider", Type: "turn.completed", TaskID: "task", PromptID: "prompt", TurnID: "turn", Payload: map[string]string{"status": "completed"}},
	} {
		if _, err := store.AppendAgentEvent(event); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetAgentTurnResult("s", "turn")
	if err != nil || got.Status != "completed" || got.Text != "Tests pass." || got.TaskID != "task" || got.PromptID != "prompt" || got.Gap {
		t.Fatalf("result = %+v %v", got, err)
	}
	if _, err := s.GetAgentTurnResult("s", "missing"); !errors.Is(err, ErrAgentTurnNotFound) {
		t.Fatalf("missing = %v", err)
	}
}

func TestTurnResultDoesNotTreatCommentaryAsFinalAnswer(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Supervisor{store: store, history: map[string]SessionInfo{"s": {SessionID: "s"}}}
	for _, event := range []AgentEvent{
		{SessionID: "s", Provider: "codex", Source: "provider", Type: "assistant.message", TurnID: "turn", Payload: map[string]string{"phase": "commentary", "text": "I am working"}},
		{SessionID: "s", Provider: "codex", Source: "provider", Type: "turn.completed", TurnID: "turn", Payload: map[string]string{"status": "completed", "final_omitted": "true"}},
	} {
		if _, err := store.AppendAgentEvent(event); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetAgentTurnResult("s", "turn")
	if err != nil || got.Status != "completed" || got.Text != "[final answer omitted: exceeds size limit]" {
		t.Fatalf("omitted result = %+v, %v", got, err)
	}
}
