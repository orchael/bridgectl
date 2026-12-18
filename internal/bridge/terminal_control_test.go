package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type interruptedDraftProbe struct{ terminalControlProbe }

type restoredInterruptProbe struct{ interruptedDraftProbe }

func (p *restoredInterruptProbe) ObserveTerminal(snapshot TerminalSnapshot) TerminalObservation {
	view := p.interruptedDraftProbe.ObserveTerminal(snapshot)
	view.WorkingIndicator = snapshot.Sequence == 1
	return view
}

func (*interruptedDraftProbe) ObserveTerminal(snapshot TerminalSnapshot) TerminalObservation {
	line := strings.SplitN(snapshot.Text[strings.LastIndex(snapshot.Text, "❯")+len("❯"):], "\n", 2)[0]
	content := strings.TrimSpace(line)
	sum := sha256.Sum256([]byte(content))
	return TerminalObservation{ComposerRecognized: true, ComposerHasInput: content != "", ComposerContent: content,
		ComposerDigest: hex.EncodeToString(sum[:]), ReadyForPrompt: content == "" && snapshot.CursorCol == 2}
}

func TestInterruptedRemoteDraftOnlyClearsExactPrompt(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = read.Close() }()
	defer func() { _ = write.Close() }()
	screen := newLiveScreen()
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("Ready\r\n❯ remote text"), Cols: 80, Rows: 24})
	digest := sha256.Sum256([]byte("remote text"))
	ms := &managedSession{screen: screen, ptmx: write, provider: &interruptedDraftProbe{},
		info:                   SessionInfo{Cols: 80, Rows: 24, Interaction: Interaction{State: InteractionIdle}},
		interruptedDraftDigest: hex.EncodeToString(digest[:])}
	ms.mu.Lock()
	ms.interruptedDraftDigest = strings.Repeat("0", 64)
	if err := clearInterruptedRemoteDraftLocked(context.Background(), ms, ms.provider.(TerminalInteractionProvider)); err != ErrTerminalStateUnknown {
		t.Fatalf("changed draft was cleared: %v", err)
	}
	ms.interruptedDraftDigest = hex.EncodeToString(digest[:])
	done := make(chan byte, 1)
	go func() {
		var key [1]byte
		_, _ = read.Read(key[:])
		done <- key[0]
		ms.mu.Lock()
		screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\x1b[2K❯ "), Cols: 80, Rows: 24})
		ms.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := clearInterruptedRemoteDraftLocked(ctx, ms, ms.provider.(TerminalInteractionProvider)); err != nil {
		if snapshot, snapshotErr := terminalSnapshotLocked(ms); snapshotErr == nil {
			t.Logf("after clear: cursor=%d,%d text=%q view=%+v", snapshot.CursorCol, snapshot.CursorRow, snapshot.Text, ms.provider.(TerminalInteractionProvider).ObserveTerminal(snapshot))
		}
		ms.mu.Unlock()
		t.Fatal(err)
	}
	if ms.interruptedDraftDigest != "" || ms.terminalInputDirty {
		ms.mu.Unlock()
		t.Fatal("cleared draft was not reconciled")
	}
	ms.mu.Unlock()
	if key := <-done; key != 0x15 {
		t.Fatalf("clear key = %#x", key)
	}
}

func TestTerminalInterruptConfirmsExactRestoredRemoteDraft(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	claimed, _, err := store.ClaimAgentPrompt(AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "remote text"})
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
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("Working\r\n❯ "), Cols: 80, Rows: 24})
	ms := &managedSession{info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning,
		Cols: 80, Rows: 24, Interaction: Interaction{State: InteractionWorking}},
		provider: &restoredInterruptProbe{}, ptmx: write, screen: screen,
		terminalTurn: &terminalTurnCorrelation{taskID: "task", promptID: "p", turnID: "p", promptDigest: claimed.ContentDigest, acked: true}}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	if _, err := sup.InterruptTurnWithReceipt(context.Background(), "s", "p"); err != nil {
		t.Fatal(err)
	}
	var key [1]byte
	if _, err := read.Read(key[:]); err != nil || key[0] != 0x1b {
		t.Fatalf("interrupt key = %q, %v", key, err)
	}
	ms.mu.Lock()
	screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\n❯ remote text"), Cols: 80, Rows: 24})
	ms.mu.Unlock()
	deadline := time.After(4 * time.Second)
	for {
		prompt, err := sup.GetAgentPrompt("s", "p")
		if err != nil {
			t.Fatal(err)
		}
		if prompt.Status == "cancelled" {
			ms.mu.Lock()
			defer ms.mu.Unlock()
			if ms.interruptedDraftDigest != claimed.ContentDigest {
				t.Fatal("restored draft was not reserved for exact clearing")
			}
			return
		}
		select {
		case <-deadline:
			t.Fatalf("exact restored draft did not confirm interrupt: %+v", prompt)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

type terminalControlProbe struct{ testProvider }

func (*terminalControlProbe) TerminalControlEnabled(string) bool      { return true }
func (*terminalControlProbe) TerminalInterruptSequence(string) []byte { return []byte{0x1b} }
func (*terminalControlProbe) ObserveTerminal(snapshot TerminalSnapshot) TerminalObservation {
	draft := snapshot.Text[strings.LastIndex(snapshot.Text, "❯")+len("❯"):]
	return TerminalObservation{ReadyForPrompt: strings.HasSuffix(strings.TrimSpace(snapshot.Text), "❯"), ComposerRecognized: strings.Contains(snapshot.Text, "❯"),
		ComposerHasInput: snapshot.CursorCol > 2, ComposerContent: strings.TrimSpace(strings.SplitN(draft, "\n", 2)[0]), ComposerDigest: snapshot.Text, WorkingIndicator: snapshot.Sequence == 1}
}

type ghostControlProbe struct{ terminalControlProbe }

func TestTerminalPromptCancelledWhileWaitingForInputLockWritesNothing(t *testing.T) {
	sup, store, _ := newAgentControlTestSupervisor(t)
	ms := sup.sessions["s"]
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := read.Close(); err != nil {
			t.Error(err)
		}
		if err := write.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Error(err)
		}
	})
	ms.provider = &terminalControlProbe{}
	ms.ptmx = write
	ms.inputMu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := sup.SendAgentPrompt(ctx, AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "hello"})
		done <- err
	}()
	cancel()
	ms.inputMu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expired terminal prompt = %v", err)
	}
	if _, err := store.GetAgentPrompt("s", "p"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expired terminal prompt was claimed: %v", err)
	}
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if n, err := read.Read(b[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("expired terminal prompt wrote PTY byte: n=%d byte=%#x err=%v", n, b[0], err)
	}
}

