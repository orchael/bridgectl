package bridge

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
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
	InterruptFooterOnly  bool // Exact auto-mode footer without independent busy evidence.
	AutoStopHint         bool // Final status row in addition to the stale auto-mode footer.
	ManualInterruptHint  bool
	ManualStopHint       bool // Post-Stop display evidence only. Never authorizes input.
	RequireEmptyComposer bool
	WrappedManualDraft   bool // populated Claude composer with display-indented continuations
	ReadyForPrompt       bool
	ComposerRecognized   bool
	ComposerHasInput     bool
	ComposerContent      string // current visible draft; never persisted
	ComposerDigest       string // digest of visible composer cells; never persisted
	WorkingIndicator     bool
	Evidence             string
}

type terminalPromptDeliveryObservation struct {
	RenderedMatches bool
	ComposerBytes   int
	ComposerDigest  string
	Sequence        uint64
}

func terminalPromptReadyLocked(ms *managedSession, observer TerminalInteractionProvider) bool {
	snapshot, err := terminalSnapshotLocked(ms)
	if err != nil {
		return false
	}
	view := observer.ObserveTerminal(snapshot)
	return !ms.terminalInputDirty && composerReadyForPrompt(snapshot, view)
}

func composerReadyForPrompt(snapshot TerminalSnapshot, view TerminalObservation) bool {
	return view.ReadyForPrompt || !view.RequireEmptyComposer && view.ComposerRecognized && snapshot.CursorCol == 2
}

// Claude may restore the just-interrupted remote prompt to its composer. Only
// that exact draft may be cleared automatically, and only while the input
// fence is held. A changed draft belongs to a human and requires takeover.
func clearInterruptedRemoteDraftLocked(ctx context.Context, ms *managedSession, observer TerminalInteractionProvider) error {
	if ms.interruptedDraftDigest == "" {
		return nil
	}
	snapshot, err := terminalSnapshotLocked(ms)
	if err != nil || ms.terminalInputDirty || ms.info.ActiveWriterClientID != "" || ms.info.Interaction.EffectiveState() != InteractionIdle {
		return ErrTerminalStateUnknown
	}
	view := observer.ObserveTerminal(snapshot)
	if !view.ComposerRecognized || (view.WorkingIndicator && !view.InterruptFooterOnly) {
		return ErrTerminalStateUnknown
	}
	if view.ComposerDigest != ms.interruptedDraftDigest {
		if view.ReadyForPrompt && !view.ComposerHasInput {
			ms.interruptedDraftDigest = ""
			return nil // the provider cleared the remote draft itself
		}
		return ErrTerminalStateUnknown
	}
	// Ctrl+U is a line-editing operation, never a submission. The resulting
	// composer must be observed empty before another prompt can be claimed.
	if err := ctx.Err(); err != nil {
		return err
	}
	if n, writeErr := ms.ptmx.Write([]byte{0x15}); writeErr != nil || n != 1 {
		ms.terminalInputDirty = true
		return ErrTerminalStateUnknown
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		ms.mu.Unlock()
		select {
		case <-ctx.Done():
			ms.mu.Lock()
			ms.terminalInputDirty = true
			return ctx.Err()
		case <-deadline.C:
			ms.mu.Lock()
			ms.terminalInputDirty = true
			return ErrTerminalStateUnknown
		case <-time.After(25 * time.Millisecond):
		}
		ms.mu.Lock()
		if ms.terminalInputDirty || ms.info.ActiveWriterClientID != "" || ms.info.Interaction.EffectiveState() != InteractionIdle {
			ms.terminalInputDirty = true
			return ErrTerminalStateUnknown
		}
		next, snapshotErr := terminalSnapshotLocked(ms)
		if snapshotErr != nil || next.Sequence <= snapshot.Sequence {
			continue
		}
		empty := observer.ObserveTerminal(next)
		if empty.ReadyForPrompt && !empty.ComposerHasInput && (!empty.WorkingIndicator || empty.InterruptFooterOnly) {
			ms.interruptedDraftDigest = ""
			return nil
		}
	}
}

