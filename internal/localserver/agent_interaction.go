package localserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/auth"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/server"
	"github.com/orchael/bridgectl/internal/telemetry"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const pendingDetailLimit = 128 * 1024

// Keep the separation between exact bytes and a display copy. A redaction,
// unsupported request shape or omitted detail disables remote decisions.
func pendingDisplay(response *bridgev1.GetAgentPendingRequestResponse) ([]byte, bool, error) {
	if response.Request == nil {
		return []byte(`{"pendingState":"none","request":null,"complete":true,"redacted":false,"reasonCode":""}`), true, nil
	}
	p := proto.CloneOf(response.Request)
	redacted := false
	clean := func(value string) string {
		visible := telemetry.DefaultRedactor(value)
		visible = telemetry.DefaultRedactor(stringMapControl(visible))
		redacted = redacted || visible != value
		return visible
	}
	p.Command = clean(p.Command)
	p.WorkingDirectory = clean(p.WorkingDirectory)
	p.PermissionScope = clean(p.PermissionScope)
	if !scopeStringsClean(p.PermissionScope, clean) {
		// A decoded scope value needs redaction. Omit the entire scope so no
		// escaped credential survives and no approval decision is offered.
		p.PermissionScope = ""
		redacted = true
	}
	if p.Type == string(bridge.PendingRequestInput) && p.Justification != "" {
		// Question context is a JSON string containing provider-supplied text.
		// Decode before sanitizing so escaped quotes and controls cannot hide.
		var context struct {
			Header             string   `json:"header,omitempty"`
			ChoiceDescriptions []string `json:"choiceDescriptions,omitempty"`
		}
		decoder := json.NewDecoder(strings.NewReader(p.Justification))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&context); err != nil || decoder.Decode(new(any)) != io.EOF {
			p.Justification = ""
			redacted = true
		} else {
			context.Header = clean(context.Header)
			for i := range context.ChoiceDescriptions {
				context.ChoiceDescriptions[i] = clean(context.ChoiceDescriptions[i])
			}
			p.Justification = bridge.AgentQuestionContext(context.Header, context.ChoiceDescriptions)
		}
	} else {
		p.Justification = clean(p.Justification)
	}
	p.Question = clean(p.Question)
	for i := range p.Choices {
		p.Choices[i] = clean(p.Choices[i])
	}
	switch p.ReasonCode {
	case "", "unsupported_request", "experimental_disabled", "detail_oversized", "malformed_request", "unknown_request_field", "invalid_command",
		"invalid_working_directory", "unknown_scope", "redacted_detail", "provider_decision_unavailable",
		"approval_id_present", "invalid_approval_id", "environment_id_present", "invalid_environment_id",
		"invalid_approval_kind", "unsupported_approval_kind", "invalid_started_at_ms",
		"environment_missing", "environment_not_local", "executor_identity_unavailable", "executor_namespace_mismatch", "executor_version_unverified", "executor_turn_unverified",
		"executor_directory_invalid", "executor_address_mismatch", "executor_endpoint_unavailable", "executor_endpoint_owner",
		"executor_alias_invalid", "executor_socket_invalid", "executor_platform_unsupported", "executor_transport_invalid",
		"executor_endpoint_changed", "executor_socket_control", "executor_peer_credentials", "executor_peer_uid",
		"executor_pidfd_unavailable", "executor_exe_unreadable", "executor_namespace_unreadable", "executor_peer_stale",
		"invalid_network_amendments", "network_amendments_present", "invalid_network_context",
		"additional_permissions", "invalid_command_actions", "invalid_exec_amendment":
	default:
		p.ReasonCode = "unsupported_request"
	}
	_, digestErr := hex.DecodeString(p.Digest)
	complete := !redacted && p.RequestId != "" && len(p.RequestId) <= 256 &&
		p.Revision > 0 && len(p.Digest) == 64 && digestErr == nil
	switch p.Type {
	case string(bridge.PendingRequestApproval):
		complete = complete && p.ReasonCode == "" && p.Command != "" && p.WorkingDirectory != "" && p.PermissionScope != "" && len(p.AvailableDecisions) != 0
	case string(bridge.PendingRequestInput):
		complete = complete && p.Question != "" && (p.FreeTextSupported || len(p.Choices) != 0)
	default:
		complete = false
	}
	expired := p.ExpiresAt != nil && (!p.ExpiresAt.IsValid() || !p.ExpiresAt.AsTime().After(time.Now()))
	complete = complete && !expired
	if !complete {
		p.AvailableDecisions = nil
	}
	reasonCode := ""
	if !complete {
		reasonCode = "incomplete_request"
		if len(p.AvailableDecisions) == 0 && response.Request.Type == string(bridge.PendingRequestApproval) && len(response.Request.AvailableDecisions) == 0 {
			reasonCode = "provider_decision_unavailable"
		}
		if p.Type == string(bridge.PendingRequestApproval) {
			if p.ReasonCode != "" {
				reasonCode = p.ReasonCode
			}
		}
		if expired {
			reasonCode = "expired_request"
		}
		if redacted {
			reasonCode = "redacted_detail"
		}
	}
	raw, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(p)
	if err != nil {
		return nil, false, err
	}
	// Hash the exact compact, HTML-escaped bytes carried in the control
	// envelope. protojson whitespace is deliberately unstable across builds.
	raw, err = json.Marshal(json.RawMessage(raw))
	if err != nil {
		return nil, false, err
	}
	if len(raw) > pendingDetailLimit {
		complete = false
		if !redacted && (reasonCode == "" || reasonCode == "incomplete_request") {
			reasonCode = "detail_oversized"
		}
		raw, err = (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(&bridgev1.AgentPendingRequest{
			SessionId: p.SessionId, Type: p.Type, RequestId: p.RequestId, Revision: p.Revision, Digest: p.Digest, TurnId: p.TurnId,
		})
		if err != nil {
			return nil, false, err
		}
	}
	var address string
	if complete {
		sum := sha256.Sum256(raw)
		address = hex.EncodeToString(sum[:])
	}
	data, err := json.Marshal(struct {
		PendingState  string          `json:"pendingState"`
		DetailVersion int             `json:"detailVersion"`
		DetailSHA256  string          `json:"detailSha256,omitempty"`
		Request       json.RawMessage `json:"request"`
		Complete      bool            `json:"complete"`
		Redacted      bool            `json:"redacted"`
		ReasonCode    string          `json:"reasonCode"`
	}{"pending", 1, address, raw, complete, redacted, reasonCode})
	return data, complete, err
}

