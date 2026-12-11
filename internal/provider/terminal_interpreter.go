package provider

import (
	"strings"

	"github.com/orchael/bridgectl/internal/bridge"
)

// claudeTerminalInterpreter recognizes only Claude Code's empty composer in
// the emulated screen. Request menus and transcript content never authorize
// input. The hook state provides the independent idle signal at dispatch.
func claudeTerminalInterpreter(snapshot bridge.TerminalSnapshot) bridge.TerminalObservation {
	if snapshot.Sequence == 0 || snapshot.Cols < 40 || snapshot.Rows < 10 || snapshot.CursorCol < 2 || snapshot.CursorCol >= int(snapshot.Cols) {
		return bridge.TerminalObservation{}
	}
	lines := strings.Split(snapshot.Text, "\n")
	if snapshot.CursorRow < 1 || snapshot.CursorRow+1 >= len(lines) {
		return bridge.TerminalObservation{}
	}
	line := lines[snapshot.CursorRow]
	composer := strings.HasPrefix(line, "❯\u00a0") || strings.HasPrefix(line, "❯ ") || strings.TrimSpace(line) == "❯"
	if !composer ||
		strings.Count(lines[snapshot.CursorRow-1], "─") < int(snapshot.Cols)/2 ||
		strings.Count(lines[snapshot.CursorRow+1], "─") < int(snapshot.Cols)/2 {
		return bridge.TerminalObservation{}
	}
	// Claude renders the stop hint in provider chrome below the lower
	// separator while a turn is active. Transcript text cannot set this.
	working := snapshot.CursorRow+2 < len(lines) && strings.Contains(lines[snapshot.CursorRow+2], "esc to interrupt")
	for row := snapshot.CursorRow - 5; row < snapshot.CursorRow-1; row++ {
		if row < 0 {
			continue
		}
		status := strings.TrimSpace(lines[row])
		if strings.Contains(status, "…") && (strings.HasPrefix(status, "✻") || strings.HasPrefix(status, "✽") || strings.HasPrefix(status, "✢") || strings.HasPrefix(status, "✳") || strings.HasPrefix(status, "·") || strings.HasPrefix(status, "*") || strings.Contains(status, "tokens")) {
			working = true
		}
	}
	return bridge.TerminalObservation{ReadyForPrompt: strings.TrimSpace(line) == "❯" && snapshot.CursorCol == 2,
		ComposerRecognized: true, WorkingIndicator: working, Evidence: "claude-pty-composer"}
}
