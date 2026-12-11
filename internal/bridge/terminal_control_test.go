package bridge

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type terminalControlProbe struct{ testProvider }

func (*terminalControlProbe) TerminalControlEnabled(string) bool      { return true }
func (*terminalControlProbe) TerminalInterruptSequence(string) []byte { return []byte{0x1b} }
func (*terminalControlProbe) ObserveTerminal(snapshot TerminalSnapshot) TerminalObservation {
	draft := snapshot.Text[strings.LastIndex(snapshot.Text, "❯")+len("❯"):]
	return TerminalObservation{ReadyForPrompt: strings.HasSuffix(strings.TrimSpace(snapshot.Text), "❯"), ComposerRecognized: strings.Contains(snapshot.Text, "❯"),
		ComposerHasInput: snapshot.CursorCol > 2, ComposerContent: strings.TrimSpace(strings.SplitN(draft, "\n", 2)[0]), ComposerDigest: snapshot.Text, WorkingIndicator: snapshot.Sequence == 1}
}

type ghostControlProbe struct{ terminalControlProbe }

func (*ghostControlProbe) ObserveTerminal(TerminalSnapshot) TerminalObservation {
	return TerminalObservation{ComposerRecognized: true}
}

func TestTerminalPromptGhostRequiresNoLocalDraft(t *testing.T) {
	screen := newLiveScreen()
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("❯ Try a command\x1b[1;3H"), Cols: 80, Rows: 24})
	ms := &managedSession{screen: screen, provider: &ghostControlProbe{}, info: SessionInfo{Cols: 80, Rows: 24}}
	if !terminalPromptReadyLocked(ms, ms.provider.(TerminalInteractionProvider)) {
		t.Fatal("provider ghost with no local draft should be eligible")
	}
	ms.terminalInputDirty = true
	if terminalPromptReadyLocked(ms, ms.provider.(TerminalInteractionProvider)) {
		t.Fatal("local draft must block translated prompt")
	}
}