func scopeStringsClean(scope string, clean func(string) string) bool {
	trimmed := strings.TrimSpace(scope)
	if !json.Valid([]byte(trimmed)) {
		// Other providers also use plain scope labels such as single_command.
		return !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") && !strings.HasPrefix(trimmed, `"`)
	}
	var value any
	if !bridge.ValidReviewJSON([]byte(trimmed)) || json.Unmarshal([]byte(trimmed), &value) != nil {
		return false
	}
	var check func(any) bool
	check = func(value any) bool {
		switch v := value.(type) {
		case string:
			return clean(v) == v
		case []any:
			for _, item := range v {
				if !check(item) {
					return false
				}
			}
		case map[string]any:
			for key, item := range v {
				if clean(key) != key || !check(item) {
					return false
				}
			}
		}
		return true
	}
	return check(value)
}

func stringMapControl(value string) string {
	return strings.Map(func(r rune) rune {
		if (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, value)
}

type agentInteractionParams struct {
	DetailSHA string   `json:"detailSha256,omitempty"`
	Session   string   `json:"sessionId"`
	Task      string   `json:"taskId"`
	Prompt    string   `json:"promptId"`
	Turn      string   `json:"turnId"`
	Request   string   `json:"requestId"`
	Revision  uint64   `json:"revision,string"`
	Digest    string   `json:"digest"`
	Key       string   `json:"idempotencyKey"`
	Decision  string   `json:"decision,omitempty"`
	Answers   []string `json:"answers,omitempty"`
}

func newAgentInteractionFunc(rpc *server.BridgeServer, sup *bridge.Supervisor) func(context.Context, string, json.RawMessage) (json.RawMessage, string) {
	return func(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, string) {
		var p agentInteractionParams
		if json.Unmarshal(raw, &p) != nil || p.Task == "" || p.Prompt == "" || p.Turn == "" {
			return nil, "invalid_request"
		}
		if ctx.Err() != nil {
			return nil, "deadline_exceeded"
		}
		info, err := sup.Get(p.Session)
		if err != nil {
			return nil, "not_found"
		}
		ctx = auth.ContextWithClaims(ctx, &auth.BridgeClaims{ProjectID: info.ProjectID})
		prompt, err := sup.GetAgentPrompt(p.Session, p.Prompt)
		if err != nil || prompt.TaskID != p.Task || prompt.TurnID != p.Turn {
			return nil, "stale_request"
		}
		switch prompt.Status {
		case "completed", "failed", "cancelled":
			return nil, "stale_request"
		}
		caps, err := sup.GetAgentControlCapabilities(p.Session)
		if err != nil || caps.ProtocolVersion != "1.0" {
			return nil, "unsupported"
		}
		if ctx.Err() != nil {
			return nil, "deadline_exceeded"
		}
		var reply proto.Message
		switch method {
		case "InterruptTurn":
			if !caps.TurnInterruptionSupported {
				return nil, "unsupported"
			}
			reply, err = rpc.InterruptTurn(ctx, &bridgev1.InterruptTurnRequest{SessionId: p.Session, TurnId: p.Turn})
		case "AnswerAgentQuestion", "DecideAgentApproval":
			detail, readErr := rpc.AgentPendingRequestForInteraction(ctx, &bridgev1.GetAgentPendingRequestRequest{SessionId: p.Session})
			if readErr != nil {
				return nil, agentRPCErrorCode(readErr)
			}
			pending := detail.Request
			if pending == nil || pending.SessionId != p.Session || pending.RequestId != p.Request || pending.Revision != p.Revision ||
				pending.Digest != p.Digest || pending.TurnId != p.Turn || pending.PromptId != p.Prompt || pending.TaskId != p.Task ||
				(pending.ExpiresAt != nil && !pending.ExpiresAt.AsTime().After(time.Now())) {
				return nil, "stale_request"
			}
			display, complete, displayErr := pendingDisplay(detail)
			if displayErr != nil || !complete {
				return nil, "incomplete_request"
			}
			if ctx.Err() != nil {
				return nil, "deadline_exceeded"
			}
			if method == "DecideAgentApproval" {
				var evidence struct {
					Request      json.RawMessage
					DetailSHA256 string
				}
				if json.Unmarshal(display, &evidence) != nil || ((len(evidence.Request) > 32<<10 || p.DetailSHA != "") && p.DetailSHA != evidence.DetailSHA256) {
					return nil, "incomplete_request"
				}
			}
			if method == "AnswerAgentQuestion" {
				if !caps.StructuredQuestionsSupported || pending.Type != string(bridge.PendingRequestInput) {
					return nil, "unsupported"
				}
				reply, err = rpc.AnswerAgentQuestion(ctx, &bridgev1.AnswerAgentQuestionRequest{SessionId: p.Session, RequestId: p.Request, Revision: p.Revision, Digest: p.Digest, IdempotencyKey: p.Key, Answers: p.Answers})
			} else {
				if !caps.StructuredApprovalSupported || pending.Type != string(bridge.PendingRequestApproval) ||
					!slices.Contains(pending.AvailableDecisions, p.Decision) {
					return nil, "unsupported"
				}
				reply, err = rpc.DecideAgentApproval(ctx, &bridgev1.DecideAgentApprovalRequest{SessionId: p.Session, RequestId: p.Request, Revision: p.Revision, Digest: p.Digest, IdempotencyKey: p.Key, Decision: p.Decision})
			}
		default:
			return nil, "unsupported"
		}
		if err != nil {
			return nil, agentRPCErrorCode(err)
		}
		data, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(reply)
		if err != nil {
			return nil, "unavailable"
		}
		return data, ""
	}
}

func newAgentInteractionEvidenceFunc(sup *bridge.Supervisor) func(string, string, string, uint64, string, string, string) (json.RawMessage, string) {
	return func(method, session, request string, revision uint64, digest, key, effect string) (json.RawMessage, string) {
		evidence, ok, err := sup.ReadAgentInteractionEvidence(method, session, request, revision, digest, key, effect)
		if err != nil {
			return nil, "unavailable"
		}
		if !ok {
			return nil, "not_found"
		}
		data, err := json.Marshal(evidence)
		if err != nil {
			return nil, "unavailable"
		}
		return data, ""
	}
}
