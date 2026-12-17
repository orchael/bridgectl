package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	bolt "go.etcd.io/bbolt"
)

type AgentPrompt struct {
	SessionID         string    `json:"sessionId"`
	PromptID          string    `json:"promptId"`
	TaskID            string    `json:"taskId"`
	IdempotencyKey    string    `json:"idempotencyKey"`
	Content           string    `json:"-"`
	SubmittedAt       time.Time `json:"submittedAt"`
	ExecutionDeadline time.Time `json:"executionDeadline,omitempty"`
	Status            string    `json:"status"`
	TurnID            string    `json:"turnId,omitempty"`
	Code              string    `json:"code,omitempty"`
	ContentDigest     string    `json:"contentDigest"`
}

var ErrPromptConflict = errors.New("prompt idempotency conflict")
var ErrPromptLedgerFull = errors.New("prompt ledger full")

const promptLedgerLimit = 1024

type AgentPromptStore interface {
	ClaimAgentPrompt(AgentPrompt) (AgentPrompt, bool, error)
	RecordAgentPromptNotReady(AgentPrompt) (AgentPrompt, error)
	UpdateAgentPrompt(AgentPrompt) error
	GetAgentPrompt(string, string) (AgentPrompt, error)
	CompleteAgentPrompt(string, string, string, string) error
}

func (s *BoltSessionStore) CompleteAgentPrompt(sessionID, promptID, outcome, turnID string) error {
	if outcome != "completed" && outcome != "failed" && outcome != "cancelled" && outcome != "provider_acknowledged" {
		return ErrInvalidArgument
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return completeAgentPromptTx(tx, sessionID, promptID, outcome, turnID, false)
	})
}

// completeAgentPromptTx is shared by the event journal and the public ledger
// method. A provider event can precede a prompt claim for a local turn; in
// that case only the journal is written. Correlated remote outcomes update
// both records in the same Bolt transaction.
func completeAgentPromptTx(tx *bolt.Tx, sessionID, promptID, outcome, turnID string, allowMissing bool) error {
	bucket := tx.Bucket(agentPromptsBucket)
	key := promptKey(sessionID, promptID)
	raw := bucket.Get(key)
	if raw == nil {
		if allowMissing {
			return nil
		}
		return ErrSessionNotFound
	}
	var prompt AgentPrompt
	if json.Unmarshal(raw, &prompt) != nil {
		return ErrPromptConflict
	}
	if prompt.Status == outcome && (turnID == "" || prompt.TurnID == turnID) {
		return nil
	}
	if prompt.Status != "provider_acknowledged" && prompt.Status != "delivered" && prompt.Status != "delivery_unknown" {
		return ErrPromptConflict
	}
	if outcome == "provider_acknowledged" && prompt.Status != "delivered" && prompt.Status != "delivery_unknown" {
		return ErrPromptConflict
	}
	prompt.Status = outcome
	prompt.Code = ""
	if turnID != "" {
		prompt.TurnID = turnID
	}
	encoded, _ := json.Marshal(prompt)
	return bucket.Put(key, encoded)
}

func markAgentPromptUnknownTx(tx *bolt.Tx, sessionID, promptID, code string) error {
	bucket := tx.Bucket(agentPromptsBucket)
	key := promptKey(sessionID, promptID)
	raw := bucket.Get(key)
	if raw == nil {
		return nil
	}
	var prompt AgentPrompt
	if json.Unmarshal(raw, &prompt) != nil {
		return ErrPromptConflict
	}
	if prompt.Status == "completed" || prompt.Status == "failed" || prompt.Status == "cancelled" {
		return nil
	}
	prompt.Status, prompt.Code = "delivery_unknown", code
	encoded, _ := json.Marshal(prompt)
	return bucket.Put(key, encoded)
}

func promptKey(sessionID, promptID string) []byte { return []byte(sessionID + "/" + promptID) }

// ClaimAgentPrompt is the durable at-most-once boundary. It persists only a
// content digest and metadata, never prompt text. A replay returns the prior
// outcome, including delivery_unknown, without invoking the provider again.
func (s *BoltSessionStore) ClaimAgentPrompt(prompt AgentPrompt) (AgentPrompt, bool, error) {
	return s.storeAgentPrompt(prompt, "accepted", "")
}