// matchesWrappedManualDraft compares the displayed draft against the armed
// prompt. Claude adds one display space on a soft wrap and two at an
// explicit logical newline. The expected prompt determines the boundary;
// preserve every other byte, including intentional indentation.
func matchesWrappedManualDraft(draft, expected string) bool {
	for index, row := range strings.Split(draft, "\n") {
		hardBreak := strings.HasPrefix(expected, "\n")
		if index != 0 {
			indent := " "
			if hardBreak {
				expected = expected[1:]
				indent = "  "
			}
			if !strings.HasPrefix(row, indent) {
				return false
			}
			row = row[len(indent):]
		}
		if !strings.HasPrefix(expected, row) {
			return false
		}
		expected = expected[len(row):]
		// An empty visual row must account for a logical line boundary,
		// never silently disappear as a soft wrap.
		if row == "" && (!hardBreak || expected != "" && !strings.HasPrefix(expected, "\n")) {
			return false
		}
	}
	return expected == ""
}

// deliverTerminalPromptLocked keeps the input fence while allowing the PTY
// reader to update the emulated screen between paste and Enter. It returns
// with managedSession.mu held on every path. After any paste write error the
// caller must retain delivery_unknown: the provider may have partial input.
func deliverTerminalPromptLocked(ctx context.Context, ms *managedSession, observer TerminalInteractionProvider, content string, guarded bool, ptyBytesWritten *int, observed *terminalPromptDeliveryObservation) error {
	before, err := terminalSnapshotLocked(ms)
	if err != nil || !terminalPromptReadyLocked(ms, observer) {
		return ErrTerminalStateUnknown
	}
	beforeView := observer.ObserveTerminal(before)
	paste := []byte("\x1b[200~" + content + "\x1b[201~")
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := ms.ptmx.Write(paste)
	*ptyBytesWritten = n
	if err != nil || n != len(paste) {
		return ErrTerminalStateUnknown
	}
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	var settledSequence uint64
	var settledSince time.Time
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
		renderedMatches := strings.ReplaceAll(view.ComposerContent, "\n", "") == strings.ReplaceAll(content, "\n", "")
		if view.RequireEmptyComposer {
			renderedMatches = view.ComposerContent == content
			if view.WrappedManualDraft {
				renderedMatches = guarded && beforeView.RequireEmptyComposer && matchesWrappedManualDraft(view.ComposerContent, content)
			}
		}
		if !view.ComposerRecognized || !view.ComposerHasInput || (snapshot.CursorCol <= 2 && snapshot.CursorRow <= before.CursorRow) ||
			(view.ComposerDigest == beforeView.ComposerDigest && snapshot.CursorRow == before.CursorRow && snapshot.CursorCol == before.CursorCol) ||
			((!guarded || beforeView.RequireEmptyComposer || view.RequireEmptyComposer) && !renderedMatches) ||
			(beforeView.RequireEmptyComposer && !view.RequireEmptyComposer) {
			settledSequence, settledSince = 0, time.Time{}
			continue
		}
		if guarded {
			if settledSequence != snapshot.Sequence {
				settledSequence, settledSince = snapshot.Sequence, time.Now()
				continue
			}
			if time.Since(settledSince) < 250*time.Millisecond {
				continue
			}
		}
		// The hook verifies the logical text. Keep only the exact rendered
		// digest across a soft wrap so a restored draft can be recognized
		// without retaining the prompt or normalizing future local edits.
		if guarded && ms.terminalTurn != nil && !view.RequireEmptyComposer && !strings.ContainsAny(content, "\r\n") &&
			matchesWrappedManualDraft(view.ComposerContent, content) {
			ms.terminalTurn.renderedDigest = view.ComposerDigest
		}
		*observed = terminalPromptDeliveryObservation{RenderedMatches: renderedMatches,
			ComposerBytes: len(view.ComposerContent), ComposerDigest: view.ComposerDigest, Sequence: snapshot.Sequence}
		if err := ctx.Err(); err != nil {
			return err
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
	promptDigest       string
	turnID             string
	acked              bool
	promptVerified     bool
	stopPending        bool
	stopCandidate      string
	stopSequence       uint64
	stopRevision       uint64
	interruptRequested bool
	interruptSequence  uint64
	interruptRevision  uint64
	interruptWrittenAt time.Time
	interruptActivity  time.Time
	renderedDigest     string
	timedOut           bool // unconfirmed even if the local journal is unavailable
}

// A stable, idle manual-mode title can corroborate a verified Stop without
// granting permission to overwrite the composer. The answer comes exclusively
// from the hook. Keep this exception out of prompt and interrupt readiness.
func terminalStopReadyLocked(ms *managedSession, turn *terminalTurnCorrelation, snapshot TerminalSnapshot, observer TerminalInteractionProvider) bool {
	view := observer.ObserveTerminal(snapshot)
	if view.ManualInterruptHint || ms.terminalInputDirty || ms.info.ActiveWriterClientID != "" || ms.info.Interaction.Pending != nil {
		return false
	}
	if view.WorkingIndicator {
		// An auto-mode footer may lag the completed turn. Require a stable
		// final frame, the exact hook-verified submission and a nonempty
		// answer. Never extend this exception to the prompt input path.
		i := ms.info.Interaction
		// Claude hooks forward only top-level idle_prompt notifications.
		// They may follow Stop during a long attachment. They cannot create
		// the pending Stop or supply its answer.
		return view.InterruptFooterOnly && view.AutoStopHint && view.ComposerRecognized &&
			view.ReadyForPrompt && !view.ComposerHasInput && !turn.interruptRequested &&
			turn.acked && turn.promptVerified && turn.stopPending && turn.stopCandidate != "" &&
			snapshot.Sequence >= turn.stopSequence && i.EffectiveState() == InteractionIdle &&
			i.Evidence.Source == "claude-hooks" && (i.Evidence.Signal == "Stop" || i.Evidence.Signal == "Notification")
	}
	if view.ManualStopHint {
		return ms.info.ActiveWriterClientID == "" && turn.promptVerified && turn.stopCandidate != "" &&
			(!turn.interruptRequested || !turn.interruptWrittenAt.IsZero()) && snapshot.Sequence >= turn.stopSequence
	}
	return composerReadyForPrompt(snapshot, view)
}

// A local writer can watch silently past the observation deadline. Start a
// new stability window when ownership returns. WriteInput removes the turn on
// takeover, so a local edit can never be attributed to the prior remote turn.
// Invalidate old timers even if release races with the deadline. Hold ms.mu.
func (s *Supervisor) resumeTerminalObservationLocked(ms *managedSession) {
	t := ms.terminalTurn
	if t == nil || ms.terminalInputDirty || ms.info.ActiveWriterClientID != "" ||
		(ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached) {
		return
	}
	if t.stopPending {
		t.stopRevision++
		go s.awaitTerminalStop(ms.info.SessionID, t.turnID, t.stopSequence, t.stopRevision)
	} else if t.interruptRequested {
		t.interruptRevision++
		go s.awaitTerminalInterrupt(ms.info.SessionID, t.turnID, t.interruptRevision)
	}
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
				terminalStopReadyLocked(ms, turn, snapshot, observer)
			if ready {
				if quietSequence != snapshot.Sequence {
					quietSequence, quietSince = snapshot.Sequence, time.Now()
				}
				ready = time.Since(quietSince) >= 2*time.Second
			} else {
				quietSequence, quietSince = 0, time.Time{}
			}
			if ready {
				// Commit under the same lock as the final stable observation.
				// A redraw or resumed hook must not replace that frame.
				completed := s.completeTerminalStopLocked(ms, turn)
				info := ms.info
				ms.mu.Unlock()
				if completed {
					s.notifyControl(info)
				}
				return
			}
			ms.mu.Unlock()
		case <-timeout.C:
			s.recordTerminalTimeout(sessionID, turnID, stopRevision, true)
			return
		}
	}
}