func TestTerminalInterruptCancelledWhileWaitingForInputLockWritesNothing(t *testing.T) {
	sup, _, _ := newAgentControlTestSupervisor(t)
	ms := sup.sessions["s"]
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := read.Close(); err != nil {
			t.Error(err)
		}
		if err := write.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Error(err)
		}
	})
	screen := newLiveScreen()
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("Working\r\n❯ "), Cols: 80, Rows: 24})
	ms.provider = &terminalControlProbe{}
	ms.ptmx = write
	ms.screen = screen
	ms.info.Cols, ms.info.Rows = 80, 24
	ms.info.Interaction = Interaction{State: InteractionWorking}
	ms.terminalTurn = &terminalTurnCorrelation{turnID: "turn"}
	ms.inputMu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := sup.InterruptTurnWithReceipt(ctx, "s", "turn")
		done <- err
	}()
	cancel()
	ms.inputMu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expired interrupt = %v", err)
	}
	if ms.terminalTurn.interruptRequested {
		t.Fatal("expired interrupt marked turn as interrupted")
	}
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if n, err := read.Read(b[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("expired interrupt wrote PTY byte: n=%d byte=%#x err=%v", n, b[0], err)
	}
}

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
	page, err = sup.GetAgentEvents("s", 0, 128)
	if err != nil {
		t.Fatal(err)
	}
	foundFinal := false
	for _, event := range page.Events {
		if event.Type == "assistant.message" && event.Payload["text"] == "final" {
			foundFinal = true
			if event.Source != "provider-hook" || event.Verification != "observed_transition" {
				t.Fatalf("hook final message claimed native provider acknowledgement: %+v", event)
			}
		}
	}
	if !foundFinal {
		t.Fatal("missing final message from Stop hook")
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

func TestTerminalNotReadyRecordsRefusalWithoutInput(t *testing.T) {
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
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("Choose an option"), Cols: 80, Rows: 24})
	ms := &managedSession{info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning,
		Cols: 80, Rows: 24, Interaction: Interaction{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks"}}},
		provider: &terminalControlProbe{testProvider{id: "claude"}}, ptmx: write, screen: screen}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	req := AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "Review the code"}
	got, err := sup.SendAgentPrompt(context.Background(), req)
	if err != nil || got.Status != "failed" || got.Code != "terminal_not_ready_before_input" || got.TurnID != "" {
		t.Fatalf("expected definitive pre-input receipt: %+v, %v", got, err)
	}
	receipt, err := sup.GetAgentPrompt("s", "p")
	if err != nil || receipt.Code != got.Code || receipt.Content != "" {
		t.Fatalf("durable receipt: %+v, %v", receipt, err)
	}
	ms.screen = newLiveScreen()
	ms.screen.apply(OutputChunk{Seq: 2, Payload: []byte("Ready\r\n❯"), Cols: 80, Rows: 24})
	if replay, err := sup.SendAgentPrompt(context.Background(), req); err != nil || replay.Code != got.Code {
		t.Fatalf("same IDs must only return prior receipt: %+v, %v", replay, err)
	}
	ms.info.ActiveWriterClientID = "local"
	req.PromptID, req.IdempotencyKey = "p2", "key2"
	if _, err := sup.SendAgentPrompt(context.Background(), req); !errors.Is(err, ErrWriterConflict) {
		t.Fatalf("active writer fence: %v", err)
	}
	if _, err := sup.GetAgentPrompt("s", "p2"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("writer refusal unexpectedly created a receipt: %v", err)
	}
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}
	if raw, err := io.ReadAll(read); err != nil || len(raw) != 0 {
		t.Fatalf("unexpected PTY writes: %q, %v", raw, err)
	}
}

