package bridge

import (
	"context"
	"errors"
	"strings"
	"time"
)

// TerminalSnapshot is a bounded view of the current emulated PTY screen. The
// provider interpreter receives rendered cells, never raw ANSI bytes.
type TerminalSnapshot struct {
	Text      string
	Sequence  uint64
	Cols      uint32
	Rows      uint32
	CursorRow int
	CursorCol int
	AltScreen bool
}

// TerminalObservation contains only UI states the interpreter can identify
// from provider-owned chrome. Unknown output must produce the zero value.
type TerminalObservation struct {
	ReadyForPrompt     bool
	ComposerRecognized bool
	ComposerHasInput   bool
	ComposerContent    string // current visible draft; never persisted
	ComposerDigest     string // digest of visible composer cells; never persisted
	WorkingIndicator   bool
	Evidence           string
}

func terminalPromptReadyLocked(ms *managedSession, observer TerminalInteractionProvider) bool {
	snapshot, err := terminalSnapshotLocked(ms)
	if err != nil {
		return false
	}
	view := observer.ObserveTerminal(snapshot)
	return (view.ReadyForPrompt || view.ComposerRecognized && snapshot.CursorCol == 2) && !ms.terminalInputDirty
}

// deliverTerminalPromptLocked keeps the input fence while allowing the PTY
// reader to update the emulated screen between paste and Enter. It returns
// with managedSession.mu held on every path. After any paste write error the
// caller must retain delivery_unknown: the provider may have partial input.
func deliverTerminalPromptLocked(ctx context.Context, ms *managedSession, observer TerminalInteractionProvider, content string) error {
	before, err := terminalSnapshotLocked(ms)
	if err != nil || !terminalPromptReadyLocked(ms, observer) {
		return ErrTerminalStateUnknown
	}
	beforeView := observer.ObserveTerminal(before)
	paste := []byte("\x1b[200~" + content + "\x1b[201~")
	n, err := ms.ptmx.Write(paste)
	if err != nil || n != len(paste) {
		return ErrTerminalStateUnknown
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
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
		if ms.info.ActiveWriterClientID != "" || ms.info.Interaction.EffectiveState() != InteractionIdle || ms.terminalInputDirty {
			return ErrTerminalStateUnknown
		}
		snapshot, err := terminalSnapshotLocked(ms)
		if err != nil || snapshot.Sequence <= before.Sequence {
			continue
		}
		view := observer.ObserveTerminal(snapshot)
		if !view.ComposerRecognized || !view.ComposerHasInput || (snapshot.CursorCol <= 2 && snapshot.CursorRow <= before.CursorRow) ||
			(view.ComposerDigest == beforeView.ComposerDigest && snapshot.CursorRow == before.CursorRow && snapshot.CursorCol == before.CursorCol) ||
			strings.ReplaceAll(view.ComposerContent, "\n", "") != strings.ReplaceAll(content, "\n", "") {
			continue
		}
		n, err := ms.ptmx.Write([]byte{'\r'})
		if err != nil || n != 1 {
			return ErrTerminalStateUnknown
		}
		return nil
	}
}

type terminalTurnCorrelation struct {
	taskID             string
	promptID           string
	turnID             string
	acked              bool
	stopPending        bool
	stopCandidate      string
	stopSequence       uint64
	stopRevision       uint64
	interruptRequested bool
	interruptSequence  uint64
}

// awaitTerminalStop treats a Stop hook as a candidate. Another Stop hook can
// block the stop and make Claude resume work. Claude may render the idle
// composer before the hook callback arrives, so a stable post-hook observation
// is required even if no new screen bytes arrive.
func (s *Supervisor) awaitTerminalStop(sessionID, turnID string, stopSequence, stopRevision uint64) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	var quietSince time.Time
	var quietSequence uint64
	for {
		select {
		case <-ticker.C:
			s.mu.RLock()
			ms := s.sessions[sessionID]
			s.mu.RUnlock()
			if ms == nil {
				return
			}
			ms.mu.Lock()
			turn := ms.terminalTurn
			if turn == nil || turn.turnID != turnID || !turn.stopPending || turn.stopSequence != stopSequence || turn.stopRevision != stopRevision {
				ms.mu.Unlock()
				return
			}
			observer, ok := ms.provider.(TerminalInteractionProvider)
			snapshot, err := terminalSnapshotLocked(ms)
			ready := err == nil && ok && snapshot.Sequence >= stopSequence &&
				ms.info.Interaction.EffectiveState() == InteractionIdle &&
				terminalPromptReadyLocked(ms, observer) && !observer.ObserveTerminal(snapshot).WorkingIndicator
			if ready {
				if quietSequence != snapshot.Sequence {
					quietSequence, quietSince = snapshot.Sequence, time.Now()
				}
				ready = time.Since(quietSince) >= 2*time.Second
			} else {
				quietSequence, quietSince = 0, time.Time{}
			}
			ms.mu.Unlock()
			if ready {
				s.completeTerminalStop(sessionID, turnID, stopSequence, stopRevision)
				return
			}
		case <-timeout.C:
			return
		}
	}
}

