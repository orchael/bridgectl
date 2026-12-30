package bridge

import (
	"path/filepath"
	"testing"
	"time"
)

type autoStopProbe struct {
	terminalControlProbe
	view TerminalObservation
}

func (p *autoStopProbe) ObserveTerminal(TerminalSnapshot) TerminalObservation { return p.view }

func autoStopFrame() *autoStopProbe {
	return &autoStopProbe{view: TerminalObservation{WorkingIndicator: true, InterruptFooterOnly: true,
		ComposerRecognized: true, ReadyForPrompt: true, AutoStopHint: true}}
}

func TestAutoStopRequiresCorroboration(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(*managedSession, *terminalTurnCorrelation, *TerminalObservation)
	}{
		{"unverified", func(_ *managedSession, c *terminalTurnCorrelation, _ *TerminalObservation) { c.promptVerified = false }},
		{"missing answer", func(_ *managedSession, c *terminalTurnCorrelation, _ *TerminalObservation) { c.stopCandidate = "" }},
		{"interrupted", func(_ *managedSession, c *terminalTurnCorrelation, _ *TerminalObservation) {
			c.interruptRequested = true
		}},
		{"old screen", func(_ *managedSession, c *terminalTurnCorrelation, _ *TerminalObservation) { c.stopSequence = 6 }},
		{"resumed", func(m *managedSession, _ *terminalTurnCorrelation, _ *TerminalObservation) {
			m.info.Interaction.State = InteractionWorking
		}},
		{"notification without Stop", func(m *managedSession, c *terminalTurnCorrelation, _ *TerminalObservation) {
			m.info.Interaction.Evidence.Signal = "Notification"
			c.stopPending = false
		}},
		{"pending", func(m *managedSession, _ *terminalTurnCorrelation, _ *TerminalObservation) {
			m.info.Interaction.Pending = &PendingRequest{ID: "pending"}
		}},
		{"attached", func(m *managedSession, _ *terminalTurnCorrelation, _ *TerminalObservation) {
			m.info.ActiveWriterClientID = "writer"
		}},
		{"dirty", func(m *managedSession, _ *terminalTurnCorrelation, _ *TerminalObservation) {
			m.terminalInputDirty = true
		}},
		{"draft", func(_ *managedSession, _ *terminalTurnCorrelation, v *TerminalObservation) { v.ComposerHasInput = true }},
		{"busy", func(_ *managedSession, _ *terminalTurnCorrelation, v *TerminalObservation) {
			v.InterruptFooterOnly = false
		}},
		{"no final frame", func(_ *managedSession, _ *terminalTurnCorrelation, v *TerminalObservation) { v.AutoStopHint = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := autoStopFrame()
			ms := &managedSession{info: SessionInfo{Interaction: Interaction{State: InteractionIdle,
				Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "Stop"}}}}
			c := &terminalTurnCorrelation{acked: true, promptVerified: true, stopPending: true, stopCandidate: "answer", stopSequence: 4}
			snapshot := TerminalSnapshot{Sequence: 5}
			if !terminalStopReadyLocked(ms, c, snapshot, p) {
				t.Fatal("verified Stop with a fresh final frame did not settle")
			}
			tc.fail(ms, c, &p.view)
			if terminalStopReadyLocked(ms, c, snapshot, p) {
				t.Fatal("ambiguous Stop settled")
			}
		})
	}
}

func TestAutoStopCommitsOnlyVerifiedAnswer(t *testing.T) {
	t.Run("Stop before final frame", func(t *testing.T) { testAutoStopOrder(t, false) })
	t.Run("final frame before Stop without further output", func(t *testing.T) { testAutoStopOrder(t, true) })
}

func testAutoStopOrder(t *testing.T, frameFirst bool) {
	t.Helper()
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	p, _, err := store.ClaimAgentPrompt(AgentPrompt{SessionID: "s", TaskID: "task", PromptID: "p", IdempotencyKey: "key", Content: "health check"})
	if err != nil {
		t.Fatal(err)
	}
	p.Status, p.TurnID = "delivered", "p"
	if err := store.UpdateAgentPrompt(p); err != nil {
		t.Fatal(err)
	}
	ms := &managedSession{screen: newLiveScreen(), provider: autoStopFrame(), buf: NewByteBuffer(1024),
		info:         SessionInfo{SessionID: "s", State: SessionStateRunning, Provider: "claude", Cols: 80, Rows: 24},
		terminalTurn: &terminalTurnCorrelation{taskID: "task", promptID: "p", turnID: "p"}}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	ms.screen.apply(OutputChunk{Seq: 1, Payload: []byte("working"), Cols: 80, Rows: 24})
	renderFinal := func() {
		ms.mu.Lock()
		defer ms.mu.Unlock()
		ms.screen.apply(OutputChunk{Seq: 2, Payload: []byte("done"), Cols: 80, Rows: 24})
	}
	for _, i := range []Interaction{
		{State: InteractionWorking, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "UserPromptSubmit", PromptVerified: true}},
		{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "Stop", FinalMessage: "blocked"}},
		{State: InteractionWorking, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "PreToolUse"}},
		{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "Stop", FinalMessage: "final"}},
	} {
		if frameFirst && i.Evidence.FinalMessage == "final" {
			renderFinal()
		}
		if err := sup.UpdateInteraction("s", i); err != nil {
			t.Fatal(err)
		}
	}
	sup.recordTerminalTimeout("s", "p", 1, true)
	if !frameFirst {
		renderFinal()
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		got, err := sup.GetAgentTurnResult("s", "p")
		if err != nil || got.Gap || got.Status == "unknown" || time.Now().After(deadline) {
			t.Fatalf("turn = %+v, err = %v", got, err)
		}
		if got.Status == "completed" {
			if got.Text != "final" || got.LastSequence != 4 {
				t.Fatalf("unexpected result %+v", got)
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	got, err := sup.GetAgentPrompt("s", "p")
	if err != nil || got.Status != "completed" {
		t.Fatalf("prompt = %+v, err = %v", got, err)
	}
}

func TestTerminalTimeoutPreservesFenceAndLateEvidence(t *testing.T) {
	for _, stop := range []bool{false, true} {
		store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.Close() }()
		ms := &managedSession{buf: NewByteBuffer(1024), info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning},
			terminalTurn: &terminalTurnCorrelation{turnID: "t", promptID: "p", taskID: "task", interruptRequested: !stop, interruptRevision: 1, stopPending: stop, stopRevision: 1}}
		sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
		event := AgentEvent{SessionID: "s", TurnID: "t", Provider: "claude", Source: "observation", Type: "turn.started"}
		if _, err := sup.AppendAgentEvent(event); err != nil {
			t.Fatal(err)
		}
		sup.recordTerminalTimeout("s", "different", 1, stop)
		sup.recordTerminalTimeout("s", "t", 1, !stop)
		sup.recordTerminalTimeout("s", "t", 1, stop)
		got, err := sup.GetAgentTurnResult("s", "t")
		if err != nil || got.Status != "unknown" || got.LastSequence != 2 || ms.terminalTurn == nil {
			t.Fatalf("timeout result %+v, err = %v", got, err)
		}
		event.Type = "turn.interrupted"
		if _, err := sup.AppendAgentEvent(event); err != nil {
			t.Fatal(err)
		}
		got, err = sup.GetAgentTurnResult("s", "t")
		if err != nil || got.Status != "interrupted" {
			t.Fatalf("late result %+v, err = %v", got, err)
		}
	}
}
