package bridgecontrol

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type agentReadRequest struct {
	ID       string          `json:"request_id"`
	Method   string          `json:"method"`
	Deadline time.Time       `json:"deadline"`
	Params   json.RawMessage `json:"params"`
}

type agentReadResponse struct {
	ID     string          `json:"request_id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result,omitempty"`
	Code   string          `json:"code,omitempty"`
}

func (c *Client) agentRead(ctx context.Context, request agentReadRequest) agentReadResponse {
	reply := agentReadResponse{ID: request.ID, Method: request.Method}
	switch request.Method {
	case "GetAgentCapabilities", "GetAgentPrompt", "GetAgentEvents", "GetAgentTurnResult":
	default:
		reply.Code = "unsupported"
		return reply
	}
	if c.cfg.AgentReadFunc == nil {
		reply.Code = "unsupported"
		return reply
	}
	if uuid.Validate(request.ID) != nil || len(request.Params) == 0 || len(request.Params) > 4096 {
		reply.Code = "invalid_request"
		return reply
	}
	if request.Deadline.IsZero() || time.Until(request.Deadline) > 10*time.Second {
		reply.Code = "invalid_request"
		return reply
	}
	ctx, cancel := context.WithDeadline(ctx, request.Deadline)
	defer cancel()
	if ctx.Err() == nil {
		reply.Result, reply.Code = c.cfg.AgentReadFunc(ctx, request.Method, request.Params)
	}
	if ctx.Err() != nil {
		reply.Code = "deadline_exceeded"
	}
	if len(reply.Result) > 240*1024 {
		reply.Code = "unavailable"
	}
	if reply.Code != "" {
		reply.Result = nil
	}
	return reply
}
