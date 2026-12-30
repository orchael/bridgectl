package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	bolt "go.etcd.io/bbolt"
)

type AgentApprovalDecision struct {
	SessionID            string    `json:"sessionId"`
	RequestID            string    `json:"requestId"`
	Revision             uint64    `json:"revision"`
	Digest               string    `json:"digest"`
	Decision             string    `json:"decision"`
	IdempotencyKey       string    `json:"idempotencyKey"`
	Status               string    `json:"status"`
	Code                 string    `json:"code,omitempty"`
	ProviderAcknowledged bool      `json:"providerAcknowledged"`
	DecidedAt            time.Time `json:"decidedAt"`
}

var ErrDecisionConflict = errors.New("conflicting approval decision")

type AgentDecisionStore interface {
	GetAgentDecision(string, string) (AgentApprovalDecision, bool, error)
	ClaimAgentDecision(AgentApprovalDecision) (AgentApprovalDecision, bool, error)
	UpdateAgentDecision(AgentApprovalDecision) error
}

func (s *BoltSessionStore) GetAgentDecision(sessionID, requestID string) (AgentApprovalDecision, bool, error) {
	var decision AgentApprovalDecision
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(agentDecisionsBucket).Get(promptKey(sessionID, requestID))
		if raw == nil {
			return nil
		}
		found = true
		return json.Unmarshal(raw, &decision)
	})
	return decision, found, err
}

func (s *BoltSessionStore) ClaimAgentDecision(decision AgentApprovalDecision) (AgentApprovalDecision, bool, error) {
	if decision.SessionID == "" || decision.RequestID == "" || decision.Digest == "" || decision.IdempotencyKey == "" ||
		len(decision.SessionID) > 256 || len(decision.RequestID) > 256 || len(decision.Digest) != 64 || len(decision.IdempotencyKey) > 256 ||
		(decision.Decision != "approve_once" && decision.Decision != "reject") || decision.Revision == 0 {
		return AgentApprovalDecision{}, false, ErrInvalidArgument
	}
	decision.Status = "accepted"
	decision.DecidedAt = time.Now().UTC()
	claimed := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(agentDecisionsBucket)
		key := promptKey(decision.SessionID, decision.RequestID)
		if raw := bucket.Get(key); raw != nil {
			var old AgentApprovalDecision
			if json.Unmarshal(raw, &old) != nil {
				return ErrDecisionConflict
			}
			if old.Digest != decision.Digest || old.Revision != decision.Revision || old.Decision != decision.Decision || old.IdempotencyKey != decision.IdempotencyKey {
				return ErrDecisionConflict
			}
			decision = old
			return nil
		}
		prefix := []byte(decision.SessionID + "/")
		count := 0
		cursor := bucket.Cursor()
		for k, _ := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = cursor.Next() {
			count++
			if count >= promptLedgerLimit {
				return ErrPromptLedgerFull
			}
		}
		raw, _ := json.Marshal(decision)
		if err := bucket.Put(key, raw); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return decision, claimed, err
}

func (s *BoltSessionStore) UpdateAgentDecision(decision AgentApprovalDecision) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(agentDecisionsBucket)
		key := promptKey(decision.SessionID, decision.RequestID)
		raw := bucket.Get(key)
		if raw == nil {
			return ErrDecisionConflict
		}
		var old AgentApprovalDecision
		if json.Unmarshal(raw, &old) != nil || old.Digest != decision.Digest || old.Revision != decision.Revision || old.Decision != decision.Decision || old.IdempotencyKey != decision.IdempotencyKey {
			return ErrDecisionConflict
		}
		if decision.Status != "delivery_unknown" && decision.Status != "delivered" && decision.Status != "provider_acknowledged" && decision.Status != "rejected" {
			return ErrInvalidArgument
		}
		if agentResponseRank(old.Status) >= agentResponseRank(decision.Status) {
			return nil // An acknowledgement already advanced this exact decision.
		}
		encoded, _ := json.Marshal(decision)
		return bucket.Put(key, encoded)
	})
}

type ExactApprovalDecider interface {
	DecideExactApproval(context.Context, string, string, uint64, string, string) error
}

func (s *Supervisor) DecideAgentApproval(ctx context.Context, request AgentApprovalDecision) (AgentApprovalDecision, error) {
	return s.decideApproval(ctx, request, nil)
}

