package provider

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestClaudeTerminalInterpreterFailsClosed(t *testing.T) {
	base := bridge.TerminalSnapshot{Sequence: 1, Cols: 80, Rows: 24, CursorCol: 2, CursorRow: 2}
	divider := strings.Repeat("─", 80)
	for _, tc := range []struct {
		screen string
		ready  bool
	}{
		{"Welcome\n" + divider + "\n❯\n" + divider + "\nplan mode on (shift+tab to cycle)", true},
		{"Welcome\n" + divider + "\n❯\u00a0Try \"fix tests\"\n" + divider + "\nplan mode on (shift+tab to cycle)", false},
		{"Welcome\n" + divider + "\n❯\u00a0 Claude Code\n" + divider + "\n  -- INSERT -- ⏸ manual mode on", false},
		{"Welcome\n" + divider + "\n❯\u00a0[Pasted text #1 +24 lines]\n" + divider + "\n  paste again to expand", false},
		{"The assistant wrote ❯", false},
		{"Approve this command?\n" + divider + "\n❯ 1. Yes\n" + divider, false},
		{"x\n" + divider + "\n❯ typed content\n" + divider, false},
		{"x\n" + divider + "\n❯\nUnexpected footer", false},
	} {
		base.Text = tc.screen
		if got := claudeTerminalInterpreter(base).ReadyForPrompt; got != tc.ready {
			t.Errorf("screen %q: ready %v", tc.screen, got)
		}
	}
}

func TestClaudeTerminalInterpreterActiveTurnChrome(t *testing.T) {
	divider := strings.Repeat("─", 80)
	base := bridge.TerminalSnapshot{Sequence: 1, Cols: 80, Rows: 24, CursorCol: 2, CursorRow: 2,
		Text: "answer\n" + divider + "\n❯\n" + divider + "\n  plan mode (shift+tab to cycle) · esc to interrupt"}
	if !claudeTerminalInterpreter(base).WorkingIndicator {
		t.Fatal("documented interrupt hint in provider chrome must identify active turn")
	}
	base.Text = "answer mentions esc to interrupt\n" + divider + "\n❯\n" + divider + "\n  plan mode (shift+tab to cycle)"
	if claudeTerminalInterpreter(base).WorkingIndicator {
		t.Fatal("assistant transcript must not authorize turn interruption")
	}
}

func TestClaudeTerminalInterpreterWrappedComposer(t *testing.T) {
	for _, cols := range []uint32{40, 80, 120} {
		divider := strings.Repeat("─", int(cols))
		snapshot := bridge.TerminalSnapshot{Sequence: 2, Cols: cols, Rows: 24, CursorCol: 1, CursorRow: 3,
			Text: "answer\n" + divider + "\n❯ first line of prompt\ncontinuation\n" + divider + "\nplan mode on (shift+tab to cycle)"}
		view := claudeTerminalInterpreter(snapshot)
		if !view.ComposerRecognized || !view.ComposerHasInput || view.ReadyForPrompt || view.ComposerDigest == "" {
			t.Fatalf("wrapped composer at %d cols = %+v", cols, view)
		}
	}
}

func TestClaudeManualModeFooter(t *testing.T) {
	const footer = "⏸ manual mode on · ? for shortcuts · ← for agents"
	divider := strings.Repeat("─", 80)
	for _, tc := range []struct {
		name, composer, bottom, footer string
		col                            int
		recognized, ready              bool
	}{
		{"captured footer", "❯", divider, footer, 2, true, true},
		{"draft at start of line", "❯ human draft", divider, footer, 2, true, false},
		{"selection menu", "❯ 1. Yes", divider, "Enter to select", 2, false, false},
		{"footer in transcript", "❯", footer, "Enter to select", 2, false, false},
		{"partial footer", "❯", divider, "⏸ manual mode on", 2, false, false},
		{"cursor elsewhere", "❯", divider, footer, 4, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := bridge.TerminalSnapshot{Sequence: 1, Cols: 80, Rows: 24, CursorCol: tc.col, CursorRow: 21,
				Text: strings.Repeat("\n", 20) + divider + "\n" + tc.composer + "\n" + tc.bottom + "\n" + tc.footer}
			got := claudeTerminalInterpreter(snapshot)
			if got.ComposerRecognized != tc.recognized || got.ReadyForPrompt != tc.ready {
				t.Fatalf("unexpected observation: %+v", got)
			}
		})
	}
}