func TestTerminalPromptDeliveryAndHookLifecycle(t *testing.T) {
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
	screen := newLiveScreen()
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("Ready\r\n❯"), Cols: 80, Rows: 24})
	ms := &managedSession{info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning,
		Cols: 80, Rows: 24, Interaction: Interaction{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks"}}},
		provider: &terminalControlProbe{testProvider{id: "claude"}}, ptmx: write, screen: screen}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	req := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "Review the code"}
	input := make(chan string, 1)
	go func() {
		buf := make([]byte, 100)
		n, _ := read.Read(buf)
		paste := string(buf[:n])
		ms.mu.Lock()
		screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\n❯ Review the code"), Cols: 80, Rows: 24})
		ms.mu.Unlock()
		n, _ = read.Read(buf[:1])
		input <- paste + string(buf[:n])
	}()
	got, err := sup.SendAgentPrompt(context.Background(), req)
	if err != nil || got.Status != "delivered" || got.TurnID != "p" {
		if snap, snapErr := sup.GetTerminalSnapshot("s"); snapErr == nil {
			t.Logf("snapshot=%q cursor=%d,%d view=%+v", snap.Text, snap.CursorRow, snap.CursorCol, ms.provider.(*terminalControlProbe).ObserveTerminal(snap))
		}
		t.Fatalf("prompt = %+v, %v", got, err)
	}
	if gotInput := <-input; gotInput != "\x1b[200~Review the code\x1b[201~\r" {
		t.Fatalf("PTY = %q", gotInput)
	}
	page, err := sup.GetAgentEvents("s", 0, 10)
	if err != nil || len(page.Events) != 2 || page.Events[1].Verification != "terminal_write" {
		t.Fatalf("events = %+v, %v", page, err)
	}
	if err := sup.UpdateInteraction("s", Interaction{State: InteractionWorking, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "UserPromptSubmit"}}); err != nil {
		t.Fatal(err)
	}
	got, err = sup.GetAgentPrompt("s", "p")
	if err != nil || got.Status != "delivered" {
		t.Fatalf("pre-processing hook must not acknowledge prompt = %+v, %v", got, err)
	}
	if err := sup.UpdateInteraction("s", Interaction{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "Stop", FinalMessage: "early"}}); err != nil {
		t.Fatal(err)
	}
	if err := sup.UpdateInteraction("s", Interaction{State: InteractionWorking, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "PreToolUse"}}); err != nil {
		t.Fatal(err)
	}
	got, err = sup.GetAgentPrompt("s", "p")
	if err != nil || got.Status == "completed" {
		t.Fatalf("blocking Stop hook completed the turn: %+v, %v", got, err)
	}
	if err := sup.UpdateInteraction("s", Interaction{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "Stop", FinalMessage: "final"}}); err != nil {
		t.Fatal(err)
	}
	ms.mu.Lock()
	screen.apply(OutputChunk{Seq: 3, Payload: []byte("\r\n❯"), Cols: 80, Rows: 24})
	ms.mu.Unlock()
	deadline := time.After(4 * time.Second)
	for {
		got, err = sup.GetAgentPrompt("s", "p")
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "completed" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("confirmed stop did not complete: %+v", got)
		case <-time.After(25 * time.Millisecond):
		}
	}
	result, err := sup.GetAgentTurnResult("s", "p")
	if err != nil || result.Text != "final" {
		t.Fatalf("blocked Stop answer leaked into result: %+v, %v", result, err)
	}
	ms.mu.Lock()
	ms.terminalInputDirty = true // a local writer has typed a draft
	ms.screen = newLiveScreen()
	ms.screen.apply(OutputChunk{Seq: 1, Payload: []byte("Ready\r\n❯ human draft"), Cols: 80, Rows: 24})
	ms.mu.Unlock()
	second := AgentPrompt{SessionID: "s", PromptID: "p2", TaskID: "task", IdempotencyKey: "key2", Content: "Continue"}
	if _, err := sup.SendAgentPrompt(context.Background(), second); err != ErrTerminalStateUnknown {
		t.Fatalf("local draft was overwritten: %v", err)
	}
	ms.mu.Lock()
	ms.screen = newLiveScreen()
	ms.screen.apply(OutputChunk{Seq: 1, Payload: []byte("Ready\r\n❯"), Cols: 80, Rows: 24})
	ms.mu.Unlock()
	go func() {
		buf := make([]byte, 100)
		_, _ = read.Read(buf)
		ms.mu.Lock()
		ms.screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\n❯ Continue"), Cols: 80, Rows: 24})
		ms.mu.Unlock()
		_, _ = read.Read(buf[:1])
	}()
	got, err = sup.SendAgentPrompt(context.Background(), second)
	if err != nil || got.Status != "delivered" {
		t.Fatalf("remote prompt after cleared local draft = %+v, %v", got, err)
	}
}

func TestTerminalSnapshotRejectsIncompleteEscape(t *testing.T) {
	screen := newLiveScreen()
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("❯\x1b["), Cols: 80, Rows: 24})
	ms := &managedSession{screen: screen}
	if _, err := terminalSnapshotLocked(ms); err != ErrTerminalStateUnknown {
		t.Fatalf("snapshot = %v", err)
	}
}