type manualModeControlProbe struct {
	terminalControlProbe
	draft string
}

func (p *manualModeControlProbe) ObserveTerminal(snapshot TerminalSnapshot) TerminalObservation {
	if snapshot.Sequence == 1 {
		return TerminalObservation{RequireEmptyComposer: true, ReadyForPrompt: true, ComposerRecognized: true}
	}
	return TerminalObservation{RequireEmptyComposer: true, WrappedManualDraft: true, ComposerRecognized: true,
		ComposerHasInput: true, ComposerContent: p.draft}
}

func TestManualModeEnterRequiresVerifiedStableDraft(t *testing.T) {
	a, b, c, d, e := strings.Repeat("a", 75), strings.Repeat("b", 19), strings.Repeat("c", 72), strings.Repeat("d", 74), strings.Repeat("e", 46)
	multiline := a + " " + b + "\n" + c + " " + d + " " + e
	display := strings.Join([]string{a, "  " + b, "  " + c, "  " + d, "  " + e}, "\n")
	for _, tc := range []struct {
		name, draft, content   string
		guarded, writer, enter bool
	}{
		{"exact wrapped draft", "abcd\n efgh", "abcdefgh", true, false, true},
		{"changed byte", "abcd\n efgi", "abcdefgh", true, false, false},
		{"changed whitespace", "abcd\n  efgh", "abcdefgh", true, false, false},
		{"missing display indent", "abcd\nefgh", "abcdefgh", true, false, false},
		{"missing guard", "abcd\n efgh", "abcdefgh", false, false, false},
		{"local writer", "abcd\n efgh", "abcdefgh", true, true, false},
		{"captured multiline", display, multiline, true, false, true},
		{"captured changed hard-line indentation", strings.Replace(display, "\n  "+c, "\n   "+c, 1), multiline, true, false, false},
		{"captured multiline missing guard", display, multiline, false, false, false},
		{"captured multiline competing writer", display, multiline, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pty, err := os.CreateTemp(t.TempDir(), "pty")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pty.Close() }()
			screen := newLiveScreen()
			screen.apply(OutputChunk{Seq: 1, Payload: []byte("❯ "), Cols: 80, Rows: 24})
			ms := &managedSession{ptmx: pty, screen: screen, info: SessionInfo{Cols: 80, Rows: 24, Interaction: Interaction{State: InteractionIdle}}}
			ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			var written int
			var observed terminalPromptDeliveryObservation
			go func() {
				ms.mu.Lock()
				defer ms.mu.Unlock()
				done <- deliverTerminalPromptLocked(ctx, ms, &manualModeControlProbe{draft: tc.draft}, tc.content, tc.guarded, &written, &observed)
			}()
			paste := "\x1b[200~" + tc.content + "\x1b[201~"
			for {
				info, err := pty.Stat()
				if err != nil {
					t.Fatal(err)
				}
				if info.Size() == int64(len(paste)) {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("no bracketed paste")
				case <-time.After(5 * time.Millisecond):
				}
			}
			ms.mu.Lock()
			screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\n❯ abcdefgh"), Cols: 80, Rows: 24})
			if tc.writer {
				ms.info.ActiveWriterClientID = "local"
			}
			ms.mu.Unlock()
			err = <-done
			want := paste
			if tc.enter {
				want += "\r"
			}
			raw, readErr := os.ReadFile(pty.Name())
			if readErr != nil || string(raw) != want || (err == nil) != tc.enter || observed.RenderedMatches != tc.enter {
				t.Fatalf("PTY=%q err=%v read=%v observed=%+v", raw, err, readErr, observed)
			}
		})
	}
}