// RecordAgentPromptNotReady records a terminal rejection in the same transaction
// as the idempotency claim. Only the pre-input readiness check calls it.
func (s *BoltSessionStore) RecordAgentPromptNotReady(prompt AgentPrompt) (AgentPrompt, error) {
	recorded, _, err := s.storeAgentPrompt(prompt, "failed", "terminal_not_ready_before_input")
	return recorded, err
}

func (s *BoltSessionStore) storeAgentPrompt(prompt AgentPrompt, status, code string) (AgentPrompt, bool, error) {
	if prompt.SessionID == "" || prompt.PromptID == "" || prompt.TaskID == "" || prompt.IdempotencyKey == "" ||
		len(prompt.SessionID) > 256 || len(prompt.PromptID) > 256 || len(prompt.TaskID) > 256 || len(prompt.IdempotencyKey) > 256 ||
		ValidateResponse(prompt.Content) != nil {
		return AgentPrompt{}, false, ErrInvalidArgument
	}
	sum := sha256.Sum256([]byte(prompt.Content))
	prompt.ContentDigest = hex.EncodeToString(sum[:])
	prompt.SubmittedAt = time.Now().UTC()
	prompt.Status, prompt.Code = status, code
	key := promptKey(prompt.SessionID, prompt.PromptID)
	idKey := promptKey(prompt.SessionID, prompt.IdempotencyKey)
	claimed := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		bucket, keys := tx.Bucket(agentPromptsBucket), tx.Bucket(agentPromptKeysBucket)
		if existingKey := keys.Get(idKey); existingKey != nil && string(existingKey) != string(key) {
			return ErrPromptConflict
		}
		if raw := bucket.Get(key); raw != nil {
			var old AgentPrompt
			if json.Unmarshal(raw, &old) != nil {
				return ErrPromptConflict
			}
			if old.ContentDigest != prompt.ContentDigest || old.TaskID != prompt.TaskID || old.IdempotencyKey != prompt.IdempotencyKey {
				return ErrPromptConflict
			}
			prompt = old
			return nil
		}
		if !prompt.ExecutionDeadline.IsZero() && !prompt.ExecutionDeadline.After(time.Now()) {
			return ErrInvalidArgument
		}
		count := 0
		cursor := bucket.Cursor()
		prefix := []byte(prompt.SessionID + "/")
		for k, _ := cursor.Seek(prefix); k != nil && len(k) >= len(prefix) && string(k[:len(prefix)]) == string(prefix); k, _ = cursor.Next() {
			count++
			if count >= promptLedgerLimit {
				return ErrPromptLedgerFull
			}
		}
		raw, _ := json.Marshal(prompt)
		if err := bucket.Put(key, raw); err != nil {
			return err
		}
		if err := keys.Put(idKey, key); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return prompt, claimed, err
}

func (s *BoltSessionStore) UpdateAgentPrompt(prompt AgentPrompt) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(agentPromptsBucket)
		key := promptKey(prompt.SessionID, prompt.PromptID)
		raw := bucket.Get(key)
		if raw == nil {
			return ErrSessionNotFound
		}
		var old AgentPrompt
		if json.Unmarshal(raw, &old) != nil || old.ContentDigest != prompt.ContentDigest || old.IdempotencyKey != prompt.IdempotencyKey {
			return ErrPromptConflict
		}
		if prompt.Status != "provider_acknowledged" && prompt.Status != "delivered" && prompt.Status != "failed" && prompt.Status != "delivery_unknown" {
			return ErrInvalidArgument
		}
		if old.Status == "delivery_unknown" && old.Code != "" && old.Code != "delivery_unknown" && prompt.Status == "delivered" ||
			agentPromptRank(old.Status) >= agentPromptRank(prompt.Status) {
			return nil // A provider event already advanced this exact claim.
		}
		encoded, _ := json.Marshal(prompt)
		return bucket.Put(key, encoded)
	})
}

func agentPromptRank(status string) int {
	switch status {
	case "accepted":
		return 0
	case "delivery_unknown":
		return 1
	case "delivered":
		return 2
	case "provider_acknowledged":
		return 3
	case "completed", "failed", "cancelled":
		return 4
	default:
		return -1
	}
}

