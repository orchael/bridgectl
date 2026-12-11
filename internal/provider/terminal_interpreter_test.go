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
		{"Welcome\n" + divider + "\n❯\n" + divider + "\nstatus", true},
		{"Welcome\n" + divider + "\n❯\u00a0Try \"fix tests\"\n" + divider + "\nstatus", false},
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
		Text: "answer\n" + divider + "\n❯\n" + divider + "\n  plan mode · esc to interrupt"}
	if !claudeTerminalInterpreter(base).WorkingIndicator {
		t.Fatal("documented interrupt hint in provider chrome must identify active turn")
	}
	base.Text = "answer mentions esc to interrupt\n" + divider + "\n❯\n" + divider + "\n  plan mode"
	if claudeTerminalInterpreter(base).WorkingIndicator {
		t.Fatal("assistant transcript must not authorize turn interruption")
	}
}