func (s *Supervisor) decideApproval(ctx context.Context, request AgentApprovalDecision, local *LocalReview) (AgentApprovalDecision, error) {
	store, ok := s.store.(AgentDecisionStore)
	if !ok {
		return AgentApprovalDecision{}, ErrRemoteResponseUnsupported
	}
	validatePrevious := func(previous AgentApprovalDecision) (AgentApprovalDecision, error) {
		if local != nil || previous.Digest != request.Digest || previous.Revision != request.Revision || previous.Decision != request.Decision || previous.IdempotencyKey != request.IdempotencyKey {
			return AgentApprovalDecision{}, ErrDecisionConflict
		}
		return previous, nil
	}
	if previous, found, err := store.GetAgentDecision(request.SessionID, request.RequestID); err != nil {
		return AgentApprovalDecision{}, err
	} else if found {
		return validatePrevious(previous)
	}
	s.mu.RLock()
	ms := s.sessions[request.SessionID]
	s.mu.RUnlock()
	if ms == nil {
		return AgentApprovalDecision{}, ErrSessionNotFound
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return AgentApprovalDecision{}, err
	}
	if previous, found, err := store.GetAgentDecision(request.SessionID, request.RequestID); err != nil {
		return AgentApprovalDecision{}, err
	} else if found {
		return validatePrevious(previous)
	}
	if ms.recovered {
		return AgentApprovalDecision{}, ErrSessionRecoveryUnavailable
	}
	if ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached {
		return AgentApprovalDecision{}, ErrSessionNotRunning
	}
	dispatch, err := approvalDispatch(ms, request, local)
	if err != nil {
		return AgentApprovalDecision{}, err
	}
	if err := ctx.Err(); err != nil {
		return AgentApprovalDecision{}, err
	}
	decision, claimed, err := store.ClaimAgentDecision(request)
	if err != nil || !claimed {
		return decision, err
	}
	decision.Status, decision.Code = "delivery_unknown", "delivery_unknown"
	if err := store.UpdateAgentDecision(decision); err != nil {
		return decision, err
	}
	if err := ctx.Err(); err != nil {
		return decision, err // Claimed but never dispatched; retain conservative unknown state.
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = dispatch(callCtx)
	if current, found, readErr := store.GetAgentDecision(request.SessionID, request.RequestID); readErr != nil {
		return decision, readErr
	} else if found && current.ProviderAcknowledged {
		return current, nil
	}
	if err == nil {
		decision.Status, decision.Code = "delivered", ""
	} else if errors.Is(err, ErrStaleAgentRequest) || errors.Is(err, ErrPendingRequestMismatch) {
		decision.Status, decision.Code = "rejected", "stale_request"
	}
	if persistErr := store.UpdateAgentDecision(decision); persistErr != nil {
		return decision, persistErr
	}
	current, _, err := store.GetAgentDecision(request.SessionID, request.RequestID)
	return current, err
}

func approvalDispatch(ms *managedSession, request AgentApprovalDecision, local *LocalReview) (func(context.Context) error, error) {
	if local != nil {
		p, current, err := localReviewLocked(ms, request.SessionID)
		if err != nil || current != *local || current.Parameters == "" {
			return nil, ErrStaleAgentRequest
		}
		return func(ctx context.Context) error { return p.ResolveLocal(ctx, current, request.Decision) }, nil
	}
	provider, ok := ms.provider.(ExactApprovalDecider)
	if !ok {
		return nil, ErrRemoteResponseUnsupported
	}
	getter, ok := ms.provider.(AgentPendingRequestProvider)
	if !ok {
		return nil, ErrRemoteResponseUnsupported
	}
	pending, err := getter.GetAgentPendingRequest(request.SessionID)
	if err != nil {
		return nil, err
	}
	if pending == nil || pending.Type != PendingRequestApproval || pending.ID != request.RequestID || pending.Revision != request.Revision || pending.Digest != request.Digest {
		return nil, ErrStaleAgentRequest
	}
	allowed := false
	for _, choice := range pending.AvailableDecisions {
		if choice == request.Decision {
			allowed = true
		}
	}
	if !allowed {
		return nil, ErrRemoteResponseUnsupported
	}

	return func(callCtx context.Context) error {
		return provider.DecideExactApproval(callCtx, request.SessionID, request.RequestID, request.Revision, request.Digest, request.Decision)
	}, nil
}