func (s *BoltSessionStore) GetAgentPrompt(sessionID, promptID string) (AgentPrompt, error) {
	var prompt AgentPrompt
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(agentPromptsBucket).Get(promptKey(sessionID, promptID))
		if raw == nil {
			return ErrSessionNotFound
		}
		return json.Unmarshal(raw, &prompt)
	})
	return prompt, err
}

type AgentTurnStarter interface {
	StartAgentTurn(context.Context, AgentPrompt) (AgentTurnStartResult, error)
}

type AgentTurnStartResult struct {
	TurnID               string
	ProviderAcknowledged bool
}

func (s *Supervisor) GetAgentPrompt(sessionID, promptID string) (AgentPrompt, error) {
	store, ok := s.store.(AgentPromptStore)
	if !ok {
		return AgentPrompt{}, ErrRemoteResponseUnsupported
	}
	return store.GetAgentPrompt(sessionID, promptID)
}

// SendAgentPrompt obtains the writer fence before the durable claim. An
// accepted claim is never submitted twice, even if the provider RPC times out.
func (s *Supervisor) SendAgentPrompt(ctx context.Context, request AgentPrompt) (AgentPrompt, error) {
	store, ok := s.store.(AgentPromptStore)
	if !ok {
		return AgentPrompt{}, ErrRemoteResponseUnsupported
	}
	if previous, found, err := existingAgentPrompt(store, request); err != nil || found {
		return previous, err
	}
	s.mu.RLock()
	ms := s.sessions[request.SessionID]
	s.mu.RUnlock()
	if ms == nil {
		return AgentPrompt{}, ErrSessionNotFound
	}
	ms.inputMu.Lock()
	defer ms.inputMu.Unlock()
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return AgentPrompt{}, err
	}
	if previous, found, err := existingAgentPrompt(store, request); err != nil || found {
		return previous, err
	}
	if ms.recovered {
		return AgentPrompt{}, ErrSessionRecoveryUnavailable
	}
	if ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached {
		return AgentPrompt{}, ErrSessionNotRunning
	}
	if ms.info.ActiveWriterClientID != "" {
		return AgentPrompt{}, ErrWriterConflict
	}
	if ms.terminalTurn != nil {
		return AgentPrompt{}, ErrPendingRequestMismatch
	}
	provider, ok := ms.provider.(AgentTurnStarter)
	terminal, terminalProvider := ms.provider.(TerminalInteractionProvider)
	terminalProvider = terminalProvider && terminal.TerminalControlEnabled(request.SessionID)
	if !ok && !terminalProvider {
		return AgentPrompt{}, ErrRemoteResponseUnsupported
	}
	if terminalProvider && ms.ptmx != nil && !ms.streamJSON {
		if ms.info.Interaction.EffectiveState() != InteractionIdle || ms.info.Interaction.Evidence.Source == "" {
			return AgentPrompt{}, ErrTerminalStateUnknown
		}
		cleanAtEntry := ms.interruptedDraftDigest == "" && ms.interruptedTitle == nil
		if err := s.recoverInterruptedTitleLocked(ctx, ms, terminal); err != nil {
			return AgentPrompt{}, err
		}
		if err := clearInterruptedRemoteDraftLocked(ctx, ms, terminal); err != nil {
			return AgentPrompt{}, err
		}
		// Local input can leave a draft in Claude's composer. Only the
		// provider-owned empty composer can prove that a later remote paste
		// will not overwrite or append to that draft.
		if ms.terminalInputDirty {
			snapshot, snapshotErr := terminalSnapshotLocked(ms)
			if snapshotErr != nil || !terminal.ObserveTerminal(snapshot).ReadyForPrompt {
				return AgentPrompt{}, ErrTerminalStateUnknown
			}
			ms.terminalInputDirty = false
		}
		if !terminalPromptReadyLocked(ms, terminal) {
			if !cleanAtEntry {
				return AgentPrompt{}, ErrTerminalStateUnknown
			}
			if err := ctx.Err(); err != nil {
				return AgentPrompt{}, err
			}
			// No input for this prompt has been written. Record the refusal
			// before returning it so the same IDs cannot later write input.
			return store.RecordAgentPromptNotReady(request)
		}
	}
	if err := ctx.Err(); err != nil {
		return AgentPrompt{}, err
	}
	prompt, claimed, err := store.ClaimAgentPrompt(request)
	if err != nil || !claimed {
		return prompt, err
	}
	// A local acceptance is durable; failure to append an event does not
	// invalidate the claim or make a retry safe.
	if _, err := s.AppendAgentEvent(AgentEvent{SessionID: prompt.SessionID, Provider: ms.info.Provider, TaskID: prompt.TaskID, PromptID: prompt.PromptID, Source: "bridgectl", Type: "prompt.accepted"}); err != nil {
		// The prompt has not reached the provider. Preserve the claim so a
		// duplicate cannot start a second turn after journal recovery.
		prompt.Status, prompt.Code = "failed", "ledger_unavailable"
		if persistErr := store.UpdateAgentPrompt(prompt); persistErr != nil {
			return prompt, persistErr
		}
		return prompt, err
	}
	// This marker is committed before any provider I/O. After a crash a
	// duplicate returns uncertainty, never a second turn/start.
	prompt.Status, prompt.Code = "delivery_unknown", "delivery_unknown"
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		return prompt, err
	}
	deadline := 10 * time.Second
	if !request.ExecutionDeadline.IsZero() && time.Until(request.ExecutionDeadline) < deadline {
		deadline = time.Until(request.ExecutionDeadline)
	}
	callCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	if err := callCtx.Err(); err != nil {
		return prompt, err // The durable claim remains delivery_unknown for reconciliation.
	}
	var started AgentTurnStartResult
	var terminalObserved terminalPromptDeliveryObservation
	if terminalProvider && ms.ptmx != nil && !ms.streamJSON {
		// Recheck after the durable claim and before touching the terminal.
		// A local writer or redraw cannot slip between this check and the write:
		// the input fence is held through the entire paste-and-submit sequence.
		if ms.info.Interaction.EffectiveState() != InteractionIdle || !terminalPromptReadyLocked(ms, terminal) {
			err = ErrPendingRequestMismatch
		} else {
			guard, guarded := ms.provider.(TerminalPromptGuard)
			if availability, ok := ms.provider.(TerminalPromptGuardAvailability); ok {
				guarded = guarded && availability.TerminalPromptGuardAvailable(prompt.SessionID)
			}
			ptyBytesWritten := 0
			if requirement, ok := ms.provider.(TerminalPromptGuardRequirement); ok &&
				requirement.TerminalPromptGuardRequired(prompt.SessionID) && !guarded {
				err = ErrTerminalStateUnknown
			}
			if guarded {
				err = guard.ArmTerminalPrompt(prompt.SessionID, prompt.PromptID, request.Content)
			}
			if err == nil {
				// Correlation must exist before Enter: the provider hook may
				// report the submitted prompt before the PTY write returns.
				ms.terminalTurn = &terminalTurnCorrelation{taskID: prompt.TaskID, promptID: prompt.PromptID, promptDigest: prompt.ContentDigest, turnID: prompt.PromptID}
				err = deliverTerminalPromptLocked(callCtx, ms, terminal, request.Content, guarded, &ptyBytesWritten, &terminalObserved)
				if err != nil {
					payload := map[string]string{
						"code": "terminal_delivery_unverified", "expected_prompt_bytes": strconv.Itoa(len(request.Content)),
						"expected_prompt_digest": prompt.ContentDigest, "pty_bytes_written": strconv.Itoa(ptyBytesWritten),
						"paste_mode": "bracketed", "enter_sent": "false", "execution_may_have_started": "unknown",
						"human_intervention_required": "true", "terminal_cols": strconv.FormatUint(uint64(ms.info.Cols), 10),
						"terminal_rows": strconv.FormatUint(uint64(ms.info.Rows), 10), "hook_signal": ms.info.Interaction.Evidence.Signal,
					}
					if snapshot, snapshotErr := terminalSnapshotLocked(ms); snapshotErr == nil {
						view := terminal.ObserveTerminal(snapshot)
						payload["observed_composer_bytes"] = strconv.Itoa(len(view.ComposerContent))
						payload["observed_composer_digest"] = view.ComposerDigest
						payload["composer_recognized"] = strconv.FormatBool(view.ComposerRecognized)
					}
					_, _ = s.AppendAgentEvent(AgentEvent{SessionID: prompt.SessionID, Provider: ms.info.Provider, TaskID: prompt.TaskID,
						PromptID: prompt.PromptID, TurnID: prompt.PromptID, Source: "bridgectl", Verification: "terminal_write",
						Type: "prompt.delivery_unknown", Payload: payload})
					if guarded {
						guard.CancelTerminalPrompt(prompt.SessionID, prompt.PromptID)
					}
					ms.terminalTurn = nil
					ms.terminalInputDirty = true
				}
			}
			if err == nil {
				started.TurnID = prompt.PromptID // local correlation, never a provider ID
				ms.refreshActiveTurnLocked()
			}
		}
	} else {
		started, err = provider.StartAgentTurn(callCtx, request)
	}
	if err == nil && started.TurnID != "" {
		prompt.TurnID = started.TurnID
		prompt.Status, prompt.Code = "delivered", ""
		verification := "local"
		var deliveryPayload map[string]string
		if terminalProvider && ms.ptmx != nil && !ms.streamJSON {
			verification = "terminal_write"
			deliveryPayload = map[string]string{"rendered_composer_match": strconv.FormatBool(terminalObserved.RenderedMatches),
				"observed_composer_bytes":  strconv.Itoa(terminalObserved.ComposerBytes),
				"observed_composer_digest": terminalObserved.ComposerDigest,
				"terminal_sequence":        strconv.FormatUint(terminalObserved.Sequence, 10)}
		}
		_, _ = s.AppendAgentEvent(AgentEvent{SessionID: prompt.SessionID, Provider: ms.info.Provider, TaskID: prompt.TaskID, PromptID: prompt.PromptID, TurnID: started.TurnID, Source: "bridgectl", Verification: verification, Type: "prompt.delivered", Payload: deliveryPayload})
		if started.ProviderAcknowledged {
			prompt.Status = "provider_acknowledged"
		}
	} else if errors.Is(err, ErrInvalidArgument) {
		prompt.Status, prompt.Code = "failed", "invalid_prompt"
	} else if errors.Is(err, ErrPendingRequestMismatch) || errors.Is(err, ErrRemoteResponseUnsupported) {
		prompt.Status, prompt.Code = "failed", "busy_or_unsupported"
	} else {
		prompt.Status, prompt.Code = "delivery_unknown", "delivery_unknown"
	}
	if current, readErr := store.GetAgentPrompt(prompt.SessionID, prompt.PromptID); readErr != nil {
		return prompt, readErr
	} else if current.Status == "completed" || current.Status == "failed" || current.Status == "cancelled" || current.Status == "provider_acknowledged" ||
		(current.Status == "delivery_unknown" && (prompt.Status == "delivery_unknown" || current.Code != "" && current.Code != "delivery_unknown")) {
		return current, nil
	}
	if persistErr := store.UpdateAgentPrompt(prompt); persistErr != nil {
		return prompt, persistErr
	}
	if prompt.Status == "provider_acknowledged" {
		_, _ = s.AppendAgentEvent(AgentEvent{SessionID: prompt.SessionID, Provider: ms.info.Provider, TaskID: prompt.TaskID, PromptID: prompt.PromptID, TurnID: prompt.TurnID, Source: "provider", Type: "prompt.acknowledged"})
	}
	return store.GetAgentPrompt(prompt.SessionID, prompt.PromptID)
}

func existingAgentPrompt(store AgentPromptStore, request AgentPrompt) (AgentPrompt, bool, error) {
	previous, err := store.GetAgentPrompt(request.SessionID, request.PromptID)
	if errors.Is(err, ErrSessionNotFound) {
		return AgentPrompt{}, false, nil
	}
	if err != nil {
		return AgentPrompt{}, false, err
	}
	sum := sha256.Sum256([]byte(request.Content))
	if previous.ContentDigest != hex.EncodeToString(sum[:]) || previous.TaskID != request.TaskID || previous.IdempotencyKey != request.IdempotencyKey {
		return AgentPrompt{}, true, ErrPromptConflict
	}
	return previous, true, nil
}
