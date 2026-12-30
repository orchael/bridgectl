package bridge

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type idleNotificationProbe struct{ autoDraftProbe }

func (p *idleNotificationProbe) ObserveTerminal(s TerminalSnapshot) TerminalObservation {
	if s.Sequence == 5 {
		return autoStopFrame().view
	}
	return p.autoDraftProbe.ObserveTerminal(s)
}

// Simulate a writer who attached to watch a remote turn without typing,
// stayed through the timeout and then returned control to the supervisor.
func TestTerminalObservationAfterWriterRelease(t *testing.T) {
	t.Run("detach after Stop and idle notifications", func(t *testing.T) { testWriterRelease(t, true) })
	t.Run("demote after interrupt", func(t *testing.T) { testWriterRelease(t, false) })
}

func testWriterRelease(t *testing.T, stop bool) {
	t.Helper()
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = read.Close() }()
	defer func() { _ = write.Close() }()
	p, _, err := store.ClaimAgentPrompt(AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	p.Status, p.TurnID = "delivered", "p"
	if err := store.UpdateAgentPrompt(p); err != nil {
		t.Fatal(err)
	}
	turn := &terminalTurnCorrelation{taskID: "task", promptID: "p", turnID: "p", acked: true, promptVerified: true,
		interruptRequested: !stop, interruptSequence: 4, interruptRevision: 1}
	interaction := Interaction{State: InteractionWorking, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "UserPromptSubmit"}}
	want := "interrupted"
	if stop {
		want = "completed"
	}
	ms := &managedSession{screen: newLiveScreen(), buf: NewByteBuffer(1024), ptmx: write, provider: &autoDraftProbe{}, terminalTurn: turn,
		info: SessionInfo{SessionID: "s", State: SessionStateRunning, Provider: "claude", Cols: 80, Rows: 24, Interaction: interaction}}
	if stop {
		ms.provider = &idleNotificationProbe{}
	}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	// Replay every frame. A sequence gap disables terminal observation.
	for i, frame := range []string{"❯ ", "hello", "\r\n", "working", "\r\n❯ "} {
		ms.screen.apply(OutputChunk{Seq: uint64(i + 1), Payload: []byte(frame), Cols: 80, Rows: 24})
	}
	if snapshot, err := sup.GetTerminalSnapshot("s"); err != nil || snapshot.Sequence != 5 {
		t.Fatalf("unexpected terminal fixture: %+v, %v", snapshot, err)
	}
	if _, err := sup.Attach("s", "watcher", 0, AttachRoleWriter); err != nil {
		t.Fatal(err)
	}
	if stop {
		for _, evidence := range []InteractionEvidence{
			{Source: "claude-hooks", Signal: "Stop", FinalMessage: "answer"},
			{Source: "claude-hooks", Signal: "Notification"},
			{Source: "claude-hooks", Signal: "Notification"},
		} {
			if err := sup.UpdateInteraction("s", Interaction{State: InteractionIdle, Evidence: evidence}); err != nil {
				t.Fatal(err)
			}
		}
	}
	sup.recordTerminalTimeout("s", "p", 1, stop)
	if got, err := sup.GetAgentTurnResult("s", "p"); err != nil || got.Status != "unknown" || got.LastSequence != 1 {
		t.Fatalf("expected an unresolved turn, got %+v, %v", got, err)
	}
	if stop {
		if writer, err := sup.Detach("s", "watcher"); err != nil || !writer {
			t.Fatalf("detach = %v, %v", writer, err)
		}
	} else if err := sup.ReleaseWriter("s", "watcher"); err != nil {
		t.Fatal(err)
	}
	// An old timer racing with the release cannot invalidate the new watch.
	sup.recordTerminalTimeout("s", "p", 1, stop)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for {
		got, err := sup.GetAgentTurnResult("s", "p")
		if err != nil || got.Gap || ctx.Err() != nil {
			t.Fatalf("waiting for %s: %+v, %v", want, got, err)
		}
		if got.Status == want {
			if stop && (got.Text != "answer" || got.LastSequence != 3) || !stop && got.LastSequence != 2 {
				t.Fatalf("duplicate or missing evidence: %+v", got)
			}
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	go func() {
		paste := "\x1b[200~next\x1b[201~"
		b := make([]byte, len(paste))
		if _, err := io.ReadFull(read, b); err != nil || string(b) != paste {
			return
		}
		ms.mu.Lock()
		ms.screen.apply(OutputChunk{Seq: 6, Payload: []byte("next"), Cols: 80, Rows: 24})
		ms.mu.Unlock()
	}()
	req := AgentPrompt{SessionID: "s", TaskID: "task", PromptID: "next", IdempotencyKey: "key2", Content: "next"}
	if got, err := sup.SendAgentPrompt(ctx, req); err != nil || got.Status != "delivered" {
		t.Fatalf("follow-up = %+v, %v", got, err)
	}
}
