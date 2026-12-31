package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/orchael/bridgectl/internal/bridge"
)

// claudeTerminalInterpreter recognizes Claude Code's bounded composer region
// in the emulated screen. Request menus and transcript content never
// authorize input. The hook state supplies the independent idle signal.
func claudeTerminalInterpreter(snapshot bridge.TerminalSnapshot) bridge.TerminalObservation {
	if snapshot.Sequence == 0 || snapshot.Cols < 40 || snapshot.Rows < 10 || snapshot.CursorCol < 0 || snapshot.CursorCol >= int(snapshot.Cols) {
		return bridge.TerminalObservation{}
	}
	lines := strings.Split(snapshot.Text, "\n")
	if snapshot.CursorRow < 1 || snapshot.CursorRow+1 >= len(lines) {
		return bridge.TerminalObservation{}
	}
	separator := func(row int) bool {
		return row >= 0 && row < len(lines) && strings.Count(lines[row], "─") >= int(snapshot.Cols)/2 && strings.Trim(lines[row], "─ ") == ""
	}
	first, bottom := -1, -1
	for top := snapshot.CursorRow - 1; top >= 0; top-- {
		if !separator(top) || top+1 >= len(lines) || !strings.HasPrefix(lines[top+1], "❯") {
			continue
		}
		for candidate := snapshot.CursorRow + 1; candidate < len(lines); candidate++ {
			if separator(candidate) && candidate > top+1 {
				first, bottom = top+1, candidate
				break
			}
		}
		break
	}
	if first < 0 || bottom < 0 || snapshot.CursorRow >= bottom {
		return bridge.TerminalObservation{}
	}
	// Menus can also have separator rows and a leading selection glyph.
	// Require Claude's composer mode footer before any terminal control.
	if bottom+1 >= len(lines) {
		return bridge.TerminalObservation{}
	}
	footer := lines[bottom+1]
	if strings.TrimSpace(footer) == "⏸ manual mode on · esc to interrupt · ← for agents" {
		// This captured manual-mode footer is working evidence only. It
		// provides neither a writable composer nor an idle Stop hint.
		if snapshot.AltScreen && bottom+2 == int(snapshot.Rows) && first+1 == bottom &&
			snapshot.CursorRow == first && snapshot.CursorCol == 2 && strings.TrimSpace(lines[first]) == "❯" {
			return bridge.TerminalObservation{WorkingIndicator: true}
		}
		return bridge.TerminalObservation{}
	}
	// Claude Code 2.1.332 can drop the agents hint after a permission
	// decision. Only recognize the observed empty, bottom-aligned composer.
	afterPermission := strings.TrimSpace(footer) == "⏸ manual mode on · ? for shortcuts"
	if afterPermission && (!snapshot.AltScreen || bottom+2 != int(snapshot.Rows) || first+1 != bottom ||
		snapshot.CursorRow != first || snapshot.CursorCol != 2 || strings.TrimSpace(lines[first]) != "❯") {
		return bridge.TerminalObservation{}
	}
	shortManualMode := strings.TrimSpace(footer) == "⏸ manual mode on"
	manualMode := shortManualMode || afterPermission || strings.TrimSpace(footer) == "⏸ manual mode on · ? for shortcuts · ← for agents"
	composerFooter := manualMode ||
		strings.Contains(footer, "shift+tab to cycle") ||
		strings.Contains(footer, "-- INSERT --") && strings.Contains(footer, "mode on") ||
		strings.Contains(footer, "paste again to expand")
	if !composerFooter {
		return bridge.TerminalObservation{}
	}
	parts := append([]string(nil), lines[first:bottom]...)
	parts[0] = strings.TrimPrefix(parts[0], "❯")
	parts[0] = strings.TrimPrefix(strings.TrimPrefix(parts[0], "\u00a0"), " ")
	content := strings.Join(parts, "\n")
	if shortManualMode {
		// Claude drops the shortcut hints only when its manual-mode composer
		// holds input. Require the captured bottom-of-screen geometry.
		if !snapshot.AltScreen || bottom+2 != int(snapshot.Rows) ||
			snapshot.CursorRow != bottom-1 || snapshot.CursorCol <= 2 ||
			strings.TrimSpace(content) == "" ||
			(!strings.HasPrefix(lines[first], "❯ ") && !strings.HasPrefix(lines[first], "❯\u00a0")) {
			return bridge.TerminalObservation{}
		}
	}
	sum := sha256.Sum256([]byte(content))
	// Claude renders the stop hint in provider chrome below the lower
	// separator while a turn is active. Transcript text cannot set this.
	working := bottom+1 < len(lines) && strings.Contains(lines[bottom+1], "esc to interrupt")
	// Claude Code 2.1.332 sometimes leaves this exact footer behind. It
	// remains a working indicator. Only the correlated Stop and interrupt
	// reconcilers may distinguish a footer from independent activity.
	footerOnly := bottom+2 == int(snapshot.Rows) &&
		strings.TrimSpace(footer) == "⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt"
	for row := first - 6; row < first-1; row++ {
		if row < 0 {
			continue
		}
		status := strings.TrimSpace(lines[row])
		if strings.Contains(status, "…") && (strings.HasPrefix(status, "✻") || strings.HasPrefix(status, "✽") || strings.HasPrefix(status, "✢") || strings.HasPrefix(status, "✳") || strings.HasPrefix(status, "·") || strings.HasPrefix(status, "*") || strings.Contains(status, "tokens")) {
			working = true
			footerOnly = false
		}
	}
	manualTitle := manualMode && !shortManualMode && snapshot.AltScreen &&
		bottom+2 == int(snapshot.Rows) && first+1 == bottom && snapshot.CursorRow == first &&
		snapshot.CursorCol == 2 && strings.HasPrefix(lines[first], "❯\u00a0 ") && strings.TrimSpace(content) != ""
	interruptHint := false
	if manualTitle {
		// The exact interruption banner may directly precede the divider or
		// be followed by the captured auto-update warning (up to two rows).
		// Arbitrary transcript text between the banner and composer is denied.
		for row := first - 2; row >= 0 && row >= first-4; row-- {
			if strings.TrimSpace(lines[row]) != "⎿ \u00a0Interrupted · What should Claude do instead?" {
				continue
			}
			warning := strings.Join(strings.Fields(strings.Join(lines[row+1:first-1], " ")), " ")
			interruptHint = warning == "" || warning == "✘ Auto-update failed: no write permission to npm prefix · Run claude doctor"
			break
		}
	}
	return bridge.TerminalObservation{
		InterruptFooterOnly:  footerOnly,
		AutoStopHint:         footerOnly && claudeFinishedLine(lines[:first-1]),
		ManualInterruptHint:  interruptHint,
		RequireEmptyComposer: manualMode,
		WrappedManualDraft:   shortManualMode,
		// Claude 2.1.296 can leave an inline title beside the cursor after Stop.
		// Text alone cannot distinguish this from a draft. Keep it occupied.
		ManualStopHint:     manualTitle,
		ReadyForPrompt:     first+1 == bottom && snapshot.CursorRow == first && snapshot.CursorCol == 2 && strings.TrimSpace(lines[first]) == "❯",
		ComposerRecognized: true, ComposerHasInput: strings.TrimSpace(content) != "",
		ComposerContent: content,
		ComposerDigest:  hex.EncodeToString(sum[:]), WorkingIndicator: working, Evidence: "claude-pty-composer"}
}

// Look only at the last non-blank row above the composer. The text
// corroborates a verified Stop hook and never supplies an answer.
func claudeFinishedLine(rows []string) bool {
	for i := len(rows) - 1; i >= 0; i-- {
		line := strings.TrimSpace(rows[i])
		if line == "" {
			continue
		}
		return strings.HasPrefix(line, "✻ ") && strings.Contains(line, " for ") &&
			strings.Contains(line, " · done ") && !strings.Contains(line, "…")
	}
	return false
}
