package bridge

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

type agentControlProbe struct {
	testProvider
	pending      *AgentPendingRequest
	prompts      int
	decisions    int
	answers      int
	startErr     error
	decisionErr  error
	answerErr    error
	lastAnswer   []string
	lastDecision string
}

func (p *agentControlProbe) StartAgentTurn(context.Context, AgentPrompt) (AgentTurnStartResult, error) {
	p.prompts++
	if p.startErr != nil {
		return AgentTurnStartResult{}, p.startErr
	}
	return AgentTurnStartResult{TurnID: "turn-1", ProviderAcknowledged: true}, nil
}
func (p *agentControlProbe) GetAgentPendingRequest(string) (*AgentPendingRequest, error) {
	return p.pending, nil
}
func (p *agentControlProbe) DecideExactApproval(_ context.Context, _, _ string, _ uint64, _, decision string) error {
	p.decisions++
	p.lastDecision = decision
	return p.decisionErr
}
func (p *agentControlProbe) AnswerExactQuestion(_ context.Context, _, _ string, _ uint64, _ string, answers []string) error {
	p.answers++
	p.lastAnswer = append([]string(nil), answers...)
	return p.answerErr
}

func newAgentControlTestSupervisor(t *testing.T) (*Supervisor, *BoltSessionStore, *agentControlProbe) {
	t.Helper()
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	provider := &agentControlProbe{testProvider: testProvider{id: "fake"}}
	sup := &Supervisor{store: store, sessions: map[string]*managedSession{
		"s": {info: SessionInfo{SessionID: "s", Provider: "fake", State: SessionStateRunning}, provider: provider},
	}}
	return sup, store, provider
}

func TestAgentPromptCancelledWhileWaitingForInputLockIsNotClaimed(t *testing.T) {
	sup, store, provider := newAgentControlTestSupervisor(t)
	ms := sup.sessions["s"]
	ms.inputMu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := sup.SendAgentPrompt(ctx, AgentPrompt{SessionID: "s", PromptID: "queued", TaskID: "task", IdempotencyKey: "key", Content: "hello"})
		done <- err
	}()
	cancel()
	ms.inputMu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expired prompt = %v", err)
	}
	if _, err := store.GetAgentPrompt("s", "queued"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("expired prompt was durably claimed: %v", err)
	}
	if provider.prompts != 0 {
		t.Fatalf("expired prompt reached provider %d times", provider.prompts)
	}
}

func TestAgentControlCancelledWhileWaitingForSessionLockDoesNotRespond(t *testing.T) {
	t.Run("approval", func(t *testing.T) {
		sup, store, provider := newAgentControlTestSupervisor(t)
		digest := strings.Repeat("a", 64)
		provider.pending = &AgentPendingRequest{ID: "approval", Revision: 1, Digest: digest, Type: PendingRequestApproval,
			SessionID: "s", AvailableDecisions: []string{"approve_once", "reject"}}
		ms := sup.sessions["s"]
		ms.mu.Lock()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := sup.DecideAgentApproval(ctx, AgentApprovalDecision{SessionID: "s", RequestID: "approval", Revision: 1,
				Digest: digest, Decision: "approve_once", IdempotencyKey: "key"})
			done <- err
		}()
		cancel()
		ms.mu.Unlock()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("expired approval = %v", err)
		}
		if _, found, err := store.GetAgentDecision("s", "approval"); err != nil || found || provider.decisions != 0 {
			t.Fatalf("expired approval claimed or delivered: found=%t calls=%d err=%v", found, provider.decisions, err)
		}
	})
	t.Run("question", func(t *testing.T) {
		sup, store, provider := newAgentControlTestSupervisor(t)
		digest := strings.Repeat("b", 64)
		provider.pending = &AgentPendingRequest{ID: "question", Revision: 1, Digest: digest, Type: PendingRequestInput,
			SessionID: "s", Choices: []string{"Yes", "No"}}
		ms := sup.sessions["s"]
		ms.mu.Lock()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := sup.AnswerAgentQuestion(ctx, AgentQuestionAnswer{SessionID: "s", RequestID: "question", Revision: 1,
				Digest: digest, Answers: []string{"Yes"}, IdempotencyKey: "key"})
			done <- err
		}()
		cancel()
		ms.mu.Unlock()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("expired answer = %v", err)
		}
		if _, found, err := store.GetAgentAnswer("s", "question"); err != nil || found || provider.answers != 0 {
			t.Fatalf("expired answer claimed or delivered: found=%t calls=%d err=%v", found, provider.answers, err)
		}
	})
}

