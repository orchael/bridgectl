package provider

import (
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