// An inconclusive observation isn't evidence that a turn is still running.
// Keep the input fence and the original delivery receipt. A later provider
// event can still settle the exact turn. Ignore superseded timers.
func (s *Supervisor) recordTerminalTimeout(sessionID, turnID string, revision uint64, stop bool) {
	// Retry only the journal append. Reuse its ID in case the store committed
	// the previous write before returning an error.
	id := uuid.NewString()
	var original *terminalTurnCorrelation
	delay := 100 * time.Millisecond
	for {
		turn, err := s.appendTerminalTimeout(sessionID, turnID, revision, stop, id, original)
		if err == nil || errors.Is(err, ErrRemoteResponseUnsupported) ||
			errors.Is(err, ErrAgentEventInvalid) || errors.Is(err, ErrAgentEventConflict) {
			return
		}
		original = turn
		select {
		case <-s.done:
			return
		case <-time.After(delay):
			delay = min(2*delay, 5*time.Second)
		}
	}
}

func (s *Supervisor) appendTerminalTimeout(sessionID, turnID string, revision uint64, stop bool, id string, original *terminalTurnCorrelation) (*terminalTurnCorrelation, error) {
	s.mu.RLock()
	ms := s.sessions[sessionID]
	s.mu.RUnlock()
	if ms == nil {
		return nil, nil
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	select {
	case <-s.done:
		return nil, nil
	default:
	}
	t := ms.terminalTurn
	if t == nil || t.turnID != turnID || t.stopPending != stop || (original != nil && original != t) ||
		(ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached) || ms.info.ExitRecorded || ms.recovered {
		return nil, nil
	}
	code := "terminal_interrupt_unconfirmed"
	if stop {
		if t.stopRevision != revision {
			return nil, nil
		}
		code = "terminal_stop_unconfirmed"
	} else if !t.interruptRequested || t.interruptRevision != revision {
		return nil, nil
	}
	t.timedOut = true
	_, err := s.AppendAgentEvent(AgentEvent{EventID: id, SessionID: sessionID, Provider: ms.info.Provider,
		TaskID: t.taskID, PromptID: t.promptID, TurnID: t.turnID, Type: "agent.error",
		Source: "bridgectl", Verification: "local", Payload: map[string]string{"code": code}})
	return t, err
}

// restoredAutoDraftLocked handles Claude Code 2.1.332 retaining the auto-mode
// interrupt hint after it restores the submitted text. Require a stable transition
// from an empty composer to the exact pre-Enter rendering of a hook-verified
// prompt. A later hook (including a repeated working report) invalidates this
// proof. The caller must additionally observe the same frame for two seconds.
func restoredAutoDraftLocked(ms *managedSession, turn *terminalTurnCorrelation, snapshot TerminalSnapshot, view TerminalObservation) bool {
	i := ms.info.Interaction
	return turn.interruptRequested && !turn.interruptWrittenAt.IsZero() && !turn.interruptActivity.IsZero() &&
		i.LastActivityAt.Equal(turn.interruptActivity) && i.EffectiveState() == InteractionWorking && i.Pending == nil &&
		i.Evidence.Source == "claude-hooks" && i.Evidence.Signal == "UserPromptSubmit" && i.Evidence.PromptVerified &&
		turn.promptVerified && turn.acked && !turn.stopPending && turn.promptDigest != "" &&
		snapshot.Sequence > turn.interruptSequence && !ms.terminalInputDirty && ms.info.ActiveWriterClientID == "" &&
		view.ComposerRecognized && view.ComposerHasInput && !view.RequireEmptyComposer && !view.ManualInterruptHint &&
		(!view.WorkingIndicator || view.InterruptFooterOnly) && turn.renderedDigest != "" && view.ComposerDigest == turn.renderedDigest
}

// awaitTerminalInterrupt confirms an interrupt only after fresh PTY output
// redraws a stable empty composer or restores the exact remote prompt. Claude
// may restore cancelled input in the latter case; the next prompt transaction
// verifies and clears that draft under the writer fence. A changed draft or
// a completed Stop candidate never proves cancellation.
func (s *Supervisor) awaitTerminalInterrupt(sessionID, turnID string, revision uint64) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(15 * time.Second)
	defer timeout.Stop()
	var quietSequence uint64
	var quietSince, nextTranscriptCheck time.Time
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
			if turn == nil || turn.turnID != turnID || !turn.interruptRequested || turn.interruptRevision != revision {
				ms.mu.Unlock()
				return
			}
			snapshot, err := terminalSnapshotLocked(ms)
			observer, ok := ms.provider.(TerminalInteractionProvider)
			view := TerminalObservation{}
			if err == nil && ok {
				view = observer.ObserveTerminal(snapshot)
			}
			if view.ManualInterruptHint && turn.promptVerified && turn.acked && !turn.interruptWrittenAt.IsZero() &&
				snapshot.Sequence > turn.interruptSequence && !view.WorkingIndicator && !turn.stopPending &&
				!ms.terminalInputDirty && ms.info.ActiveWriterClientID == "" && ms.info.Interaction.Pending == nil {
				if quietSequence != snapshot.Sequence {
					quietSequence, quietSince = snapshot.Sequence, time.Now()
				}
				if now := time.Now(); now.Sub(quietSince) >= 2*time.Second && !now.Before(nextTranscriptCheck) {
					nextTranscriptCheck = now.Add(500 * time.Millisecond)
					evidence, hasEvidence := ms.provider.(TerminalInterruptEvidence)
					if hasEvidence && evidence.TerminalInterruptConfirmed(sessionID, turn.promptID, turn.interruptWrittenAt, view.ComposerContent) {
						if s.completeTerminalInterruptLocked(ms, turn, false) {
							ms.interruptedTitle = &interruptedTitleRecovery{promptID: turn.promptID, turnID: turn.turnID,
								taskID: turn.taskID, writtenAt: turn.interruptWrittenAt, sequence: snapshot.Sequence,
								digest: view.ComposerDigest, revision: ms.info.Interaction.Revision}
							info := ms.info
							ms.mu.Unlock()
							s.notifyControl(info)
							return
						}
					}
				}
				ms.mu.Unlock()
				continue
			}
			restoredExact := err == nil && ok && turn.acked && !turn.stopPending && turn.promptDigest != "" &&
				view.ComposerRecognized && view.ComposerHasInput && view.ComposerDigest == turn.promptDigest &&
				!ms.terminalInputDirty && ms.info.ActiveWriterClientID == ""
			restoredAuto := err == nil && ok && restoredAutoDraftLocked(ms, turn, snapshot, view)
			ready := err == nil && ok && snapshot.Sequence > turn.interruptSequence && !view.ManualInterruptHint &&
				!ms.terminalInputDirty && ms.info.ActiveWriterClientID == "" && ms.info.Interaction.Pending == nil &&
				(view.ReadyForPrompt || restoredExact) && !view.WorkingIndicator && !turn.stopPending
			ready = ready || restoredAuto
			// RemoteRejected is a local hook reconciliation signal, not a
			// provider-confirmed idle turn. It must take the stable-screen path.
			hookIdle := ms.info.Interaction.EffectiveState() == InteractionIdle &&
				ms.info.Interaction.Evidence.Source == "claude-hooks" &&
				(ms.info.Interaction.Evidence.Signal == "Stop" || ms.info.Interaction.Evidence.Signal == "Notification")
			if ready && !hookIdle {
				if quietSequence != snapshot.Sequence {
					quietSequence, quietSince = snapshot.Sequence, time.Now()
				}
				ready = time.Since(quietSince) >= 2*time.Second
			} else if !ready {
				quietSequence, quietSince = 0, time.Time{}
			}
			if ready && s.completeTerminalInterruptLocked(ms, turn, true) {
				if restoredAuto {
					ms.interruptedDraftDigest = turn.renderedDigest
				}
				info := ms.info
				ms.mu.Unlock()
				s.notifyControl(info)
				return
			}
			ms.mu.Unlock()
		case <-timeout.C:
			s.recordTerminalTimeout(sessionID, turnID, revision, false)
			return
		}
	}
}