func TestAgentControlPromptLifecycleAndWriterFence(t *testing.T) {
	sup, store, provider := newAgentControlTestSupervisor(t)
	request := AgentPrompt{SessionID: "s", PromptID: "prompt-1", TaskID: "task-1", IdempotencyKey: "key-1", Content: "Review the code"}
	result, err := sup.SendAgentPrompt(context.Background(), request)
	if err != nil || result.Status != "provider_acknowledged" || result.TurnID != "turn-1" || provider.prompts != 1 {
		t.Fatalf("prompt result = %+v, %v, calls=%d", result, err, provider.prompts)
	}
	page, err := store.LoadAgentEvents("s", 0, 10)
	if err != nil || len(page.Events) != 3 || page.Events[0].Type != "prompt.accepted" || page.Events[1].Type != "prompt.delivered" || page.Events[2].Type != "prompt.acknowledged" {
		t.Fatalf("prompt events = %+v, %v", page, err)
	}
	duplicate, err := sup.SendAgentPrompt(context.Background(), request)
	if err != nil || duplicate.Status != "provider_acknowledged" || provider.prompts != 1 {
		t.Fatalf("duplicate = %+v, %v, calls=%d", duplicate, err, provider.prompts)
	}
	request.Content = "Different work"
	if _, err := sup.SendAgentPrompt(context.Background(), request); !errors.Is(err, ErrPromptConflict) {
		t.Fatalf("changed duplicate = %v", err)
	}
	sup.sessions["s"].info.ActiveWriterClientID = "terminal"
	request.PromptID, request.IdempotencyKey = "prompt-2", "key-2"
	if _, err := sup.SendAgentPrompt(context.Background(), request); !errors.Is(err, ErrWriterConflict) {
		t.Fatalf("local writer conflict = %v", err)
	}
	sup.sessions["s"].info.ActiveWriterClientID = ""
	provider.startErr = ErrPendingRequestMismatch
	busy, err := sup.SendAgentPrompt(context.Background(), request)
	if err != nil || busy.Status != "failed" || busy.Code != "busy_or_unsupported" || provider.prompts != 2 {
		t.Fatalf("busy prompt = %+v, %v, calls=%d", busy, err, provider.prompts)
	}
	request.PromptID, request.IdempotencyKey = "prompt-3", "key-3"
	provider.startErr = context.DeadlineExceeded
	unknown, err := sup.SendAgentPrompt(context.Background(), request)
	if err != nil || unknown.Status != "delivery_unknown" || unknown.Code != "delivery_unknown" {
		t.Fatalf("uncertain delivery = %+v, %v", unknown, err)
	}
	if previous, err := store.GetAgentPrompt("s", "prompt-3"); err != nil || previous.Status != "delivery_unknown" {
		t.Fatalf("durable uncertainty = %+v, %v", previous, err)
	}
}

