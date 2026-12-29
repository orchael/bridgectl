package bridge

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// LocalReview is an in-process snapshot. Empty Parameters permits only a
// turn interruption. Never project this type onto any transport or journal.
type LocalReview struct {
	SessionID, TurnID, TaskID, PromptID  string
	RequestID, ProviderRequestID, Digest string
	Revision                             uint64
	Parameters, Reject                   string
}

type LocalReviewer interface {
	LocalReview(string) (LocalReview, error)
	ResolveLocal(context.Context, LocalReview, string) error
}

func localReviewLocked(ms *managedSession, id string) (LocalReviewer, LocalReview, error) {
	p, ok := ms.provider.(LocalReviewer)
	if !ok || ms.recovered || ms.info.SessionID != id || ms.info.ActiveWriterClientID != "" ||
		(ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached) {
		return nil, LocalReview{}, ErrRemoteResponseUnsupported
	}
	r, err := p.LocalReview(id)
	if err != nil || r.SessionID != id || r.TurnID == "" || r.PromptID == "" || r.TaskID == "" {
		return nil, LocalReview{}, ErrStaleAgentRequest
	}
	return p, r, nil
}

func (s *Supervisor) LocalReview(id string) (LocalReview, error) {
	s.mu.RLock()
	ms := s.sessions[id]
	s.mu.RUnlock()
	if ms == nil {
		return LocalReview{}, ErrSessionNotFound
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	_, r, err := localReviewLocked(ms, id)
	if err != nil {
		return LocalReview{}, err
	}
	if r.Parameters != "" {
		store, ok := s.store.(AgentDecisionStore)
		if !ok {
			return LocalReview{}, ErrRemoteResponseUnsupported
		}
		if _, found, e := store.GetAgentDecision(id, r.RequestID); e != nil || found {
			return LocalReview{}, ErrDecisionConflict
		}
	}
	return r, nil
}

func (s *Supervisor) ResolveLocal(ctx context.Context, r LocalReview, choice string) (AgentApprovalDecision, error) {
	if r.Parameters == "" || (choice != "approve_once" && choice != "reject") {
		return AgentApprovalDecision{}, ErrInvalidResponse
	}
	request := AgentApprovalDecision{SessionID: r.SessionID, RequestID: r.RequestID, Revision: r.Revision, Digest: r.Digest, Decision: choice, IdempotencyKey: uuid.NewString()}
	return s.decideApproval(ctx, request, &r)
}

// Wait only for durable provider evidence. A timeout leaves delivery unchanged.
func (s *Supervisor) AwaitLocalReceipt(ctx context.Context, d AgentApprovalDecision) bool {
	store, ok := s.store.(AgentDecisionStore)
	if !ok {
		return false
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		current, found, err := store.GetAgentDecision(d.SessionID, d.RequestID)
		if err != nil || !found || current.Digest != d.Digest || current.IdempotencyKey != d.IdempotencyKey {
			return false
		}
		if current.ProviderAcknowledged {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// CancelLocal holds the same writer fence as InterruptTurnWithReceipt. The
// adapter checks the owner and waiting state again as it claims the interrupt.
func (s *Supervisor) CancelLocal(ctx context.Context, r LocalReview) error {
	s.mu.RLock()
	ms := s.sessions[r.SessionID]
	s.mu.RUnlock()
	if ms == nil {
		return ErrSessionNotFound
	}
	ms.inputMu.Lock()
	defer ms.inputMu.Unlock()
	ms.mu.Lock()
	defer ms.mu.Unlock()
	p, current, err := localReviewLocked(ms, r.SessionID)
	if err != nil || current != r || r.Parameters != "" {
		return ErrStaleAgentRequest
	}
	return p.ResolveLocal(ctx, r, "cancel_turn")
}
