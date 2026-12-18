package bridge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"
)

type AgentQuestionAnswer struct {
	SessionID            string    `json:"sessionId"`
	RequestID            string    `json:"requestId"`
	Revision             uint64    `json:"revision"`
	Digest               string    `json:"digest"`
	Answers              []string  `json:"-"`
	AnswerDigest         string    `json:"answerDigest"`
	IdempotencyKey       string    `json:"idempotencyKey"`
	Status               string    `json:"status"`
	Code                 string    `json:"code,omitempty"`
	ProviderAcknowledged bool      `json:"providerAcknowledged"`
	AnsweredAt           time.Time `json:"answeredAt"`
}

var ErrAnswerConflict = errors.New("conflicting question answer")

type AgentAnswerStore interface {
	GetAgentAnswer(string, string) (AgentQuestionAnswer, bool, error)
	ClaimAgentAnswer(AgentQuestionAnswer) (AgentQuestionAnswer, bool, error)
	UpdateAgentAnswer(AgentQuestionAnswer) error
}

type ExactQuestionAnswerer interface {
	AnswerExactQuestion(context.Context, string, string, uint64, string, []string) error
}

func validateAgentAnswers(p *AgentPendingRequest, answers []string) error {
	if len(answers) == 0 || (!p.MultipleChoice && len(answers) != 1) || len(answers) > 32 {
		return ErrInvalidResponse
	}
	seen := make(map[string]bool, len(answers))
	for _, answer := range answers {
		if ValidateResponse(answer) != nil || seen[answer] {
			return ErrInvalidResponse
		}
		seen[answer] = true
		if slices.Contains(p.Choices, answer) {
			continue
		}
		if !p.FreeTextSupported {
			return ErrInvalidResponse
		}
	}
	return nil
}

func agentResponseRank(status string) int {
	switch status {
	case "accepted":
		return 0
	case "delivery_unknown":
		return 1
	case "delivered":
		return 2
	case "provider_acknowledged", "rejected":
		return 3
	default:
		return -1
	}
}

func (s *BoltSessionStore) GetAgentAnswer(sessionID, requestID string) (AgentQuestionAnswer, bool, error) {
	var answer AgentQuestionAnswer
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(agentAnswersBucket).Get(promptKey(sessionID, requestID))
		if raw == nil {
			return nil
		}
		found = true
		return json.Unmarshal(raw, &answer)
	})
	return answer, found, err
}

// AgentAnswerDigest binds the ordered response values without storing them.
func AgentAnswerDigest(answers []string) string {
	encoded, _ := json.Marshal(answers)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func (s *BoltSessionStore) ClaimAgentAnswer(answer AgentQuestionAnswer) (AgentQuestionAnswer, bool, error) {
	if answer.SessionID == "" || answer.RequestID == "" || answer.Revision == 0 || len(answer.Digest) != 64 || answer.IdempotencyKey == "" ||
		len(answer.SessionID) > 256 || len(answer.RequestID) > 256 || len(answer.IdempotencyKey) > 256 || len(answer.Answers) == 0 || len(answer.Answers) > 32 {
		return AgentQuestionAnswer{}, false, ErrInvalidArgument
	}
	for _, value := range answer.Answers {
		if ValidateResponse(value) != nil {
			return AgentQuestionAnswer{}, false, ErrInvalidArgument
		}
	}
	answer.AnswerDigest = AgentAnswerDigest(answer.Answers)
	answer.Answers = nil
	answer.Status, answer.AnsweredAt = "accepted", time.Now().UTC()
	claimed := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(agentAnswersBucket)
		key := promptKey(answer.SessionID, answer.RequestID)
		if raw := bucket.Get(key); raw != nil {
			var old AgentQuestionAnswer
			if json.Unmarshal(raw, &old) != nil || old.Digest != answer.Digest || old.Revision != answer.Revision || old.AnswerDigest != answer.AnswerDigest || old.IdempotencyKey != answer.IdempotencyKey {
				return ErrAnswerConflict
			}
			answer = old
			return nil
		}
		prefix, count := []byte(answer.SessionID+"/"), 0
		cursor := bucket.Cursor()
		for k, _ := cursor.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, _ = cursor.Next() {
			count++
			if count >= promptLedgerLimit {
				return ErrPromptLedgerFull
			}
		}
		raw, _ := json.Marshal(answer)
		if err := bucket.Put(key, raw); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return answer, claimed, err
}

func (s *BoltSessionStore) UpdateAgentAnswer(answer AgentQuestionAnswer) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(agentAnswersBucket)
		key := promptKey(answer.SessionID, answer.RequestID)
		raw := bucket.Get(key)
		if raw == nil {
			return ErrAnswerConflict
		}
		var old AgentQuestionAnswer
		if json.Unmarshal(raw, &old) != nil || old.Digest != answer.Digest || old.Revision != answer.Revision || old.AnswerDigest != answer.AnswerDigest || old.IdempotencyKey != answer.IdempotencyKey {
			return ErrAnswerConflict
		}
		if answer.Status != "delivery_unknown" && answer.Status != "delivered" && answer.Status != "provider_acknowledged" && answer.Status != "rejected" {
			return ErrInvalidArgument
		}
		if agentResponseRank(old.Status) >= agentResponseRank(answer.Status) {
			return nil // An acknowledgement already advanced this exact answer.
		}
		encoded, _ := json.Marshal(answer)
		return bucket.Put(key, encoded)
	})
}

