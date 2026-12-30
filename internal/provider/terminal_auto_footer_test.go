package provider

import (
	"strings"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestClaudeAutoModeRetainedFooter(t *testing.T) {
	const footer = "  ⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt"
	const done = "✻ Sautéed for 1s · done 10:29 PM"
	divider := strings.Repeat("─", 120)
	for _, tc := range []struct {
		name, status, draft, footer string
		only, finished              bool
	}{
		{"completed", done, "", footer, true, true},
		{"restored", "", "test prompt", footer, true, false},
		{"running", "· Processing… (1s · ↓ 3 tokens)", "", footer, false, false},
		{"stop hook", "✻ Thinking… (running Stop hook · 2s)", "", footer, false, false},
		{"answer only", "● completed", "", footer, true, false},
		{"other mode", done, "", "plan mode (shift+tab to cycle) · esc to interrupt", false, false},
		{"unrecognized suffix", done, "", footer + " · menu", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := bridge.TerminalSnapshot{Sequence: 2, Cols: 120, Rows: 40, CursorCol: 2 + len(tc.draft), CursorRow: 37,
				Text: strings.Repeat("\n", 35) + tc.status + "\n" + divider + "\n❯\u00a0" + tc.draft + "\n" + divider + "\n" + tc.footer}
			v := claudeTerminalInterpreter(s)
			if !v.WorkingIndicator || v.InterruptFooterOnly != tc.only || v.AutoStopHint != tc.finished {
				t.Fatalf("unexpected footer evidence: %+v", v)
			}
			s.Rows++
			if claudeTerminalInterpreter(s).InterruptFooterOnly {
				t.Fatal("accepted footer outside the bottom row")
			}
		})
	}
}