func TestClaudeManualFooterAfterPermission(t *testing.T) {
	const footer = "⏸ manual mode on · ? for shortcuts"
	divider := strings.Repeat("─", 140)
	for _, tc := range []struct {
		name, composer, footer string
		alt                    bool
		col, rows              int
		ready                  bool
	}{
		{"observed idle", "❯\u00a0", footer, true, 2, 48, true},
		{"draft", "❯ human draft", footer, true, 2, 48, false},
		{"inline title", "❯\u00a0 title", footer, true, 2, 48, false},
		{"wrong column", "❯", footer, true, 3, 48, false},
		{"not at bottom", "❯", footer, true, 2, 49, false},
		{"not alternate screen", "❯", footer, false, 2, 48, false},
		{"unknown suffix", "❯", footer + " · other", true, 2, 48, false},
		{"working", "❯", "⏸ manual mode on · esc to interrupt", true, 2, 48, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := bridge.TerminalSnapshot{Sequence: 1, Cols: 140, Rows: uint32(tc.rows), AltScreen: tc.alt,
				CursorRow: 45, CursorCol: tc.col,
				Text: strings.Repeat("\n", 44) + divider + "\n" + tc.composer + "\n" + divider + "\n  " + tc.footer}
			got := claudeTerminalInterpreter(frame)
			if got.ReadyForPrompt != tc.ready || got.ComposerRecognized != tc.ready ||
				got.RequireEmptyComposer != tc.ready || got.ManualStopHint || got.ManualInterruptHint {
				t.Fatalf("unexpected post-permission observation: %+v", got)
			}
		})
	}
}

func TestClaudeCapturedManualModeTransition(t *testing.T) {
	const full = "⏸ manual mode on · ? for shortcuts · ← for agents"
	const short = "⏸ manual mode on"
	divider := strings.Repeat("─", 80)
	// Preserve the captured row/column geometry with synthetic draft text.
	draft := []string{"❯ " + strings.Repeat("a", 72), " " + strings.Repeat("b", 72), " " + strings.Repeat("c", 72), " " + strings.Repeat("d", 72), " " + strings.Repeat("e", 12)}
	empty := bridge.TerminalSnapshot{Sequence: 18, Rows: 24, Cols: 80, AltScreen: true, CursorRow: 21, CursorCol: 2,
		Text: strings.Repeat("\n", 20) + divider + "\n❯\n" + divider + "\n" + full}
	populated := bridge.TerminalSnapshot{Sequence: 19, Rows: 24, Cols: 80, AltScreen: true, CursorRow: 21, CursorCol: 13,
		Text: strings.Repeat("\n", 16) + divider + "\n" + strings.Join(draft, "\n") + "\n" + divider + "\n" + short}
	if got := claudeTerminalInterpreter(empty); !got.ReadyForPrompt || got.ComposerHasInput || got.WrappedManualDraft {
		t.Fatalf("empty frame: %+v", got)
	}
	if got := claudeTerminalInterpreter(populated); !got.ComposerRecognized || !got.ComposerHasInput || !got.WrappedManualDraft ||
		got.ReadyForPrompt || got.ComposerContent != strings.Join(draft, "\n")[len("❯ "):] {
		t.Fatalf("populated frame: %+v", got)
	}
	for _, tc := range []struct {
		name string
		edit func(*bridge.TerminalSnapshot)
	}{
		{"short footer on empty", func(s *bridge.TerminalSnapshot) { *s = empty; s.Text = strings.Replace(s.Text, full, short, 1) }},
		{"footer outside chrome", func(s *bridge.TerminalSnapshot) { s.Text += "\n" + short; s.Text = "\n" + s.Text }},
		{"not alternate screen", func(s *bridge.TerminalSnapshot) { s.AltScreen = false }},
		{"selection menu", func(s *bridge.TerminalSnapshot) { s.Text = strings.Replace(s.Text, short, "Enter to select", 1) }},
		{"cursor off final row", func(s *bridge.TerminalSnapshot) { s.CursorRow-- }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := populated
			tc.edit(&s)
			if got := claudeTerminalInterpreter(s); got.ComposerRecognized || got.ReadyForPrompt {
				t.Fatalf("unexpected composer: %+v", got)
			}
		})
	}
}