// Model a manual-mode title hint that remains visible when the cursor
// returns to column two. It must never authorize a second prompt.
type manualStopProbe struct{ terminalControlProbe }

func (*manualStopProbe) ObserveTerminal(s TerminalSnapshot) TerminalObservation {
	return TerminalObservation{RequireEmptyComposer: true, ComposerRecognized: true, ComposerHasInput: true,
		ManualStopHint: s.CursorCol == 2, WorkingIndicator: s.Sequence == 1}
}

func TestVerifiedManualStopWithTitleHint(t *testing.T) {
	for _, beforeHook := range []bool{false, true} {
		t.Run(fmt.Sprintf("title_before_hook_%v", beforeHook), func(t *testing.T) {
			testVerifiedManualStopWithTitleHint(t, beforeHook)
		})
	}
}

func testVerifiedManualStopWithTitleHint(t *testing.T, beforeHook bool) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	p, claimed, err := store.ClaimAgentPrompt(AgentPrompt{SessionID: "s", TaskID: "task", PromptID: "p", IdempotencyKey: "key", Content: "wrapped test"})
	if err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	p.Status, p.TurnID = "delivered", "p"
	if err := store.UpdateAgentPrompt(p); err != nil {
		t.Fatal(err)
	}
	screen := newLiveScreen()
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("working"), Cols: 80, Rows: 24})
	probe := &manualStopProbe{}
	ms := &managedSession{info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning, Cols: 80, Rows: 24}, screen: screen, provider: probe,
		terminalTurn: &terminalTurnCorrelation{taskID: "task", promptID: "p", turnID: "p"}}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	for _, event := range []Interaction{
		{State: InteractionWorking, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "UserPromptSubmit", PromptVerified: true}},
		{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "Stop", FinalMessage: "blocked"}},
		{State: InteractionWorking, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "PreToolUse"}},
		{State: InteractionIdle, Evidence: InteractionEvidence{Source: "claude-hooks", Signal: "Stop", FinalMessage: "verified answer"}},
	} {
		if beforeHook && event.Evidence.FinalMessage == "verified answer" {
			ms.mu.Lock()
			screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\n❯\u00a0 Title hint\x1b[2;3H"), Cols: 80, Rows: 24})
			ms.mu.Unlock()
		}
		if err := sup.UpdateInteraction("s", event); err != nil {
			t.Fatal(err)
		}
	}
	ms.mu.Lock()
	if !beforeHook {
		screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\n❯\u00a0 Title hint\x1b[2;3H"), Cols: 80, Rows: 24})
	}
	ready := terminalPromptReadyLocked(ms, probe)
	ms.mu.Unlock()
	if ready {
		t.Fatal("title hint authorized input")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := sup.GetAgentPrompt("s", "p")
		if err != nil {
			t.Fatal(err)
		}
		if got.Status == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Stop did not settle prompt: %+v", got)
		}
		time.Sleep(25 * time.Millisecond)
	}
	result, err := sup.GetAgentTurnResult("s", "p")
	if err != nil || result.Status != "completed" || result.Text != "verified answer" || result.Gap {
		t.Fatalf("result = %+v, %v", result, err)
	}
	page, err := sup.GetAgentEvents("s", 0, 16)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, event := range page.Events {
		kinds = append(kinds, event.Type)
	}
	if strings.Join(kinds, ",") != "prompt.verified,turn.started,assistant.message,turn.completed" {
		t.Fatalf("events = %v", kinds)
	}
}