func TestTerminalInterruptReportsDeliveryThenObservedOutcome(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	request := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "work"}
	claimed, _, err := store.ClaimAgentPrompt(request)
	if err != nil {
		t.Fatal(err)
	}
	claimed.Status, claimed.TurnID = "delivered", "p"
	if err := store.UpdateAgentPrompt(claimed); err != nil {
		t.Fatal(err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = read.Close() }()
	defer func() { _ = write.Close() }()
	screen := newLiveScreen()
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("Working\r\n❯"), Cols: 80, Rows: 24})
	ms := &managedSession{info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning,
		Cols: 80, Rows: 24, Interaction: Interaction{State: InteractionWorking, Evidence: InteractionEvidence{Source: "claude-hooks"}}},
		provider: &terminalControlProbe{testProvider{id: "claude"}}, ptmx: write, screen: screen,
		terminalTurn: &terminalTurnCorrelation{taskID: "task", promptID: "p", turnID: "p"}}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	receipt, err := sup.InterruptTurnWithReceipt(context.Background(), "s", "p")
	if err != nil || receipt.ProviderAccepted || !receipt.TerminalInputDelivered || receipt.Verification != "terminal_write" {
		t.Fatalf("interrupt = %+v, %v", receipt, err)
	}
	buf := make([]byte, 1)
	if n, err := read.Read(buf); err != nil || n != 1 || buf[0] != 0x1b {
		t.Fatalf("PTY interrupt = %v, %v, %v", n, buf, err)
	}
	ms.mu.Lock()
	screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\n❯"), Cols: 80, Rows: 24})
	ms.mu.Unlock()
	if err := sup.UpdateInteraction("s", Interaction{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "Notification"}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		prompt, err := sup.GetAgentPrompt("s", "p")
		if err != nil {
			t.Fatal(err)
		}
		if prompt.Status == "cancelled" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("interrupt not observed: %+v", prompt)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if _, err := sup.InterruptTurnWithReceipt(context.Background(), "s", "p"); err != ErrPendingRequestMismatch {
		t.Fatalf("duplicate interrupt = %v", err)
	}
}

func TestTerminalRejectionReconcilesBeforeNextPrompt(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	first := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "work"}
	claimed, _, err := store.ClaimAgentPrompt(first)
	if err != nil {
		t.Fatal(err)
	}
	claimed.Status, claimed.TurnID = "delivered", "p"
	if err := store.UpdateAgentPrompt(claimed); err != nil {
		t.Fatal(err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = read.Close() }()
	defer func() { _ = write.Close() }()
	screen := newLiveScreen()
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("Working\r\n❯"), Cols: 80, Rows: 24})
	ms := &managedSession{info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning,
		Cols: 80, Rows: 24, Interaction: Interaction{State: InteractionWaitingForApproval, Evidence: InteractionEvidence{Source: "claude-hooks"}}},
		provider: &terminalControlProbe{testProvider{id: "claude"}}, ptmx: write, screen: screen,
		terminalTurn: &terminalTurnCorrelation{taskID: "task", promptID: "p", turnID: "p"}}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	if err := sup.UpdateInteraction("s", Interaction{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "RemoteRejected"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := sup.SendAgentPrompt(context.Background(), AgentPrompt{SessionID: "s", PromptID: "too-early", TaskID: "task", IdempotencyKey: "early", Content: "next"}); err != ErrPendingRequestMismatch {
		t.Fatalf("next prompt entered before rejection settled: %v", err)
	}
	ms.mu.Lock()
	screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\n❯"), Cols: 80, Rows: 24})
	ms.mu.Unlock()
	deadline := time.After(4 * time.Second)
	for {
		state, err := sup.GetAgentPrompt("s", "p")
		if err != nil {
			t.Fatal(err)
		}
		if state.Status == "cancelled" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("rejected turn never settled: %+v", state)
		case <-time.After(25 * time.Millisecond):
		}
	}
	ms.mu.Lock()
	ms.screen = newLiveScreen()
	ms.screen.apply(OutputChunk{Seq: 1, Payload: []byte("Ready\r\n❯"), Cols: 80, Rows: 24})
	ms.mu.Unlock()
	go func() {
		buf := make([]byte, 100)
		_, _ = read.Read(buf)
		ms.mu.Lock()
		ms.screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\n❯ next"), Cols: 80, Rows: 24})
		ms.mu.Unlock()
		_, _ = read.Read(buf[:1])
	}()
	next, err := sup.SendAgentPrompt(context.Background(), AgentPrompt{SessionID: "s", PromptID: "p2", TaskID: "task", IdempotencyKey: "next", Content: "next"})
	if err != nil || next.Status != "delivered" {
		t.Fatalf("prompt after settled rejection = %+v, %v", next, err)
	}
}
