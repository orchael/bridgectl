package bridge

import (
	"context"
	"time"
)

// Provider-specific redraw preserves input. A new empty frame must prove that
// the composer is writable before a subsequent prompt is even claimed.
type TerminalComposerRedrawer interface {
	TerminalComposerRedrawSequence(sessionID string) []byte
	TerminalComposerClearTitleSequence(sessionID string) []byte
}

type interruptedTitleRecovery struct {
	promptID, turnID, taskID, digest string
	writtenAt                        time.Time
	sequence, revision               uint64
}

func (s *Supervisor) recoverInterruptedTitleLocked(ctx context.Context, ms *managedSession, observer TerminalInteractionProvider) error {
	proof := ms.interruptedTitle
	if proof == nil {
		return nil
	}
	eligible := func() bool {
		return ms.interruptedTitle == proof && ms.terminalTurn == nil && !ms.terminalInputDirty &&
			ms.info.ActiveWriterClientID == "" && ms.info.Interaction.EffectiveState() == InteractionIdle &&
			ms.info.Interaction.Pending == nil && ms.info.Interaction.Revision == proof.revision
	}
	if !eligible() {
		return ErrTerminalStateUnknown
	}
	snapshot, err := terminalSnapshotLocked(ms)
	if err != nil {
		return err
	}
	view := observer.ObserveTerminal(snapshot)
	if view.RequireEmptyComposer && view.ReadyForPrompt && !view.ComposerHasInput && !view.WorkingIndicator {
		ms.interruptedTitle = nil
		return nil
	}
	// New output may leave the same authenticated title in the composer.
	// The redraw below must still yield a fresh stable frame before editing.
	if !view.ManualInterruptHint || !view.ManualStopHint || !view.ComposerHasInput || view.WorkingIndicator ||
		proof.digest == "" || view.ComposerDigest != proof.digest || snapshot.Sequence < proof.sequence {
		return ErrTerminalStateUnknown
	}
	correlated := func() bool {
		prompt, err := s.GetAgentPrompt(ms.info.SessionID, proof.promptID)
		return err == nil && prompt.Status == "cancelled" && prompt.TaskID == proof.taskID && prompt.TurnID == proof.turnID
	}
	if !correlated() {
		return ErrTerminalStateUnknown
	}
	redrawer, redrawOK := ms.provider.(TerminalComposerRedrawer)
	evidence, evidenceOK := ms.provider.(TerminalInterruptEvidence)
	if !redrawOK || !evidenceOK || !evidence.TerminalInterruptConfirmed(ms.info.SessionID, proof.promptID, proof.writtenAt, view.ComposerContent) {
		return ErrTerminalStateUnknown
	}
	sequence := redrawer.TerminalComposerRedrawSequence(ms.info.SessionID)
	if len(sequence) == 0 {
		return ErrTerminalStateUnknown
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// One recovery transaction only. A redraw preserves the draft and
	// confirms whether the provider itself removes the occupied title.
	defer func() {
		if ms.interruptedTitle == proof {
			ms.interruptedTitle = nil
		}
	}()
	if n, err := ms.ptmx.Write(sequence); err != nil || n != len(sequence) {
		ms.terminalInputDirty = true
		return ErrTerminalStateUnknown
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	var stableSequence uint64
	var stableSince time.Time
	edited, recovered := false, false
	defer func() {
		if edited && !recovered {
			ms.terminalInputDirty = true
		}
	}()
	for {
		ms.mu.Unlock()
		select {
		case <-ctx.Done():
			ms.mu.Lock()
			return ctx.Err()
		case <-deadline.C:
			ms.mu.Lock()
			return ErrTerminalStateUnknown
		case <-time.After(25 * time.Millisecond):
		}
		ms.mu.Lock()
		if !eligible() {
			return ErrTerminalStateUnknown
		}
		next, err := terminalSnapshotLocked(ms)
		if err != nil || next.Sequence <= snapshot.Sequence {
			continue
		}
		observed := observer.ObserveTerminal(next)
		if observed.RequireEmptyComposer && observed.ReadyForPrompt && !observed.ComposerHasInput && !observed.WorkingIndicator {
			recovered = true
			return nil
		}
		if edited || !observed.ManualInterruptHint || !observed.ManualStopHint || observed.WorkingIndicator ||
			!observed.ComposerHasInput || observed.ComposerDigest != proof.digest || next.CursorCol != 2 {
			return ErrTerminalStateUnknown
		}
		if stableSequence != next.Sequence {
			stableSequence, stableSince = next.Sequence, time.Now()
			continue
		}
		if time.Since(stableSince) < 250*time.Millisecond {
			continue
		}
		// The same attributed title remains after a fresh stable redraw.
		// Claude's editing key deletes only the remainder of this one line.
		if !correlated() || !evidence.TerminalInterruptConfirmed(ms.info.SessionID, proof.promptID, proof.writtenAt, observed.ComposerContent) {
			return ErrTerminalStateUnknown
		}
		clear := redrawer.TerminalComposerClearTitleSequence(ms.info.SessionID)
		if len(clear) == 0 {
			return ErrTerminalStateUnknown
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		edited = true
		snapshot = next
		if n, err := ms.ptmx.Write(clear); err != nil || n != len(clear) {
			ms.terminalInputDirty = true
			return ErrTerminalStateUnknown
		}
	}
}