func TestClaudeManualStopTitleRemainsOccupied(t *testing.T) {
	const footer = "⏸ manual mode on · ? for shortcuts · ← for agents"
	const title = "❯\u00a0 Wrapped composer acceptance test"
	divider := strings.Repeat("─", 80)
	for _, tc := range []struct {
		name, line, footer string
		col                int
		alt, hint          bool
	}{
		{"idle title", title, footer, 2, true, true},
		{"active redraw", title, "⏸ manual mode on · esc to interrupt · ← for agents", 35, true, false},
		{"editable draft", "❯ human draft", footer, 2, true, false},
		{"cursor inside", title, footer, 3, true, false},
		{"short footer", title, "⏸ manual mode on", 2, true, false},
		{"main screen", title, footer, 2, false, false},
		{"selection menu", title, "Enter to select", 2, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := bridge.TerminalSnapshot{Sequence: 38, Rows: 24, Cols: 80, AltScreen: tc.alt, CursorRow: 21, CursorCol: tc.col,
				Text: strings.Repeat("\n", 20) + divider + "\n" + tc.line + "\n" + divider + "\n" + tc.footer}
			v := claudeTerminalInterpreter(frame)
			if v.ManualStopHint != tc.hint || v.ReadyForPrompt || tc.hint && (!v.ComposerHasInput || !v.RequireEmptyComposer) {
				t.Fatalf("view = %+v", v)
			}
		})
	}
}

func TestClaudeCapturedActiveManualModeFooter(t *testing.T) {
	const active = "⏸ manual mode on · esc to interrupt · ← for agents"
	const idle = "⏸ manual mode on · ? for shortcuts · ← for agents"
	divider := strings.Repeat("─", 80)
	captured := bridge.TerminalSnapshot{Sequence: 117, Rows: 24, Cols: 80, AltScreen: true, CursorRow: 21, CursorCol: 2,
		Text: strings.Repeat("\n", 20) + divider + "\n❯\n" + divider + "\n" + active}
	for _, sequence := range []uint64{117, 118} {
		captured.Sequence = sequence
		if got := claudeTerminalInterpreter(captured); got != (bridge.TerminalObservation{WorkingIndicator: true}) {
			t.Fatalf("frame %d must report working only: %+v", sequence, got)
		}
	}
	for _, tc := range []struct {
		name string
		edit func(*bridge.TerminalSnapshot)
	}{
		{"idle", func(s *bridge.TerminalSnapshot) { s.Text = strings.Replace(s.Text, active, idle, 1) }},
		{"transcript", func(s *bridge.TerminalSnapshot) {
			s.Text = active + strings.Replace(s.Text, active, idle, 1)
		}},
		{"draft", func(s *bridge.TerminalSnapshot) { s.Text = strings.Replace(s.Text, "❯", "❯ retained draft", 1) }},
		{"selection menu", func(s *bridge.TerminalSnapshot) { s.Text = strings.Replace(s.Text, "❯", "❯ 1. Yes", 1) }},
		{"missing divider", func(s *bridge.TerminalSnapshot) { s.Text = strings.Replace(s.Text, divider, "", 1) }},
		{"wrong row", func(s *bridge.TerminalSnapshot) { s.Rows++ }},
		{"wrong column", func(s *bridge.TerminalSnapshot) { s.CursorCol++ }},
		{"primary screen", func(s *bridge.TerminalSnapshot) { s.AltScreen = false }},
		{"footer suffix", func(s *bridge.TerminalSnapshot) { s.Text += " · choose an option" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := captured
			tc.edit(&s)
			if got := claudeTerminalInterpreter(s); got.WorkingIndicator {
				t.Fatalf("unexpected working evidence: %+v", got)
			}
		})
	}
}

func TestClaudeCapturedInterruptReplay(t *testing.T) {
	raw, err := os.ReadFile("../claudehooks/testdata/interrupt-replay/frames.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var frame struct {
			Snapshot bridge.TerminalSnapshot
			Want     bridge.TerminalObservation
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatal(err)
		}
		got := claudeTerminalInterpreter(frame.Snapshot)
		if got.WorkingIndicator != frame.Want.WorkingIndicator || got.ComposerRecognized != frame.Want.ComposerRecognized ||
			got.ComposerHasInput != frame.Want.ComposerHasInput || got.ReadyForPrompt != frame.Want.ReadyForPrompt ||
			got.ManualStopHint != frame.Want.ManualStopHint || got.ManualInterruptHint != (frame.Snapshot.Sequence == 63) {
			t.Fatalf("frame %d: %+v", frame.Snapshot.Sequence, got)
		}
	}
}