func TestManualStopTitleRequiresCorroboration(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*managedSession, *terminalTurnCorrelation, *TerminalSnapshot)
	}{
		{"unverified submit", func(_ *managedSession, t *terminalTurnCorrelation, _ *TerminalSnapshot) { t.promptVerified = false }},
		{"missing answer", func(_ *managedSession, t *terminalTurnCorrelation, _ *TerminalSnapshot) { t.stopCandidate = "" }},
		{"interrupt", func(_ *managedSession, t *terminalTurnCorrelation, _ *TerminalSnapshot) { t.interruptRequested = true }},
		{"local draft", func(m *managedSession, _ *terminalTurnCorrelation, _ *TerminalSnapshot) { m.terminalInputDirty = true }},
		{"writer", func(m *managedSession, _ *terminalTurnCorrelation, _ *TerminalSnapshot) {
			m.info.ActiveWriterClientID = "writer"
		}},
		{"stale frame", func(_ *managedSession, _ *terminalTurnCorrelation, s *TerminalSnapshot) { s.Sequence = 36 }},
		{"still working", func(_ *managedSession, t *terminalTurnCorrelation, s *TerminalSnapshot) {
			t.stopSequence = 0
			s.Sequence = 1
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := &managedSession{}
			turn := &terminalTurnCorrelation{promptVerified: true, stopCandidate: "answer", stopSequence: 37}
			snapshot := TerminalSnapshot{CursorCol: 2, Sequence: 38}
			tc.change(ms, turn, &snapshot)
			if terminalStopReadyLocked(ms, turn, snapshot, &manualStopProbe{}) {
				t.Fatal("unsafe terminal confirmation")
			}
		})
	}
}

type manualInterruptProbe struct{ terminalControlProbe }

func (*manualInterruptProbe) ObserveTerminal(snapshot TerminalSnapshot) TerminalObservation {
	if snapshot.Sequence == 1 {
		return TerminalObservation{WorkingIndicator: true}
	}
	return TerminalObservation{ManualInterruptHint: true, ManualStopHint: true, ComposerRecognized: true,
		ComposerHasInput: true, RequireEmptyComposer: true, ComposerContent: "Title"}
}

func (*manualInterruptProbe) TerminalInterruptConfirmed(session, prompt string, after time.Time, title string) bool {
	return session == "s" && prompt == "p" && !after.IsZero() && title == "Title"
}

