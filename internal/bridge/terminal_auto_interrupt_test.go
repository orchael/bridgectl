package bridge

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRestoredAutoDraftRequiresCorrelatedEvidence(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		change func(*managedSession, *terminalTurnCorrelation, *TerminalObservation)
	}{
		{"preexisting draft", func(_ *managedSession, turn *terminalTurnCorrelation, _ *TerminalObservation) {
			turn.interruptActivity = time.Time{}
		}},
		{"new hook", func(ms *managedSession, _ *terminalTurnCorrelation, _ *TerminalObservation) {
			ms.info.Interaction.LastActivityAt = now.Add(time.Second)
		}},
		{"tool active", func(ms *managedSession, _ *terminalTurnCorrelation, _ *TerminalObservation) {
			ms.info.Interaction.Evidence.Signal = "PreToolUse"
		}},
		{"new stop", func(_ *managedSession, turn *terminalTurnCorrelation, _ *TerminalObservation) {
			turn.stopPending = true
		}},
		{"writer", func(ms *managedSession, _ *terminalTurnCorrelation, _ *TerminalObservation) {
			ms.info.ActiveWriterClientID = "local"
		}},
		{"dirty input", func(ms *managedSession, _ *terminalTurnCorrelation, _ *TerminalObservation) {
			ms.terminalInputDirty = true
		}},
		{"pending", func(ms *managedSession, _ *terminalTurnCorrelation, _ *TerminalObservation) {
			ms.info.Interaction.Pending = &PendingRequest{ID: "q"}
		}},
		{"wrong draft", func(_ *managedSession, _ *terminalTurnCorrelation, v *TerminalObservation) {
			v.ComposerDigest = "other"
		}},
		{"unverified", func(_ *managedSession, turn *terminalTurnCorrelation, _ *TerminalObservation) {
			turn.promptVerified = false
		}},
		{"stale screen", func(_ *managedSession, turn *terminalTurnCorrelation, _ *TerminalObservation) {
			turn.interruptSequence = 2
		}},
		{"spinner", func(_ *managedSession, _ *terminalTurnCorrelation, v *TerminalObservation) {
			v.InterruptFooterOnly = false
		}},
		{"empty", func(_ *managedSession, _ *terminalTurnCorrelation, v *TerminalObservation) {
			v.ComposerHasInput = false
		}},
		{"manual", func(_ *managedSession, _ *terminalTurnCorrelation, v *TerminalObservation) {
			v.RequireEmptyComposer = true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := &managedSession{info: SessionInfo{Interaction: Interaction{
				State: InteractionWorking, LastActivityAt: now,
				Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "UserPromptSubmit", PromptVerified: true},
			}}}
			turn := &terminalTurnCorrelation{
				interruptRequested: true, interruptWrittenAt: now, interruptSequence: 1, interruptActivity: now,
				promptVerified: true, acked: true, promptDigest: "logical", renderedDigest: "rendered",
			}
			v := TerminalObservation{WorkingIndicator: true, InterruptFooterOnly: true,
				ComposerRecognized: true, ComposerHasInput: true, ComposerDigest: "rendered"}
			snapshot := TerminalSnapshot{Sequence: 2}
			if !restoredAutoDraftLocked(ms, turn, snapshot, v) {
				t.Fatal("exact restoration rejected")
			}
			tc.change(ms, turn, &v)
			if restoredAutoDraftLocked(ms, turn, snapshot, v) {
				t.Fatal("ambiguous restoration accepted")
			}
		})
	}
}

type autoDraftProbe struct{ terminalControlProbe }

func (*autoDraftProbe) ArmTerminalPrompt(string, string, string) error { return nil }
func (*autoDraftProbe) CancelTerminalPrompt(string, string)            {}

func (*autoDraftProbe) ObserveTerminal(s TerminalSnapshot) TerminalObservation {
	v := TerminalObservation{ComposerRecognized: true}
	switch s.Sequence {
	case 2, 4:
		v.ComposerHasInput, v.ComposerContent, v.ComposerDigest = true, "remote\n  text", "rendered"
	case 6:
		v.ComposerHasInput, v.ComposerContent, v.ComposerDigest = true, "next", "next-rendered"
	default:
		v.ReadyForPrompt = true
	}
	v.WorkingIndicator = s.Sequence == 3 || s.Sequence == 4
	v.InterruptFooterOnly = s.Sequence == 4
	return v
}

// Model a guarded submission that Claude soft-wraps, then restores verbatim
// after Ctrl+C while the stale auto-mode footer remains on screen.
func TestAutoInterruptRestoresWrappedDraftAndAcceptsFollowUp(t *testing.T) {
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
	ms := &managedSession{screen: newLiveScreen(), buf: NewByteBuffer(1024), ptmx: write, provider: &autoDraftProbe{},
		info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning, Cols: 80, Rows: 24,
			Interaction: Interaction{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks"}}}}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	render := func(seq uint64, line string) {
		ms.mu.Lock()
		defer ms.mu.Unlock()
		ms.screen.apply(OutputChunk{Seq: seq, Payload: []byte("\r\n❯ " + line), Cols: 80, Rows: 24})
	}
	render(1, "")
	done := make(chan string, 1)
	go func() {
		for _, step := range []struct {
			bytes string
			seq   uint64
			line  string
		}{
			{"\x1b[200~remote text\x1b[201~", 2, "remote text"},
			{"\r", 0, ""},
			{"\x1b", 4, "remote text"},
			{"\x15", 5, ""},
			{"\x1b[200~next\x1b[201~", 6, "next"},
			{"\r", 0, ""},
		} {
			got := make([]byte, len(step.bytes))
			if _, err := io.ReadFull(read, got); err != nil || string(got) != step.bytes {
				done <- "unexpected PTY bytes before " + step.line
				return
			}
			if step.seq != 0 {
				render(step.seq, step.line)
			}
		}
		done <- ""
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	req := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "remote text"}
	if p, err := sup.SendAgentPrompt(ctx, req); err != nil || p.Status != "delivered" {
		t.Fatalf("submit = %+v, %v", p, err)
	}
	render(3, "")
	if err := sup.UpdateInteraction("s", Interaction{State: InteractionWorking,
		Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "UserPromptSubmit", PromptVerified: true}}); err != nil {
		t.Fatal(err)
	}
	receipt, err := sup.InterruptTurnWithReceipt(ctx, "s", "p")
	if err != nil || !receipt.TerminalInputDelivered || receipt.ProviderAccepted {
		t.Fatalf("interrupt receipt = %+v, %v", receipt, err)
	}
	for {
		result, err := sup.GetAgentTurnResult("s", "p")
		if err == nil && result.Status == "interrupted" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no correlated interrupt = %+v, %v", result, err)
		case <-time.After(25 * time.Millisecond):
		}
	}
	req.PromptID, req.IdempotencyKey, req.Content = "next", "key2", "next"
	if p, err := sup.SendAgentPrompt(ctx, req); err != nil || p.Status != "delivered" {
		t.Fatalf("follow-up = %+v, %v", p, err)
	}
	select {
	case reason := <-done:
		if reason != "" {
			t.Fatal(reason)
		}
	case <-ctx.Done():
		t.Fatal("missing follow-up PTY bytes")
	}
}
