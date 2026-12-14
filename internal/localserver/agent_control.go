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
		case "GetAgentTurnResult":
			var req bridgev1.GetAgentTurnResultRequest
			if protojson.Unmarshal(raw, &req) != nil || req.SessionId != selection.Session {
				return nil, "invalid_request"
			}
			result, err = rpc.GetAgentTurnResult(ctx, &req)
		default:
			return nil, "unsupported"
		}
		switch status.Code(err) {
		case codes.OK:
		case codes.NotFound:
			return nil, "not_found"
		case codes.Unimplemented:
			return nil, "unsupported"
		case codes.InvalidArgument:
			return nil, "invalid_request"
		default:
			return nil, "unavailable"
		}
		data, err := (protojson.MarshalOptions{EmitUnpopulated: true}).Marshal(result)
		if err != nil {
			return nil, "unavailable"
		}
		return data, ""
	}
}
