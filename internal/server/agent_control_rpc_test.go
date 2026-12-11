package server

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/auth"
	"github.com/orchael/bridgectl/internal/bridge"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type rpcStructuredProvider struct {
	serverTestProvider
	sink    func(bridge.AgentEvent) error
	pending *bridge.AgentPendingRequest
}

func (p *rpcStructuredProvider) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	command := exec.CommandContext(ctx, "/bin/cat")
	command.Dir = cfg.RepoPath
	return command, nil
}
func (p *rpcStructuredProvider) AgentControlCapabilities(string) bridge.AgentControlCapabilities {
	return bridge.AgentControlCapabilities{ControlLevel: "partial", StructuredPromptSupported: true, StructuredMessagesSupported: true,
		PromptAcknowledgementSupported: true, StructuredQuestionsSupported: true, StructuredApprovalSupported: true,
		PendingSummarySupported: true, RemoteResponseSupported: true, TurnInterruptionSupported: true, EventReplaySupported: true, StructuredResultsSupported: true}
}
func (p *rpcStructuredProvider) SetAgentEventSink(_ string, sink func(bridge.AgentEvent) error) {
	p.sink = sink
}
func (p *rpcStructuredProvider) StartAgentTurn(context.Context, bridge.AgentPrompt) (bridge.AgentTurnStartResult, error) {
	return bridge.AgentTurnStartResult{TurnID: "turn-1", ProviderAcknowledged: true}, nil
}
func (p *rpcStructuredProvider) GetAgentPendingRequest(string) (*bridge.AgentPendingRequest, error) {
	return p.pending, nil
}
func (p *rpcStructuredProvider) DecideExactApproval(_ context.Context, sessionID, requestID string, _ uint64, _, _ string) error {
	return p.sink(bridge.AgentEvent{SessionID: sessionID, Provider: "structured-fake", Source: "provider", Type: "response.acknowledged", RequestID: requestID})
}
func (p *rpcStructuredProvider) AnswerExactQuestion(_ context.Context, sessionID, requestID string, _ uint64, _ string, _ []string) error {
	return p.sink(bridge.AgentEvent{SessionID: sessionID, Provider: "structured-fake", Source: "provider", Type: "response.acknowledged", RequestID: requestID})
}
func (p *rpcStructuredProvider) InterruptTurn(_ context.Context, _, turnID string) error {
	if turnID != "turn-1" {
		return bridge.ErrPendingRequestMismatch
	}
	return nil
}
func (p *rpcStructuredProvider) ActiveTurnID(string) string { return "turn-1" }

