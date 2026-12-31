package localserver

import (
	"context"
	"encoding/json"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/auth"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/server"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// The authenticated outbound connection is authorized by Bridge for the exact
// installation and session. Reuse the gRPC handlers without opening a listener.
func newAgentReadFunc(rpc *server.BridgeServer, sup *bridge.Supervisor) func(context.Context, string, json.RawMessage) (json.RawMessage, string) {
	return func(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, string) {
		if ctx.Err() != nil {
			return nil, "deadline_exceeded"
		}
		var selection struct {
			Session string `json:"sessionId"`
		}
		if json.Unmarshal(raw, &selection) != nil || selection.Session == "" {
			return nil, "invalid_request"
		}
		info, err := sup.Get(selection.Session)
		if err != nil {
			return nil, "not_found"
		}
		ctx = auth.ContextWithClaims(ctx, &auth.BridgeClaims{ProjectID: info.ProjectID})
		if ctx.Err() != nil {
			return nil, "deadline_exceeded"
		}

		var result proto.Message
		switch method {
		case "GetAgentCapabilities":
			var req bridgev1.GetAgentCapabilitiesRequest
			if protojson.Unmarshal(raw, &req) != nil || req.SessionId != selection.Session {
				return nil, "invalid_request"
			}
			result, err = rpc.GetAgentCapabilities(ctx, &req)
		case "GetAgentPrompt":
			var req bridgev1.GetAgentPromptRequest
			if protojson.Unmarshal(raw, &req) != nil || req.SessionId != selection.Session {
				return nil, "invalid_request"
			}
			result, err = rpc.GetAgentPrompt(ctx, &req)
		case "GetAgentEvents":
			var req bridgev1.GetAgentEventsRequest
			if protojson.Unmarshal(raw, &req) != nil || req.SessionId != selection.Session || req.Limit == 0 || req.Limit > 16 {
				return nil, "invalid_request"
			}
			result, err = rpc.GetAgentEvents(ctx, &req)
		case "GetAgentPendingRequest":
			var req bridgev1.GetAgentPendingRequestRequest
			var address detailAddress
			if !bridge.ValidReviewJSON(raw) || json.Unmarshal(raw, &address) != nil {
				return nil, "invalid_request"
			}
			if address.SHA != "" {
				if !address.valid(raw, selection.Session) {
					return nil, "invalid_request"
				}
				req.SessionId = selection.Session
			} else if protojson.Unmarshal(raw, &req) != nil || req.SessionId != selection.Session {
				return nil, "invalid_request"
			}
			pending, err := rpc.GetAgentPendingRequest(ctx, &req)
			if err != nil {
				return nil, agentRPCErrorCode(err)
			}
			if address.SHA != "" && pending.Request == nil {
				return nil, "stale_request"
			}
			if pending.Request == nil {
				// A stale projection or lost adapter is not proof that nothing is pending.
				current, lookupErr := sup.Get(selection.Session)
				if lookupErr != nil {
					return nil, "unavailable"
				}
				if (current.State != bridge.SessionStateRunning && current.State != bridge.SessionStateAttached) || current.Recovered || current.Interaction.Pending != nil || (current.Interaction.State != bridge.InteractionIdle && current.Interaction.State != bridge.InteractionWorking) {
					return json.RawMessage(`{"pendingState":"unknown","request":null,"complete":false,"redacted":false,"reasonCode":"pending_unverified"}`), ""
				}
			}
			var origin *bridge.ManualOrigin
			if pending.Request == nil {
				origin = sup.ManualOrigin(selection.Session, "", "")
			} else if p := pending.Request; p.ReasonCode == "executor_turn_unverified" && p.TaskId == "" && p.PromptId == "" {
				origin = sup.ManualOrigin(selection.Session, p.RequestId, p.Digest)
				if origin != nil && origin.TurnID == p.TurnId {
					// Native choices describe the verified callback for observation only.
					// The mutation path independently requires a real durable prompt.
					p.ReasonCode = ""
					p.AvailableDecisions = []string{"approve_once", "reject"}
				} else {
					origin = nil
				}
			}
			data, complete, err := pendingDisplay(pending)
			if err == nil && complete && origin != nil {
				var fields map[string]json.RawMessage
				if json.Unmarshal(data, &fields) != nil {
					return nil, "unavailable"
				}
				fields["manualOrigin"], err = json.Marshal(origin)
				if err != nil {
					return nil, "unavailable"
				}
				fields["observationOnly"] = json.RawMessage("true")
				data, err = json.Marshal(fields)
			}
			if err != nil {
				return nil, "unavailable"
			}
			if address.SHA != "" && (!complete || !address.matches(data)) {
				return nil, "stale_request"
			}
			return data, ""
		case "GetAgentTurnResult":
			var req bridgev1.GetAgentTurnResultRequest
			if protojson.Unmarshal(raw, &req) != nil || req.SessionId != selection.Session {
				return nil, "invalid_request"
			}
			result, err = rpc.GetAgentTurnResult(ctx, &req)
		default:
			return nil, "unsupported"
		}
		if err != nil {
			return nil, agentRPCErrorCode(err)
		}
		data, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(result)
		if err != nil {
			return nil, "unavailable"
		}
		return data, ""
	}
}

func agentRPCErrorCode(err error) string {
	switch status.Code(err) {
	case codes.NotFound:
		return "not_found"
	case codes.Unimplemented:
		return "unsupported"
	case codes.InvalidArgument:
		return "invalid_request"
	case codes.AlreadyExists:
		return "idempotency_conflict"
	case codes.FailedPrecondition:
		// Only the explicit pre-dispatch stale error is definitive. Other
		// failed preconditions may represent ambiguous terminal writes.
		if status.Convert(err).Message() == "stale agent request" {
			return "stale_request"
		}
		return "unavailable"
	case codes.DeadlineExceeded, codes.Canceled:
		return "deadline_exceeded"
	default:
		return "unavailable"
	}
}

// Prompt delivery uses both the transport deadline and the daemon's durable
// prompt ledger. Keep the forwarded deadline bound to the request context.
func newAgentPromptFunc(rpc *server.BridgeServer, sup *bridge.Supervisor) func(context.Context, json.RawMessage) (json.RawMessage, string) {
	return func(ctx context.Context, raw json.RawMessage) (json.RawMessage, string) {
		var req bridgev1.SendAgentPromptRequest
		if protojson.Unmarshal(raw, &req) != nil || req.ExecutionDeadline == nil ||
			req.ExecutionDeadline.CheckValid() != nil {
			return nil, "invalid_request"
		}
		deadline, ok := ctx.Deadline()
		if !ok || !req.ExecutionDeadline.AsTime().Equal(deadline) || ctx.Err() != nil {
			return nil, "deadline_exceeded"
		}
		info, err := sup.Get(req.SessionId)
		if err != nil {
			return nil, "not_found"
		}
		if ctx.Err() != nil {
			return nil, "deadline_exceeded"
		}
		ctx = auth.ContextWithClaims(ctx, &auth.BridgeClaims{ProjectID: info.ProjectID})
		result, err := rpc.SendAgentPrompt(ctx, &req)
		if err != nil {
			return nil, agentRPCErrorCode(err)
		}
		data, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(result)
		if err != nil {
			return nil, "unavailable"
		}
		return data, ""
	}
}
