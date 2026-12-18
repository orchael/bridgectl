package bridge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type titleRecoveryProbe struct {
	terminalControlProbe
	confirmed bool
	views     map[uint64]TerminalObservation
}

func (p *titleRecoveryProbe) ObserveTerminal(s TerminalSnapshot) TerminalObservation {
	return p.views[s.Sequence]
}
func (p *titleRecoveryProbe) TerminalInterruptConfirmed(session, prompt string, after time.Time, title string) bool {
	return p.confirmed && session == "s" && prompt == "p" && !after.IsZero() && title == "Title"
}
func (*titleRecoveryProbe) TerminalComposerRedrawSequence(string) []byte     { return []byte{0x0c} }
func (*titleRecoveryProbe) TerminalComposerClearTitleSequence(string) []byte { return []byte{0x0b} }

func TestInterruptedTitleRecovery(t *testing.T) {
	title := TerminalObservation{RequireEmptyComposer: true, ManualStopHint: true, ManualInterruptHint: true,
		ComposerRecognized: true, ComposerHasInput: true, ComposerContent: "Title", ComposerDigest: "title-digest"}
	empty := TerminalObservation{RequireEmptyComposer: true, ComposerRecognized: true, ReadyForPrompt: true}
	changed := title
	changed.ComposerDigest = "draft-digest"
	for _, tc := range []struct {
		name                     string
		confirmed, dirty, writer bool
		status                   string
		second                   TerminalObservation
		third                    TerminalObservation
		want                     string
	}{
		{"newer unchanged title", true, false, false, "cancelled", empty, empty, "\x0c"},
		{"newer changed draft", true, false, false, "cancelled", empty, empty, ""},
		{"redraw clears title", true, false, false, "cancelled", empty, empty, "\x0c"},
		{"same title after redraw", true, false, false, "cancelled", title, empty, "\x0c\x0b"},
		{"changed draft after redraw", true, false, false, "cancelled", changed, empty, "\x0c"},
		{"writer takeover during redraw", true, false, false, "cancelled", title, empty, "\x0c"},
		{"no authenticated proof", false, false, false, "cancelled", title, empty, ""},
		{"dirty input", true, true, false, "cancelled", title, empty, ""},
		{"active writer", true, false, true, "cancelled", title, empty, ""},
		{"wrong ledger state", true, false, false, "delivered", title, empty, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			if tc.status == "cancelled" {
				if err := store.CompleteAgentPrompt("s", "p", "cancelled", "p"); err != nil {
					t.Fatal(err)
				}
			}
			file, err := os.CreateTemp(t.TempDir(), "pty")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			screen := newLiveScreen()
			screen.apply(OutputChunk{Seq: 1, Payload: []byte("❯ "), Cols: 80, Rows: 24})
			adapter := &titleRecoveryProbe{confirmed: tc.confirmed, views: map[uint64]TerminalObservation{1: title, 2: tc.second, 3: tc.third}}
			ms := &managedSession{info: SessionInfo{SessionID: "s", Provider: "claude", Cols: 80, Rows: 24, Interaction: Interaction{State: InteractionIdle, Revision: 2}},
				screen: screen, ptmx: file, provider: adapter, terminalInputDirty: tc.dirty,
				interruptedTitle: &interruptedTitleRecovery{promptID: "p", turnID: "p", taskID: "task", digest: "title-digest", writtenAt: time.Now(), sequence: 1, revision: 2}}
			if tc.name == "newer unchanged title" || tc.name == "newer changed draft" {
				screen.apply(OutputChunk{Seq: 2, Payload: []byte("\x1b[1;3H"), Cols: 80, Rows: 24})
				adapter.views[2] = title
				if tc.name == "newer changed draft" {
					adapter.views[2] = changed
				}
				adapter.views[3] = empty
			}
			if tc.writer {
				ms.info.ActiveWriterClientID = "human"
			}
			s := &Supervisor{store: store}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				ms.mu.Lock()
				defer ms.mu.Unlock()
				done <- s.recoverInterruptedTitleLocked(ctx, ms, adapter)
			}()
			waitWrite := func(size int64, seq uint64) {
				t.Helper()
				for {
					fi, err := file.Stat()
					if err != nil {
						t.Fatal(err)
					}
					if fi.Size() == size {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatal("expected editing write")
					case <-time.After(5 * time.Millisecond):
					}
				}
				ms.mu.Lock()
				screen.apply(OutputChunk{Seq: seq, Payload: []byte("\x1b[1;3H"), Cols: 80, Rows: 24})
				if tc.name == "writer takeover during redraw" {
					ms.interruptedTitle = nil
				}
				ms.mu.Unlock()
			}
			if len(tc.want) > 0 {
				if tc.name == "newer unchanged title" {
					waitWrite(1, 3)
				} else {
					waitWrite(1, 2)
				}
			}
			if len(tc.want) > 1 {
				waitWrite(2, 3)
			}
			err = <-done
			wantSuccess := tc.name == "newer unchanged title" || tc.name == "redraw clears title" || tc.name == "same title after redraw"
			if (err == nil) != wantSuccess || err != nil && !errors.Is(err, ErrTerminalStateUnknown) {
				t.Fatalf("recovery error %v", err)
			}
			raw, err := os.ReadFile(file.Name())
			if err != nil || string(raw) != tc.want {
				t.Fatalf("PTY=%q want=%q err=%v", raw, tc.want, err)
			}
		})
	}
}