// DEV comment 7797267225 supplied five visual rows. Cursor and screen
// sequence are reconstructed test inputs, rather than captured PTY metadata.
func TestClaudeCapturedMultilineComposer(t *testing.T) {
	a, b, c, d, e := strings.Repeat("a", 75), strings.Repeat("b", 19), strings.Repeat("c", 72), strings.Repeat("d", 74), strings.Repeat("e", 46)
	rows := make([]string, 24)
	rows[16], rows[22] = strings.Repeat("─", 80), strings.Repeat("─", 80)
	copy(rows[17:22], []string{"❯\u00a0" + a, "  " + b, "  " + c, "  " + d, "  " + e})
	rows[23] = "  ⏸ manual mode on"
	snapshot := bridge.TerminalSnapshot{Text: strings.Join(rows, "\n"), Cols: 80, Rows: 24, CursorRow: 21, CursorCol: 48, Sequence: 1, AltScreen: true}
	view := claudeTerminalInterpreter(snapshot)
	draft := strings.Join([]string{a, "  " + b, "  " + c, "  " + d, "  " + e}, "\n")
	if !view.ComposerRecognized || !view.WrappedManualDraft || !view.ComposerHasInput || view.ReadyForPrompt || len(view.ComposerContent) != 298 || view.ComposerContent != draft {
		t.Fatalf("multiline capture: %+v", view)
	}
}

// DEV follow-up 7828896306 corrected the history preview. The final frame
// had an idle footer and occupied title. The active footer must remain
// working-only even when the earlier interrupt banner is visible.
func TestClaudeRecurringInterruptFrameGeometry(t *testing.T) {
	rows := make([]string, 24)
	rows[18] = "  ⎿ \u00a0Interrupted · What should Claude do instead?"
	rows[19] = "   ✘ Auto-update failed: no write permission to npm prefix · Run claude doctor"
	rows[20], rows[22] = strings.Repeat("─", 80), strings.Repeat("─", 80)
	rows[21] = "❯\u00a0 " + strings.Repeat("x", 33)
	rows[23] = "  ⏸ manual mode on · ? for shortcuts · ← for agents"
	snapshot := bridge.TerminalSnapshot{Text: strings.Join(rows, "\n"), Sequence: 56, Rows: 24, Cols: 80, AltScreen: true, CursorRow: 21, CursorCol: 2}
	view := claudeTerminalInterpreter(snapshot)
	if !view.ManualInterruptHint || !view.ComposerHasInput || view.ReadyForPrompt || view.WorkingIndicator {
		t.Fatalf("reconstructed final frame: %+v", view)
	}
	// Reconstruct the same provider chrome with no warning and a two-row
	// warning. The exact title remains occupied and the transcript still
	// must prove cancellation before the supervisor can settle anything.
	banner, warning := rows[18], rows[19]
	for _, tc := range []struct {
		name  string
		above []string
		want  bool
	}{
		{"no warning", []string{"", "", banner}, true},
		{"wrapped warning", []string{banner, "   ✘ Auto-update failed: no write permission to npm prefix", "   · Run claude doctor"}, true},
		{"unrelated content", []string{"", banner, "other transcript text"}, false},
		{"wrong banner", []string{"", "", "Interrupted · What should Claude do instead?"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy(rows[17:20], tc.above)
			snapshot.Text = strings.Join(rows, "\n")
			got := claudeTerminalInterpreter(snapshot)
			if got.ManualInterruptHint != tc.want || got.ReadyForPrompt || !got.ComposerHasInput {
				t.Fatalf("interrupt geometry: %+v", got)
			}
		})
	}
	rows[17], rows[18], rows[19] = "", banner, warning
	rows[21] = "❯\u00a0"
	rows[23] = "  ⏸ manual mode on · esc to interrupt · ← for agents"
	snapshot.Text = strings.Join(rows, "\n")
	if got := claudeTerminalInterpreter(snapshot); got != (bridge.TerminalObservation{WorkingIndicator: true}) {
		t.Fatalf("active footer incorrectly grants interrupt settlement: %+v", got)
	}
}
