package localserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/google/uuid"
	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/auth"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/server"
	"google.golang.org/protobuf/proto"
)

func TestPendingDisplayPreservesExactMultilineAndBlocksUnsafeDetails(t *testing.T) {
	base := &bridgev1.AgentPendingRequest{RequestId: "request-1", Revision: 2, Digest: strings.Repeat("a", 64), Type: "approval",
		SessionId: "session", Command: "printf 'first\\n'\nprintf 'second\\n'", WorkingDirectory: "/repo", PermissionScope: "single_command",
		AvailableDecisions: []string{"approve_once", "reject"}}
	for _, tc := range []struct {
		name, command, reason string
		complete              bool
	}{
		{"multiline", base.Command, "", true},
		{"199 bytes", strings.Repeat("x", 199), "", true},
		{"200 bytes", strings.Repeat("x", 200), "", true},
		{"201 bytes", strings.Repeat("x", 201), "", true},
		{"utf8 beyond 200 bytes", strings.Repeat("界", 68), "", true},
		{"long structured", strings.Repeat("printf 'synthetic'\n", 180), "", true},
		{"secret", "TOKEN=example-secret\ncat file", "redacted_detail", false},
		{"terminal escape", "printf hi\x1b[31m", "redacted_detail", false},
		{"oversized", strings.Repeat("x", pendingDetailLimit+1), "detail_oversized", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := proto.CloneOf(base)
			copy.Command = tc.command
			raw, complete, err := pendingDisplay(&bridgev1.GetAgentPendingRequestResponse{Request: copy})
			if err != nil || complete != tc.complete || len(raw) > pendingDetailLimit+300 {
				t.Fatalf("complete=%v, size=%d, error=%v", complete, len(raw), err)
			}
			var display struct {
				Request struct {
					Command   string   `json:"command"`
					Decisions []string `json:"availableDecisions"`
				} `json:"request"`
				Complete   bool   `json:"complete"`
				ReasonCode string `json:"reasonCode"`
			}
			if err := json.Unmarshal(raw, &display); err != nil {
				t.Fatal(err)
			}
			if display.ReasonCode != tc.reason {
				t.Fatalf("reason code = %q, want %q", display.ReasonCode, tc.reason)
			}
			if tc.complete && display.Request.Command != tc.command {
				t.Fatalf("multiline command changed: %q", display.Request.Command)
			}
			if !tc.complete && (display.Complete || len(display.Request.Decisions) > 0 || strings.Contains(string(raw), "example-secret")) {
				t.Fatalf("unsafe details were offered")
			}
		})
	}
	missing := proto.CloneOf(base)
	missing.AvailableDecisions = nil
	raw, complete, err := pendingDisplay(&bridgev1.GetAgentPendingRequestResponse{Request: missing})
	if err != nil || complete || !strings.Contains(string(raw), `"reasonCode":"provider_decision_unavailable"`) {
		t.Fatalf("missing provider decision became actionable: %s %v %v", raw, complete, err)
	}
	for _, reason := range []string{"experimental_disabled", "detail_oversized", "unknown_scope", "malformed_request",
		"approval_id_present", "invalid_approval_id", "environment_id_present", "invalid_environment_id",
		"invalid_approval_kind", "unsupported_approval_kind", "invalid_started_at_ms",
		"environment_missing", "environment_not_local", "executor_identity_unavailable", "executor_namespace_mismatch", "executor_version_unverified", "executor_turn_unverified",
		"executor_directory_invalid", "executor_address_mismatch", "executor_endpoint_unavailable", "executor_endpoint_owner",
		"executor_alias_invalid", "executor_socket_invalid", "executor_platform_unsupported", "executor_transport_invalid",
		"executor_endpoint_changed", "executor_socket_control", "executor_peer_credentials", "executor_peer_uid",
		"executor_pidfd_unavailable", "executor_exe_unreadable", "executor_namespace_unreadable", "executor_peer_stale",
		"invalid_network_amendments", "network_amendments_present", "invalid_network_context",
		"additional_permissions", "invalid_command_actions", "invalid_exec_amendment"} {
		copy := proto.CloneOf(missing)
		copy.ReasonCode = reason
		raw, complete, err := pendingDisplay(&bridgev1.GetAgentPendingRequestResponse{Request: copy})
		if err != nil || complete || !strings.Contains(string(raw), `"reasonCode":"`+reason+`"`) {
			t.Fatalf("adapter reason %q lost: %s %v %v", reason, raw, complete, err)
		}
	}
	unknown := proto.CloneOf(missing)
	unknown.ReasonCode = "future_provider_instruction"
	raw, complete, err = pendingDisplay(&bridgev1.GetAgentPendingRequestResponse{Request: unknown})
	if err != nil || complete || !strings.Contains(string(raw), `"reasonCode":"unsupported_request"`) || strings.Contains(string(raw), "future_provider_instruction") {
		t.Fatalf("untrusted adapter reason leaked: %s %v %v", raw, complete, err)
	}
	unknown.AvailableDecisions = []string{"approve_once", "reject"}
	raw, complete, err = pendingDisplay(&bridgev1.GetAgentPendingRequestResponse{Request: unknown})
	if err != nil || complete || !strings.Contains(string(raw), `"reasonCode":"unsupported_request"`) || strings.Contains(string(raw), "future_provider_instruction") {
		t.Fatalf("unknown adapter reason became actionable: %s %v %v", raw, complete, err)
	}
}