// Complete the exact turn while holding the lock from the final observation.
func (s *Supervisor) completeTerminalInterruptLocked(ms *managedSession, turn *terminalTurnCorrelation, restoredDraftPossible bool) bool {
	if !restoredDraftPossible {
		prompt, err := s.GetAgentPrompt(ms.info.SessionID, turn.promptID)
		if err != nil || prompt.TaskID != turn.taskID || prompt.TurnID != turn.turnID ||
			(prompt.Status != "delivered" && prompt.Status != "provider_acknowledged") {
			return false
		}
	}
	event := AgentEvent{SessionID: ms.info.SessionID, Provider: ms.info.Provider, TaskID: turn.taskID,
		PromptID: turn.promptID, TurnID: turn.turnID, Source: "observation", Verification: "observed_transition", Type: "turn.interrupted"}
	if _, err := s.AppendAgentEvent(event); err != nil {
		return false
	}
	ms.terminalTurn = nil
	if restoredDraftPossible {
		ms.interruptedDraftDigest = turn.promptDigest
	}
	now := nowUTC()
	ms.info.Interaction = Interaction{State: InteractionIdle, Revision: ms.info.Interaction.Revision + 1,
		UpdatedAt: now, LastActivityAt: now, Evidence: InteractionEvidence{Source: "claude-terminal", Signal: "InterruptObserved"}}
	ms.refreshActiveTurnLocked()
	return true
}