// awaitTerminalInterrupt only confirms an interrupt after fresh PTY output
// redraws a recognized empty composer. If that never happens, the operation
// remains delivery-only and Bridge must treat its outcome as unknown.
func (s *Supervisor) awaitTerminalInterrupt(sessionID, turnID string) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(15 * time.Second)
	defer timeout.Stop()
	var quietSequence uint64
	var quietSince time.Time
	for {
		select {
		case <-ticker.C:
			s.mu.RLock()
			ms := s.sessions[sessionID]
			s.mu.RUnlock()
			if ms == nil {
				return
			}
			ms.mu.Lock()
			turn := ms.terminalTurn
			if turn == nil || turn.turnID != turnID || !turn.interruptRequested {
				ms.mu.Unlock()
				return
			}
			snapshot, err := terminalSnapshotLocked(ms)
			observer, ok := ms.provider.(TerminalInteractionProvider)
			view := TerminalObservation{}
			if err == nil && ok {
				view = observer.ObserveTerminal(snapshot)
			}
			ready := err == nil && ok && snapshot.Sequence > turn.interruptSequence && terminalPromptReadyLocked(ms, observer) && !view.WorkingIndicator
			// RemoteRejected is a local hook reconciliation signal, not a
			// provider-confirmed idle turn. It must take the stable-screen path.
			hookIdle := ms.info.Interaction.EffectiveState() == InteractionIdle &&
				ms.info.Interaction.Evidence.Source == "claude-hooks" &&
				(ms.info.Interaction.Evidence.Signal == "Stop" || ms.info.Interaction.Evidence.Signal == "Notification")
			if ready && !hookIdle {
				if quietSequence != snapshot.Sequence {
					quietSequence, quietSince = snapshot.Sequence, time.Now()
				}
				ready = time.Since(quietSince) >= 2*time.Second && view.ReadyForPrompt
			} else if !ready {
				quietSequence, quietSince = 0, time.Time{}
			}
			ms.mu.Unlock()
			if ready {
				_ = s.UpdateInteraction(sessionID, Interaction{State: InteractionIdle,
					Evidence: InteractionEvidence{Source: "claude-terminal", Signal: "InterruptObserved"}})
				return
			}
		case <-timeout.C:
			return
		}
	}
}

// TerminalInteractionProvider interprets an ordinary provider terminal. It
// does not own the PTY and cannot bypass Supervisor's writer fence.
type TerminalInteractionProvider interface {
	TerminalControlEnabled(sessionID string) bool
	ObserveTerminal(TerminalSnapshot) TerminalObservation
}

// TerminalTurnInterrupter supplies a documented, provider-specific stop key.
// An observer without one cannot advertise PTY interruption.
type TerminalTurnInterrupter interface {
	TerminalInterruptSequence(sessionID string) []byte
}

var ErrTerminalStateUnknown = errors.New("terminal interaction state is unknown")

// terminalSnapshotLocked refuses stale, incomplete, or unusable emulation.
// managedSession.mu must be held by the caller.
func terminalSnapshotLocked(ms *managedSession) (TerminalSnapshot, error) {
	if ms.screen == nil || ms.screen.disabled || ms.screen.closed || ms.screen.emu == nil || ms.screen.seq == 0 ||
		ms.screen.pending.state != pendGround || ms.screen.pending.overflow || ms.screen.pending.executed {
		return TerminalSnapshot{}, ErrTerminalStateUnknown
	}
	text := ms.screen.emu.String()
	if strings.TrimSpace(text) == "" {
		return TerminalSnapshot{}, ErrTerminalStateUnknown
	}
	cursor := ms.screen.emu.CursorPosition()
	return TerminalSnapshot{Text: text, Sequence: ms.screen.seq, Cols: ms.info.Cols, Rows: ms.info.Rows,
		CursorRow: cursor.Y, CursorCol: cursor.X,
		AltScreen: ms.screen.emu.IsAltScreen()}, nil
}

// GetTerminalSnapshot is an in-process read-only view used by interaction
// adapters and diagnostics. Transport authorization remains with Attach.
func (s *Supervisor) GetTerminalSnapshot(sessionID string) (TerminalSnapshot, error) {
	s.mu.RLock()
	ms := s.sessions[sessionID]
	s.mu.RUnlock()
	if ms == nil {
		return TerminalSnapshot{}, ErrSessionNotFound
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return terminalSnapshotLocked(ms)
}