func TestAgentControlRPCEndToEndContract(t *testing.T) {
	registry := bridge.NewRegistry()
	provider := &rpcStructuredProvider{serverTestProvider: serverTestProvider{id: "structured-fake", version: "1"}}
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	store, err := bridge.NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	supervisor := bridge.NewSupervisor(registry, bridge.DefaultPolicy(), 1024*1024, time.Minute, bridge.WithStore(store))
	defer supervisor.Close()
	s := New(supervisor, registry, nil, RateLimitConfig{GlobalRPS: 1000, GlobalBurst: 1000, StartSessionPerClientRPS: 100, StartSessionPerClientBurst: 100}, "test", nil, nil, "", "")
	ctx := auth.ContextWithClaims(context.Background(), &auth.BridgeClaims{ProjectID: "project"})
	sessionID, promptID := uuid.NewString(), uuid.NewString()
	if _, err := s.StartSession(ctx, &bridgev1.StartSessionRequest{ProjectId: "project", SessionId: sessionID, RepoPath: t.TempDir(), Provider: "structured-fake"}); err != nil {
		t.Fatal(err)
	}
	capabilities, err := s.GetAgentCapabilities(ctx, &bridgev1.GetAgentCapabilitiesRequest{SessionId: sessionID})
	if err != nil || !capabilities.Capabilities.StructuredPromptSupported || capabilities.Capabilities.SessionResumeSupported {
		t.Fatalf("capabilities = %+v, %v", capabilities, err)
	}
	prompt := &bridgev1.SendAgentPromptRequest{SessionId: sessionID, PromptId: promptID, TaskId: "task-1", IdempotencyKey: "key-1", Content: "Review the code"}
	accepted, err := s.SendAgentPrompt(ctx, prompt)
	if err != nil || accepted.Status != "provider_acknowledged" || accepted.TurnId != "turn-1" {
		t.Fatalf("prompt = %+v, %v", accepted, err)
	}
	lookup, err := s.GetAgentPrompt(ctx, &bridgev1.GetAgentPromptRequest{SessionId: sessionID, PromptId: promptID})
	if err != nil || lookup.Status != "provider_acknowledged" || lookup.SubmittedAt == nil {
		t.Fatalf("prompt lookup = %+v, %v", lookup, err)
	}
	page, err := s.GetAgentEvents(ctx, &bridgev1.GetAgentEventsRequest{SessionId: sessionID, Limit: 2})
	if err != nil || len(page.Events) != 2 || page.NextSequence != 2 || page.Gap {
		t.Fatalf("first replay page = %+v, %v", page, err)
	}
	page, err = s.GetAgentEvents(ctx, &bridgev1.GetAgentEventsRequest{SessionId: sessionID, AfterSequence: page.NextSequence})
	if err != nil || len(page.Events) != 1 || page.Events[0].Type != "prompt.acknowledged" {
		t.Fatalf("second replay page = %+v, %v", page, err)
	}
	if _, err := supervisor.AppendAgentEvent(bridge.AgentEvent{SessionID: sessionID, Provider: "structured-fake", Source: "provider", Type: "assistant.message", TaskID: "task-1", PromptID: promptID, TurnID: "turn-1", Payload: map[string]string{"text": "Review complete", "phase": "final_answer"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := supervisor.AppendAgentEvent(bridge.AgentEvent{SessionID: sessionID, Provider: "structured-fake", Source: "provider", Type: "turn.completed", TaskID: "task-1", PromptID: promptID, TurnID: "turn-1"}); err != nil {
		t.Fatal(err)
	}
	result, err := s.GetAgentTurnResult(ctx, &bridgev1.GetAgentTurnResultRequest{SessionId: sessionID, TurnId: "turn-1"})
	if err != nil || result.Status != "completed" || result.Text != "Review complete" || result.TaskId != "task-1" {
		t.Fatalf("structured result = %+v, %v", result, err)
	}
	digest := strings.Repeat("a", 64)
	provider.pending = &bridge.AgentPendingRequest{ID: "approval-1", Revision: 1, Digest: digest, Type: bridge.PendingRequestApproval,
		SessionID: sessionID, TaskID: "task-1", TurnID: "turn-1", Command: "python3 -c print(1)", WorkingDirectory: "/repo",
		PermissionScope: "sandbox_escape", AvailableDecisions: []string{"approve_once", "reject"}}
	pending, err := s.GetAgentPendingRequest(ctx, &bridgev1.GetAgentPendingRequestRequest{SessionId: sessionID})
	if err != nil || pending.Request.Command == "" || pending.Request.Digest != digest || pending.Request.WorkingDirectory != "/repo" {
		t.Fatalf("pending approval = %+v, %v", pending, err)
	}
	decision, err := s.DecideAgentApproval(ctx, &bridgev1.DecideAgentApprovalRequest{SessionId: sessionID, RequestId: "approval-1", Revision: 1, Digest: digest, Decision: "approve_once", IdempotencyKey: "decision-key"})
	if err != nil || decision.Status != "provider_acknowledged" || !decision.ProviderAcknowledged {
		t.Fatalf("exact decision = %+v, %v", decision, err)
	}
	if _, err := s.DecideAgentApproval(ctx, &bridgev1.DecideAgentApprovalRequest{SessionId: sessionID, RequestId: "approval-1", Revision: 1, Digest: digest, Decision: "reject", IdempotencyKey: "other-key"}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("conflicting decision code = %v", status.Code(err))
	}
	provider.pending = &bridge.AgentPendingRequest{ID: "question-1", Revision: 1, Digest: digest, Type: bridge.PendingRequestInput,
		SessionID: sessionID, TaskID: "task-1", TurnID: "turn-1", Question: "Which file?", Choices: []string{"one", "two"}}
	question, err := s.GetAgentPendingRequest(ctx, &bridgev1.GetAgentPendingRequestRequest{SessionId: sessionID})
	if err != nil || question.Request.Question != "Which file?" || len(question.Request.Choices) != 2 {
		t.Fatalf("pending question = %+v, %v", question, err)
	}
	if _, err := s.AnswerAgentQuestion(ctx, &bridgev1.AnswerAgentQuestionRequest{SessionId: sessionID, RequestId: "question-1", Revision: 1, Digest: digest, Answers: []string{"not-a-choice"}, IdempotencyKey: "invalid-key"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid answer code = %v", status.Code(err))
	}
	answer, err := s.AnswerAgentQuestion(ctx, &bridgev1.AnswerAgentQuestionRequest{SessionId: sessionID, RequestId: "question-1", Revision: 1, Digest: digest, Answers: []string{"one"}, IdempotencyKey: "answer-key"})
	if err != nil || answer.Status != "provider_acknowledged" || !answer.ProviderAcknowledged {
		t.Fatalf("typed answer = %+v, %v", answer, err)
	}
	if _, err := s.InterruptTurn(ctx, &bridgev1.InterruptTurnRequest{SessionId: sessionID, TurnId: "wrong"}); status.Code(err) == codes.OK {
		t.Fatal("wrong turn was interrupted")
	}
	if interrupt, err := s.InterruptTurn(ctx, &bridgev1.InterruptTurnRequest{SessionId: sessionID, TurnId: "turn-1"}); err != nil || !interrupt.ProviderAccepted {
		t.Fatalf("exact turn interrupt = %+v, %v", interrupt, err)
	}
	if _, err := s.GetAgentTurnResult(ctx, &bridgev1.GetAgentTurnResultRequest{SessionId: sessionID, TurnId: "missing"}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing result code = %v", status.Code(err))
	}
	if _, err := s.GetAgentPrompt(ctx, &bridgev1.GetAgentPromptRequest{SessionId: uuid.NewString(), PromptId: promptID}); status.Code(err) == codes.OK {
		t.Fatal("cross-session prompt lookup was authorized")
	}
	if _, err := s.GetAgentEvents(context.Background(), &bridgev1.GetAgentEventsRequest{SessionId: sessionID}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated replay code = %v", status.Code(err))
	}
	if _, err := s.GetAgentPendingRequest(ctx, &bridgev1.GetAgentPendingRequestRequest{SessionId: "invalid"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid session code = %v", status.Code(err))
	}
	if _, err := s.GetAgentPrompt(ctx, &bridgev1.GetAgentPromptRequest{SessionId: sessionID, PromptId: "invalid"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid prompt ID code = %v", status.Code(err))
	}
}