// TerminalInteractionProvider interprets an ordinary provider terminal. It
// does not own the PTY and cannot bypass Supervisor's writer fence.
type TerminalInteractionProvider interface {
	TerminalControlEnabled(sessionID string) bool
	ObserveTerminal(TerminalSnapshot) TerminalObservation
}

// TerminalPromptGuard arms a provider-supported pre-execution prompt check.
// A guarded terminal prompt may be submitted when the rendered composer is
// ambiguous: the provider hook must block content that differs from the
// claimed prompt before the model receives it. The guard never applies to
// ordinary local terminal input outside the remote input transaction.
type TerminalPromptGuard interface {
	ArmTerminalPrompt(sessionID, promptID, content string) error
	CancelTerminalPrompt(sessionID, promptID string)
}

// TerminalPromptGuardAvailability lets a provider that dispatches sessions to
// different adapters report whether the selected adapter has a prompt guard.
// Without this distinction, implementing TerminalPromptGuard on a dispatcher
// would incorrectly treat every terminal adapter as guarded.
type TerminalPromptGuardAvailability interface {
	TerminalPromptGuardAvailable(sessionID string) bool
}

// TerminalPromptGuardRequirement prevents an adapter whose remote prompt
// safety depends on a pre-execution guard from falling back to screen-only
// composer comparison if that guard becomes unavailable.
type TerminalPromptGuardRequirement interface {
	TerminalPromptGuardRequired(sessionID string) bool
}

// TerminalTurnInterrupter supplies a documented, provider-specific stop key.
// An observer without one cannot advertise PTY interruption.
type TerminalInterruptEvidence interface {
	TerminalInterruptConfirmed(sessionID, promptID string, after time.Time, title string) bool
}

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
