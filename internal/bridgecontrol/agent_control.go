package bridgecontrol

import (
	"context"
	"encoding/json"
	"time"

	"github.com/coder/websocket"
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

// Keep the limit on Client so reconnects cannot accumulate goroutines waiting
// on supervisor locks. A slot remains occupied until its callback unwinds.
const agentReadConcurrency = 4

func (c *Client) dispatchAgentRead(connectionCtx context.Context, conn *websocket.Conn, request agentReadRequest) error {
	write := func(reply agentReadResponse) error {
		if err := connectionCtx.Err(); err != nil {
			return err
		}
		return c.writeEnvelope(connectionCtx, conn, "agent_control_read_result", reply)
	}
	if c.launchWorker(c.agentReadSlots, func(workerCtx context.Context) {
		ctx, cancel := context.WithCancel(connectionCtx)
		defer cancel()
		stopWorker := context.AfterFunc(workerCtx, cancel)
		defer stopWorker()

		if request.Deadline.IsZero() || time.Until(request.Deadline) > 10*time.Second {
			_ = write(c.agentRead(ctx, request))
			return
		}
		ctx, cancelDeadline := context.WithDeadline(ctx, request.Deadline)
		defer cancelDeadline()
		done := make(chan struct{})
		stopReply := context.AfterFunc(ctx, func() {
			defer close(done)
			if ctx.Err() == context.DeadlineExceeded && workerCtx.Err() == nil {
				_ = write(agentReadResponse{ID: request.ID, Method: request.Method, Code: "deadline_exceeded"})
			}
		})
		reply := c.agentRead(ctx, request)
		if !stopReply() {
			<-done
			return
		}
		if ctx.Err() != context.Canceled && workerCtx.Err() == nil {
			_ = write(reply)
		}
	}) {
		return nil
	}
	return write(agentReadResponse{ID: request.ID, Method: request.Method, Code: "unavailable"})
}