func TestManualInterruptSettlesExactTurnWithoutFreeingComposer(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	prompt, _, err := store.ClaimAgentPrompt(AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "work"})
	if err != nil {
		t.Fatal(err)
	}
	prompt.Status, prompt.TurnID = "delivered", "p"
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	pty, err := os.CreateTemp(t.TempDir(), "pty")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pty.Close() }()
	screen := newLiveScreen()
	screen.apply(OutputChunk{Seq: 1, Payload: []byte("working"), Cols: 80, Rows: 24})
	adapter := &manualInterruptProbe{}
	ms := &managedSession{info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning, Cols: 80, Rows: 24,
		Interaction: Interaction{State: InteractionWorking, Evidence: InteractionEvidence{Source: "claude-hooks"}}},
		provider: adapter, ptmx: pty, screen: screen,
		terminalTurn: &terminalTurnCorrelation{taskID: "task", promptID: "p", turnID: "p", acked: true, promptVerified: true}}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{"s": ms}}
	if _, err := sup.InterruptTurnWithReceipt(context.Background(), "s", "wrong"); !errors.Is(err, ErrPendingRequestMismatch) {
		t.Fatalf("wrong turn: %v", err)
	}
	receipt, err := sup.InterruptTurnWithReceipt(context.Background(), "s", "p")
	if err != nil || !receipt.TerminalInputDelivered || receipt.ProviderAccepted {
		t.Fatalf("write receipt = %+v %v", receipt, err)
	}
	if _, err := sup.InterruptTurnWithReceipt(context.Background(), "s", "p"); !errors.Is(err, ErrPendingRequestMismatch) {
		t.Fatalf("duplicate interrupt: %v", err)
	}
	ms.mu.Lock()
	screen.apply(OutputChunk{Seq: 2, Payload: []byte("\r\nTitle"), Cols: 80, Rows: 24})
	ms.mu.Unlock()
	deadline := time.After(5 * time.Second)
	for {
		prompt, err = store.GetAgentPrompt("s", "p")
		if err != nil {
			t.Fatal(err)
		}
		if prompt.Status == "cancelled" {
			break
		}
		select {
		case <-deadline:
			t.Fatal("transcript-confirmed interrupt failed to settle")
		case <-time.After(25 * time.Millisecond):
		}
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if terminalPromptReadyLocked(ms, adapter) || ms.interruptedDraftDigest != "" || ms.terminalTurn != nil {
		t.Fatal("cancellation either granted input or left the terminal turn attached")
	}
	page, err := store.LoadAgentEvents("s", 0, 10)
	if err != nil || len(page.Events) != 1 || page.Events[0].Type != "turn.interrupted" || page.Events[0].TaskID != "task" {
		t.Fatalf("unexpected cancellation journal: %+v %v", page, err)
	}
}

func TestWrappedManualDraftExactLogicalNewlines(t *testing.T) {
	a, b, c, d, e := strings.Repeat("a", 75), strings.Repeat("b", 19), strings.Repeat("c", 72), strings.Repeat("d", 74), strings.Repeat("e", 46)
	expected := a + " " + b + "\n" + c + " " + d + " " + e
	display := strings.Join([]string{a, "  " + b, "  " + c, "  " + d, "  " + e}, "\n")
	if len(expected) != 290 || len(display) != 298 {
		t.Fatalf("bad captured fixture lengths: %d/%d", len(expected), len(display))
	}
	for _, tc := range []struct {
		name, draft, expected string
		match                 bool
	}{
		{"captured multiline", display, expected, true},
		{"captured missing hard indent", strings.Replace(display, "\n  "+c, "\n "+c, 1), expected, false},
		{"captured changed byte", strings.Replace(display, "ccc", "ccx", 1), expected, false},
		{"captured extra hard indent", strings.Replace(display, "\n  "+c, "\n   "+c, 1), expected, false},
		{"captured missing soft space", strings.Replace(display, "\n  "+b, "\n "+b, 1), expected, false},
		{"leading whitespace", "abc\n    def", "abc\n  def", true},
		{"missing leading whitespace", "abc\n   def", "abc\n  def", false},
		{"extra leading whitespace", "abc\n     def", "abc\n  def", false},
		{"repeated soft spaces", "abc\n    def", "abc   def", true},
		{"collapsed soft spaces", "abc\n   def", "abc   def", false},
		{"literal tab preserved", "abc\n  \tdef", "abc\n\tdef", true},
		{"tab expanded", "abc\n    def", "abc\n\tdef", false},
		{"explicit empty line", "abc\n  \n  def", "abc\n\ndef", true},
		{"empty line omitted", "abc\n  def", "abc\n\ndef", false},
		{"empty row inserted", "abc\n \n def", "abcdef", false},
		{"empty row appended", "abc\n ", "abc", false},
		{"soft wrap", "abc\n def", "abcdef", true},
		{"logical newline changed", "abc\n def", "abc\ndef", false},
		{"foreign prefix", "draft abc\n  def", "abc\ndef", false},
		{"foreign suffix", "abc\n  def draft", "abc\ndef", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := matchesWrappedManualDraft(tc.draft, tc.expected); got != tc.match {
				t.Fatalf("matched=%v want=%v", got, tc.match)
			}
		})
	}
}
