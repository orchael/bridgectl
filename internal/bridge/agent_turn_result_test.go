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

func TestTurnResultDoesNotRemainRunningAfterProviderLoss(t *testing.T) {
	for _, tc := range []struct {
		name   string
		state  SessionState
		loss   string
		resume bool
		active bool
		want   string
	}{
		{name: "active", state: SessionStateRunning, active: true, want: "running"},
		{name: "disconnect", state: SessionStateRunning, active: true, loss: "session.disconnected", want: "unknown"},
		{name: "forced stop", state: SessionStateStopped, want: "unknown"},
		{name: "failed process", state: SessionStateFailed, want: "unknown"},
		{name: "restart recovery", state: SessionStateRunning, resume: true, want: "unknown"},
		{name: "orphaned history", state: SessionStateRunning, want: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			s := &Supervisor{store: store, history: map[string]SessionInfo{"s": {SessionID: "s", State: tc.state, Recovered: tc.resume}}}
			if tc.active {
				s.sessions = map[string]*managedSession{"s": {info: SessionInfo{SessionID: "s", State: tc.state}, buf: NewByteBuffer(1024)}}
			}
			for _, event := range []AgentEvent{{SessionID: "s", Provider: "codex", Source: "provider", Type: "turn.started", TurnID: "turn"}, {SessionID: "s", Provider: "codex", Source: "bridgectl", Type: tc.loss}} {
				if event.Type == "" {
					continue
				}
				if _, err := store.AppendAgentEvent(event); err != nil {
					t.Fatal(err)
				}
			}
			got, err := s.GetAgentTurnResult("s", "turn")
			if err != nil || got.Status != tc.want {
				t.Fatalf("result = %+v, %v; want %s", got, err, tc.want)
			}
		})
	}
}

func TestTurnResultReportsUpstreamGap(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Supervisor{store: store, sessions: map[string]*managedSession{"s": {info: SessionInfo{SessionID: "s", State: SessionStateRunning}, buf: NewByteBuffer(1024)}}}
	for _, event := range []AgentEvent{
		{SessionID: "s", Provider: "claude", Source: "provider", Type: "turn.started", TurnID: "turn"},
		{SessionID: "s", Provider: "claude", Source: "observation", Type: "agent.error", Payload: map[string]string{"code": "upstream_event_gap"}},
	} {
		if _, err := store.AppendAgentEvent(event); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetAgentTurnResult("s", "turn")
	if err != nil || got.Status != "unknown" || !got.Gap {
		t.Fatalf("upstream gap result = %+v, %v", got, err)
	}
}

func TestTurnResultLocalTakeoverIsUnknown(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	s := &Supervisor{store: store, sessions: map[string]*managedSession{"s": {info: SessionInfo{SessionID: "s", State: SessionStateRunning}}}}
	for _, event := range []AgentEvent{
		{SessionID: "s", Provider: "claude", Source: "observation", Type: "turn.started", TurnID: "remote"},
		{SessionID: "s", Provider: "claude", Source: "bridgectl", Type: "agent.error", TurnID: "remote", Payload: map[string]string{"code": "local_takeover"}},
		{SessionID: "s", Provider: "claude", Source: "provider", Type: "turn.completed", TurnID: "local"},
	} {
		if _, err := store.AppendAgentEvent(event); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetAgentTurnResult("s", "remote")
	if err != nil || got.Status != "unknown" {
		t.Fatalf("taken-over turn = %+v, %v", got, err)
	}
}