func TestPendingDisplayRejectsEscapedScopeDetails(t *testing.T) {
	for _, tc := range []struct {
		name, scope string
	}{
		{"escaped secret value", `{"commandActions":[{"type":"unknown","command":"\u0054OKEN=example-secret"}]}`},
		{"escaped secret key", `{"\u0054OKEN=example-secret":"value"}`},
		{"escaped nested secret", `{"proposedExecpolicyAmendment":["{\"password\":\"example-secret\"}"]}`},
		{"escaped control", `{"commandActions":[{"type":"unknown","command":"printf\u001b[31m"}]}`},
		{"duplicate action key", `{"commandActions":[{"type":"unknown","command":"\u0054OKEN=example-secret","command":"printf safe"}]}`},
		{"duplicate escaped key", `{"outer":[{"a":1,"\u0061":2}]}`},
		{"malformed object", `{"commandActions":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &bridgev1.AgentPendingRequest{RequestId: "request-1", Revision: 1, Digest: strings.Repeat("a", 64), Type: "approval",
				Command: "printf safe", WorkingDirectory: "/workspace", PermissionScope: tc.scope,
				AvailableDecisions: []string{"approve_once", "reject"}}
			for _, reason := range []string{"", "malformed_request"} {
				request.ReasonCode = reason
				raw, complete, err := pendingDisplay(&bridgev1.GetAgentPendingRequestResponse{Request: request})
				if err != nil || complete || !strings.Contains(string(raw), `"redacted":true`) || !strings.Contains(string(raw), `"permissionScope":""`) ||
					!strings.Contains(string(raw), `"reasonCode":"redacted_detail"`) || strings.Contains(string(raw), "example-secret") ||
					strings.Contains(string(raw), `"approve_once"`) {
					t.Fatalf("unsafe scope was not omitted for reason %q (complete=%v, err=%v)", reason, complete, err)
				}
			}
		})
	}
}

func TestPendingQuestionContextRedaction(t *testing.T) {
	for _, tc := range []struct {
		name, header, description string
		complete                  bool
	}{
		{"ordinary", "Choose", "An option", true},
		{"nested secret", "Choose", `{"password":"example-secret"}`, false},
		{"header secret", `{"password":"example-secret"}`, "An option", false},
		{"escaped control", "Choose", "hidden\x1b[31mtext", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &bridgev1.AgentPendingRequest{RequestId: "question", Revision: 1, Digest: strings.Repeat("a", 64), Type: "input", Question: "Which?", Choices: []string{"one"}, Justification: bridge.AgentQuestionContext(tc.header, []string{tc.description})}
			raw, complete, err := pendingDisplay(&bridgev1.GetAgentPendingRequestResponse{Request: request})
			if err != nil || complete != tc.complete || strings.Contains(string(raw), "example-secret") || (!complete && !strings.Contains(string(raw), `"redacted":true`)) {
				t.Fatalf("unsafe or incomplete display: %s %v %v", raw, complete, err)
			}
		})
	}
}

type interactionProvider struct {
	pending                        *bridge.AgentPendingRequest
	sink                           func(bridge.AgentEvent) error
	prompt                         bridge.AgentPrompt
	answers, decisions, interrupts int
	answerUnknown                  bool
	ackApproval                    bool
	expireAfterRead                bool
}

func (*interactionProvider) ID() string                              { return "interaction-fixture" }
func (*interactionProvider) Binary() string                          { return "/bin/cat" }
func (*interactionProvider) PromptPattern() *regexp.Regexp           { return nil }
func (*interactionProvider) StartupTimeout() time.Duration           { return time.Second }
func (*interactionProvider) StopGrace() time.Duration                { return time.Second }
func (*interactionProvider) ValidateStartup(context.Context) error   { return nil }
func (*interactionProvider) Health(context.Context) error            { return nil }
func (*interactionProvider) Version(context.Context) (string, error) { return "1", nil }
func (*interactionProvider) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, "/bin/cat")
	cmd.Dir = cfg.RepoPath
	return cmd, nil
}
func (*interactionProvider) AgentControlCapabilities(string) bridge.AgentControlCapabilities {
	return bridge.AgentControlCapabilities{StructuredPromptSupported: true, StructuredApprovalSupported: true,
		StructuredQuestionsSupported: true, TurnInterruptionSupported: true, PendingSummarySupported: true, EventReplaySupported: true}
}
func (p *interactionProvider) SetAgentEventSink(_ string, sink func(bridge.AgentEvent) error) {
	p.sink = sink
}
func (p *interactionProvider) StartAgentTurn(_ context.Context, prompt bridge.AgentPrompt) (bridge.AgentTurnStartResult, error) {
	p.prompt = prompt
	return bridge.AgentTurnStartResult{TurnID: "turn-1", ProviderAcknowledged: true}, nil
}
func (p *interactionProvider) GetAgentPendingRequest(string) (*bridge.AgentPendingRequest, error) {
	pending := p.pending
	if p.expireAfterRead {
		p.pending = nil
		p.expireAfterRead = false
	}
	return pending, nil
}
func (p *interactionProvider) AnswerExactQuestion(context.Context, string, string, uint64, string, []string) error {
	p.answers++
	if p.answerUnknown {
		return errors.New("no provider response")
	}
	return nil
}
func (p *interactionProvider) DecideExactApproval(_ context.Context, session, request string, _ uint64, _, _ string) error {
	p.decisions++
	if p.ackApproval {
		return p.sink(bridge.AgentEvent{SessionID: session, Provider: p.ID(), Source: "provider", Type: "response.acknowledged", RequestID: request})
	}
	return nil
}
func (p *interactionProvider) InterruptTurn(_ context.Context, _ string, turn string) error {
	if turn != "turn-1" {
		return bridge.ErrPendingRequestMismatch
	}
	p.interrupts++
	return nil
}
func (*interactionProvider) ActiveTurnID(string) string { return "turn-1" }

func TestTypedInteractionLifecyclePreservesProviderEvidence(t *testing.T) {
	p := &interactionProvider{}
	reg := bridge.NewRegistry()
	if err := reg.Register(p); err != nil {
		t.Fatal(err)
	}
	store, err := bridge.NewBoltSessionStore(filepath.Join(t.TempDir(), "session.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	sup := bridge.NewSupervisor(reg, bridge.DefaultPolicy(), 65536, time.Minute, bridge.WithStore(store))
	defer sup.Close()
	rpc := server.New(sup, reg, testLogger(), server.RateLimitConfig{}, "", nil, nil, "", "")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	claims := auth.ContextWithClaims(ctx, &auth.BridgeClaims{ProjectID: "project"})
	id, prompt := uuid.NewString(), uuid.NewString()
	if _, err := rpc.StartSession(claims, &bridgev1.StartSessionRequest{SessionId: id, ProjectId: "project", RepoPath: t.TempDir(), Provider: p.ID()}); err != nil {
		t.Fatal(err)
	}
	deadline, _ := ctx.Deadline()
	params := func(fields map[string]any) json.RawMessage {
		fields["sessionId"], fields["taskId"], fields["promptId"] = id, "task-1", prompt
		raw, _ := json.Marshal(fields)
		return raw
	}
	send := newAgentPromptFunc(rpc, sup)
	if raw, code := send(ctx, params(map[string]any{"idempotencyKey": uuid.NewString(), "content": "Harmless fixture", "executionDeadline": deadline})); code != "" || !strings.Contains(string(raw), "provider_acknowledged") {
		t.Fatalf("typed prompt: %s %s", code, raw)
	}
	mutate := newAgentInteractionFunc(rpc, sup)
	burstOne := func() func(context.Context, string, json.RawMessage) (json.RawMessage, string) {
		limited := server.New(sup, reg, testLogger(), server.RateLimitConfig{GlobalRPS: 0.0001, GlobalBurst: 1}, "", nil, nil, "", "")
		return newAgentInteractionFunc(limited, sup)
	}
	prepare := func(kind bridge.PendingRequestType, request string) map[string]any {
		digest := strings.Repeat("b", 64)
		p.pending = &bridge.AgentPendingRequest{ID: request, Type: kind, Revision: 2, Digest: digest, SessionID: id, TaskID: "task-1",
			PromptID: prompt, TurnID: "turn-1", Question: "Which color?", Choices: []string{"blue", "green"},
			Command: "printf one\nprintf two", WorkingDirectory: "/repo", PermissionScope: "single_command", AvailableDecisions: []string{"approve_once", "reject"}}
		return map[string]any{"requestId": request, "revision": "2", "digest": digest, "turnId": "turn-1", "idempotencyKey": uuid.NewString()}
	}
	stale := prepare(bridge.PendingRequestInput, "question-race")
	stale["answers"] = []string{"blue"}
	p.expireAfterRead = true
	if raw, code := mutate(ctx, "AnswerAgentQuestion", params(stale)); code != "stale_request" || raw != nil || p.answers != 0 {
		t.Fatalf("question expired between preflight and mutation: %s %s calls=%d", code, raw, p.answers)
	}
	answer := prepare(bridge.PendingRequestInput, "question-1")
	answer["answers"] = []string{"blue"}
	p.answerUnknown = true
	limitedAnswer := burstOne()
	if raw, code := limitedAnswer(ctx, "AnswerAgentQuestion", params(answer)); code != "" || !strings.Contains(string(raw), "delivery_unknown") || p.answers != 1 {
		t.Fatalf("question uncertainty: %s %s, count=%d", code, raw, p.answers)
	}
	if _, code := limitedAnswer(ctx, "AnswerAgentQuestion", params(answer)); code != "unavailable" || p.answers != 1 {
		t.Fatalf("single mutation admission was not enforced: %s calls=%d", code, p.answers)
	}
	if _, code := mutate(ctx, "AnswerAgentQuestion", params(answer)); code != "" || p.answers != 1 {
		t.Fatalf("local answer ledger replay: %s calls=%d", code, p.answers)
	}
	if err := p.sink(bridge.AgentEvent{SessionID: id, Provider: p.ID(), Source: "provider", Type: "response.acknowledged", RequestID: "question-1"}); err != nil {
		t.Fatal(err)
	}
	evidence, code := newAgentInteractionEvidenceFunc(sup)("AnswerAgentQuestion", id, "question-1", 2, p.pending.Digest, answer["idempotencyKey"].(string), bridge.AgentAnswerDigest([]string{"blue"}))
	if code != "" || !strings.Contains(string(evidence), `"providerAcknowledged":true`) {
		t.Fatalf("provider evidence: %s %s", code, evidence)
	}

	if data, code := newAgentInteractionEvidenceFunc(sup)("AnswerAgentQuestion", id, "question-1", 2, p.pending.Digest, answer["idempotencyKey"].(string), bridge.AgentAnswerDigest([]string{"green"})); data != nil || code != "not_found" {
		t.Fatalf("acknowledgement crossed answer bodies: %s %s", code, data)
	}

	staleApproval := prepare(bridge.PendingRequestApproval, "approval-race")
	staleApproval["decision"] = "reject"
	p.expireAfterRead = true
	if raw, code := mutate(ctx, "DecideAgentApproval", params(staleApproval)); code != "stale_request" || raw != nil || p.decisions != 0 {
		t.Fatalf("approval expired between preflight and mutation: %s %s calls=%d", code, raw, p.decisions)
	}
	approval := prepare(bridge.PendingRequestApproval, "approval-1")
	approval["decision"] = "approve_once"
	approval["revision"] = "1"
	if _, code := mutate(ctx, "DecideAgentApproval", params(approval)); code != "stale_request" || p.decisions != 0 {
		t.Fatalf("stale approval: %s calls=%d", code, p.decisions)
	}
	approval["revision"] = "2"
	p.pending.Command = "TOKEN=example-secret"
	if _, code := mutate(ctx, "DecideAgentApproval", params(approval)); code != "incomplete_request" || p.decisions != 0 {
		t.Fatalf("redacted approval: %s calls=%d", code, p.decisions)
	}
	p.pending.Command = strings.Repeat("printf 'synthetic'\n", 180)
	p.pending.PermissionScope = `{"commandActions":null,"proposedExecpolicyAmendment":null,"networkApprovalContext":null,"additionalPermissions":null}`
	display, readCode := newAgentReadFunc(rpc, sup)(ctx, "GetAgentPendingRequest", json.RawMessage(`{"sessionId":"`+id+`"}`))
	if readCode != "" || !strings.Contains(string(display), `"complete":true`) || !strings.Contains(string(display), "printf 'synthetic'\\n") ||
		!strings.Contains(string(display), "networkApprovalContext") || !strings.Contains(string(display), `"workingDirectory":"/repo"`) {
		t.Fatalf("long approval disclosure incomplete: %s %s", readCode, display)
	}
	// The wire hash is mandatory when the compact review exceeds 32 KiB.
	p.pending.PermissionScope = strings.Repeat("x", 35000)
	readDetail := newAgentReadFunc(rpc, sup)
	long, code := readDetail(ctx, "GetAgentPendingRequest", json.RawMessage(`{"sessionId":"`+id+`"}`))
	var envelope struct {
		DetailSHA256 string
		PendingState string
	}
	if code != "" || json.Unmarshal(long, &envelope) != nil || len(envelope.DetailSHA256) != 64 || envelope.PendingState != "pending" {
		t.Fatal("missing detail evidence")
	}
	addr := detailAddress{Session: id, Request: p.pending.ID, Revision: "2", Digest: p.pending.Digest, SHA: envelope.DetailSHA256}
	selector, _ := json.Marshal(addr)
	if exact, code := readDetail(ctx, "GetAgentPendingRequest", selector); code != "" || !addr.matches(exact) {
		t.Fatalf("conditional read: %s", code)
	}
	for _, hash := range []string{"", strings.Repeat("0", 64)} {
		approval["detailSha256"] = hash
		if _, code := mutate(ctx, "DecideAgentApproval", params(approval)); code != "incomplete_request" || p.decisions != 0 {
			t.Fatalf("missing or altered content hash accepted: %s", code)
		}
	}
	approval["detailSha256"] = envelope.DetailSHA256
	p.ackApproval = true
	if raw, code := burstOne()(ctx, "DecideAgentApproval", params(approval)); code != "" || !strings.Contains(string(raw), `"providerAcknowledged":true`) || p.decisions != 1 {
		t.Fatalf("exact approval: %s %s calls=%d", code, raw, p.decisions)
	}
	reject := prepare(bridge.PendingRequestApproval, "approval-2")
	reject["decision"] = "reject"
	p.ackApproval = false
	if raw, code := mutate(ctx, "DecideAgentApproval", params(reject)); code != "" || !strings.Contains(string(raw), `"status":"delivered"`) ||
		!strings.Contains(string(raw), `"providerAcknowledged":false`) || p.decisions != 2 {
		t.Fatalf("exact rejection: %s %s calls=%d", code, raw, p.decisions)
	}
	if raw, code := mutate(ctx, "InterruptTurn", params(map[string]any{"turnId": "turn-1", "idempotencyKey": uuid.NewString()})); code != "" ||
		!strings.Contains(string(raw), `"providerAccepted":true`) || p.interrupts != 1 {
		t.Fatalf("interrupt receipt: %s %s calls=%d", code, raw, p.interrupts)
	}
	if err := p.sink(bridge.AgentEvent{SessionID: id, Provider: p.ID(), Source: "provider", Type: "turn.interrupted", TaskID: "task-1", PromptID: prompt, TurnID: "turn-1"}); err != nil {
		t.Fatal(err)
	}
	read := newAgentReadFunc(rpc, sup)
	raw, code := read(ctx, "GetAgentTurnResult", json.RawMessage(`{"sessionId":"`+id+`","turnId":"turn-1"}`))
	if code != "" || !strings.Contains(string(raw), `"status":"interrupted"`) {
		t.Fatalf("terminal result: %s %s", code, raw)
	}
}

func TestApprovalContentAddress(t *testing.T) {
	cmd := strings.Repeat("printf '界 <>& \\\"'\n", 320)
	scope, _ := json.Marshal(map[string]string{"command": cmd, "proposal": cmd})
	p := &bridgev1.AgentPendingRequest{SessionId: "s", RequestId: "r", Type: "approval", Revision: 3, Digest: strings.Repeat("a", 64), Command: cmd, WorkingDirectory: "/repo", PermissionScope: string(scope), AvailableDecisions: []string{"approve_once", "reject"}}
	response := &bridgev1.GetAgentPendingRequestResponse{Request: p}
	read := func() string {
		raw, complete, err := pendingDisplay(response)
		var d struct {
			Request       json.RawMessage
			DetailVersion int
			DetailSHA256  string
		}
		if err != nil || !complete || json.Unmarshal(raw, &d) != nil || d.DetailVersion != 1 || len(d.Request) <= 32768 || len(d.Request) > pendingDetailLimit {
			t.Fatalf("invalid display, size %d: %v", len(raw), err)
		}
		h := sha256.Sum256(d.Request)
		var copy bridgev1.AgentPendingRequest
		if hex.EncodeToString(h[:]) != d.DetailSHA256 || protojson.Unmarshal(d.Request, &copy) != nil || !proto.Equal(p, &copy) {
			t.Fatal("altered review copy")
		}
		return d.DetailSHA256
	}
	first := read()
	address := detailAddress{Session: "s", Request: "r", Revision: "3", Digest: p.Digest, SHA: first}
	original, _, _ := pendingDisplay(response)
	if !address.matches(original) {
		t.Fatal("address did not match original")
	}
	for _, field := range []string{"session", "request", "revision", "digest", "sha"} {
		bad := address
		switch field {
		case "session":
			bad.Session = "wrong"
		case "request":
			bad.Request = "wrong"
		case "revision":
			bad.Revision = "4"
		case "digest":
			bad.Digest = strings.Repeat("b", 64)
		case "sha":
			bad.SHA = strings.Repeat("c", 64)
		}
		if bad.matches(original) {
			t.Fatalf("accepted altered %s", field)
		}
	}
	if first != read() {
		t.Fatal("address unstable")
	}
	p.Command += "x"
	if first == read() {
		t.Fatal("address failed to bind command")
	}
	p.ExpiresAt = timestamppb.New(time.Now().Add(-time.Minute))
	raw, ok, err := pendingDisplay(response)
	if err != nil || ok || !strings.Contains(string(raw), "expired_request") || strings.Contains(string(raw), "detailSha256") {
		t.Fatal("expired evidence actionable")
	}
}