func TestAgentControlExactApprovalAndTypedQuestion(t *testing.T) {
	sup, store, provider := newAgentControlTestSupervisor(t)
	digest := strings.Repeat("a", 64)
	provider.pending = &AgentPendingRequest{ID: "approval-1", Revision: 1, Digest: digest, Type: PendingRequestApproval,
		SessionID: "s", AvailableDecisions: []string{"approve_once", "reject"}}
	decision := AgentApprovalDecision{SessionID: "s", RequestID: "approval-1", Revision: 1, Digest: digest, Decision: "approve_once", IdempotencyKey: "approval-key"}
	got, err := sup.DecideAgentApproval(context.Background(), decision)
	if err != nil || got.Status != "delivered" || got.ProviderAcknowledged || provider.decisions != 1 || provider.lastDecision != "approve_once" {
		t.Fatalf("approval = %+v, %v, calls=%d", got, err, provider.decisions)
	}
	if duplicate, err := sup.DecideAgentApproval(context.Background(), decision); err != nil || duplicate.Status != "delivered" || provider.decisions != 1 {
		t.Fatalf("duplicate approval = %+v, %v", duplicate, err)
	}
	decision.Decision = "reject"
	if _, err := sup.DecideAgentApproval(context.Background(), decision); !errors.Is(err, ErrDecisionConflict) {
		t.Fatalf("conflicting controller decision = %v", err)
	}
	decision.RequestID, decision.IdempotencyKey = "stale", "stale-key"
	if _, err := sup.DecideAgentApproval(context.Background(), decision); !errors.Is(err, ErrStaleAgentRequest) {
		t.Fatalf("stale approval = %v", err)
	}
	decision.RequestID, decision.IdempotencyKey = "approval-2", "approval-key-2"
	provider.pending.ID = "approval-2"
	provider.decisionErr = context.DeadlineExceeded
	unknown, err := sup.DecideAgentApproval(context.Background(), decision)
	if err != nil || unknown.Status != "delivery_unknown" || unknown.Code != "delivery_unknown" {
		t.Fatalf("uncertain approval = %+v, %v", unknown, err)
	}
	if saved, found, err := store.GetAgentDecision("s", "approval-2"); err != nil || !found || saved.Status != "delivery_unknown" {
		t.Fatalf("saved uncertain approval = %+v, %v, %v", saved, found, err)
	}

	provider.pending = &AgentPendingRequest{ID: "question-1", Revision: 2, Digest: digest, Type: PendingRequestInput,
		SessionID: "s", Choices: []string{"One", "Two"}, MultipleChoice: true}
	answer := AgentQuestionAnswer{SessionID: "s", RequestID: "question-1", Revision: 2, Digest: digest, IdempotencyKey: "answer-key", Answers: []string{"One", "Two"}}
	answered, err := sup.AnswerAgentQuestion(context.Background(), answer)
	if err != nil || answered.Status != "delivered" || answered.ProviderAcknowledged || provider.answers != 1 || len(provider.lastAnswer) != 2 {
		t.Fatalf("answer = %+v, %v, calls=%d", answered, err, provider.answers)
	}
	if duplicate, err := sup.AnswerAgentQuestion(context.Background(), answer); err != nil || duplicate.Status != "delivered" || provider.answers != 1 {
		t.Fatalf("duplicate answer = %+v, %v", duplicate, err)
	}
	answer.Answers = []string{"Two"}
	if _, err := sup.AnswerAgentQuestion(context.Background(), answer); !errors.Is(err, ErrAnswerConflict) {
		t.Fatalf("conflicting answer = %v", err)
	}
	answer.RequestID, answer.IdempotencyKey = "question-2", "answer-key-2"
	provider.pending.ID = "question-2"
	answer.Answers = []string{"not a choice"}
	if _, err := sup.AnswerAgentQuestion(context.Background(), answer); !errors.Is(err, ErrInvalidResponse) {
		t.Fatalf("invalid choice = %v", err)
	}
	answer.Answers = []string{"One"}
	answer.Revision = 1
	if _, err := sup.AnswerAgentQuestion(context.Background(), answer); !errors.Is(err, ErrStaleAgentRequest) {
		t.Fatalf("stale question = %v", err)
	}
	answer.Revision = 2
	provider.answerErr = context.DeadlineExceeded
	uncertain, err := sup.AnswerAgentQuestion(context.Background(), answer)
	if err != nil || uncertain.Status != "delivery_unknown" || uncertain.Code != "delivery_unknown" {
		t.Fatalf("uncertain answer = %+v, %v", uncertain, err)
	}
	if saved, found, err := store.GetAgentAnswer("s", "question-2"); err != nil || !found || saved.Status != "delivery_unknown" || len(saved.Answers) != 0 {
		t.Fatalf("saved uncertain answer = %+v, %v, %v", saved, found, err)
	}
}
