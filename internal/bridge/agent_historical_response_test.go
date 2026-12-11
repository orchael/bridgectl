package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestHistoricalSessionReplaysExactResponsesWithoutRedelivery(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	decisionRequest := AgentApprovalDecision{SessionID: "s", RequestID: "approval", Revision: 1, Digest: "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef", Decision: "approve_once", IdempotencyKey: "decision-key"}
	decision, _, err := store.ClaimAgentDecision(decisionRequest)
	if err != nil {
		t.Fatal(err)
	}
	decision.Status = "delivery_unknown"
	if err := store.UpdateAgentDecision(decision); err != nil {
		t.Fatal(err)
	}
	answerRequest := AgentQuestionAnswer{SessionID: "s", RequestID: "question", Revision: 1, Digest: "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef", Answers: []string{"Blue"}, IdempotencyKey: "answer-key"}
	answer, _, err := store.ClaimAgentAnswer(answerRequest)
	if err != nil {
		t.Fatal(err)
	}
	answer.Status = "delivery_unknown"
	if err := store.UpdateAgentAnswer(answer); err != nil {
		t.Fatal(err)
	}
	s := &Supervisor{store: store}
	if got, err := s.DecideAgentApproval(context.Background(), decisionRequest); err != nil || got.Status != "delivery_unknown" {
		t.Fatalf("decision replay = %+v, %v", got, err)
	}
	if got, err := s.AnswerAgentQuestion(context.Background(), answerRequest); err != nil || got.Status != "delivery_unknown" {
		t.Fatalf("answer replay = %+v, %v", got, err)
	}
	conflict := decisionRequest
	conflict.Decision = "reject"
	if _, err := s.DecideAgentApproval(context.Background(), conflict); !errors.Is(err, ErrDecisionConflict) {
		t.Fatalf("conflicting historical decision = %v", err)
	}
	wrong := answerRequest
	wrong.Answers = []string{"Green"}
	if _, err := s.AnswerAgentQuestion(context.Background(), wrong); !errors.Is(err, ErrAnswerConflict) {
		t.Fatalf("conflicting historical answer = %v", err)
	}
}