func (s *Supervisor) AnswerAgentQuestion(ctx context.Context, request AgentQuestionAnswer) (AgentQuestionAnswer, error) {
	store, ok := s.store.(AgentAnswerStore)
	if !ok {
		return AgentQuestionAnswer{}, ErrRemoteResponseUnsupported
	}
	validatePrevious := func(prior AgentQuestionAnswer) (AgentQuestionAnswer, error) {
		if prior.Digest != request.Digest || prior.Revision != request.Revision || prior.AnswerDigest != AgentAnswerDigest(request.Answers) || prior.IdempotencyKey != request.IdempotencyKey {
			return AgentQuestionAnswer{}, ErrAnswerConflict
		}
		return prior, nil
	}
	if prior, found, err := store.GetAgentAnswer(request.SessionID, request.RequestID); err != nil {
		return AgentQuestionAnswer{}, err
	} else if found {
		return validatePrevious(prior)
	}
	s.mu.RLock()
	ms := s.sessions[request.SessionID]
	s.mu.RUnlock()
	if ms == nil {
		return AgentQuestionAnswer{}, ErrSessionNotFound
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return AgentQuestionAnswer{}, err
	}
	if prior, found, err := store.GetAgentAnswer(request.SessionID, request.RequestID); err != nil {
		return AgentQuestionAnswer{}, err
	} else if found {
		return validatePrevious(prior)
	}
	if ms.recovered {
		return AgentQuestionAnswer{}, ErrSessionRecoveryUnavailable
	}
	if ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached {
		return AgentQuestionAnswer{}, ErrSessionNotRunning
	}
	if ms.info.ActiveWriterClientID != "" {
		return AgentQuestionAnswer{}, ErrWriterConflict
	}
	provider, ok := ms.provider.(ExactQuestionAnswerer)
	if !ok {
		return AgentQuestionAnswer{}, ErrRemoteResponseUnsupported
	}
	getter, ok := ms.provider.(AgentPendingRequestProvider)
	if !ok {
		return AgentQuestionAnswer{}, ErrRemoteResponseUnsupported
	}
	pending, err := getter.GetAgentPendingRequest(request.SessionID)
	if err != nil {
		return AgentQuestionAnswer{}, err
	}
	if pending == nil || pending.Type != PendingRequestInput || pending.ID != request.RequestID || pending.Revision != request.Revision || pending.Digest != request.Digest || (!pending.ExpiresAt.IsZero() && !pending.ExpiresAt.After(time.Now())) {
		return AgentQuestionAnswer{}, ErrStaleAgentRequest
	}
	if err := validateAgentAnswers(pending, request.Answers); err != nil {
		return AgentQuestionAnswer{}, err
	}
	if err := ctx.Err(); err != nil {
		return AgentQuestionAnswer{}, err
	}
	answers := append([]string(nil), request.Answers...)
	answer, claimed, err := store.ClaimAgentAnswer(request)
	if err != nil || !claimed {
		return answer, err
	}
	answer.Status, answer.Code = "delivery_unknown", "delivery_unknown"
	if err := store.UpdateAgentAnswer(answer); err != nil {
		return answer, err
	}
	if err := ctx.Err(); err != nil {
		return answer, err // Claimed but never dispatched; retain conservative unknown state.
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = provider.AnswerExactQuestion(callCtx, request.SessionID, request.RequestID, request.Revision, request.Digest, answers)
	if current, found, readErr := store.GetAgentAnswer(request.SessionID, request.RequestID); readErr != nil {
		return answer, readErr
	} else if found && current.ProviderAcknowledged {
		return current, nil
	}
	if err == nil {
		answer.Status, answer.Code = "delivered", ""
	} else if errors.Is(err, ErrStaleAgentRequest) || errors.Is(err, ErrPendingRequestMismatch) {
		answer.Status, answer.Code = "rejected", "stale_request"
	}
	if persistErr := store.UpdateAgentAnswer(answer); persistErr != nil {
		return answer, persistErr
	}
	current, _, err := store.GetAgentAnswer(request.SessionID, request.RequestID)
	return current, err
}
