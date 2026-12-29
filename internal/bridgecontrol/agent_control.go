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
	case "GetAgentCapabilities", "GetAgentPrompt", "GetAgentEvents", "GetAgentTurnResult", "GetAgentPendingRequest", "GetAgentInteractionReceipt":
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
		if request.Method == "GetAgentInteractionReceipt" {
			reply.Result, reply.Code = c.readInteractionReceipt(request.Params)
		} else {
			reply.Result, reply.Code = c.cfg.AgentReadFunc(ctx, request.Method, request.Params)
		}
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
const agentReplyWriteBudget = 250 * time.Millisecond

func (c *Client) dispatchAgentRead(connectionCtx context.Context, conn *websocket.Conn, request agentReadRequest) {
	c.scheduleAgentReply(connectionCtx, c.agentReadSlots, request, c.agentRead, func(ctx context.Context, reply agentReadResponse) error {
		return c.writeEnvelope(ctx, conn, "agent_control_read_result", reply)
	})
}

func (c *Client) scheduleAgentReply(connectionCtx context.Context, slots chan struct{}, request agentReadRequest, run func(context.Context, agentReadRequest) agentReadResponse, send func(context.Context, agentReadResponse) error) {
	write := func(reply agentReadResponse) {
		deadline := time.Now().Add(agentReplyWriteBudget)
		if reply.Code != "deadline_exceeded" && !request.Deadline.IsZero() && request.Deadline.Before(deadline) {
			deadline = request.Deadline
		}
		ctx, cancel := context.WithDeadline(connectionCtx, deadline)
		defer cancel()
		if ctx.Err() == nil {
			_ = send(ctx, reply)
		}
	}
	if c.launchWorker(slots, func(workerCtx context.Context) {
		ctx, cancel := context.WithCancel(connectionCtx)
		defer cancel()
		stopWorker := context.AfterFunc(workerCtx, cancel)
		defer stopWorker()

		if request.Deadline.IsZero() || time.Until(request.Deadline) > 10*time.Second {
			write(run(ctx, request))
			return
		}
		ctx, cancelDeadline := context.WithDeadline(ctx, request.Deadline)
		defer cancelDeadline()
		done := make(chan struct{})
		stopReply := context.AfterFunc(ctx, func() {
			defer close(done)
			if ctx.Err() == context.DeadlineExceeded && workerCtx.Err() == nil {
				write(agentReadResponse{ID: request.ID, Method: request.Method, Code: "deadline_exceeded"})
			}
		})
		reply := run(ctx, request)
		if !stopReply() {
			<-done
			return
		}
		if ctx.Err() != context.Canceled && workerCtx.Err() == nil {
			write(reply)
		}
	}) {
		return
	}
	// Limit overload replies separately, including across reconnects. If the
	// peer cannot accept even that reply, Bridge will time out its lookup.
	c.launchWorker(c.agentOverloadSlots, func(ctx context.Context) {
		if ctx.Err() == nil {
			write(agentReadResponse{ID: request.ID, Method: request.Method, Code: "unavailable"})
		}
	})
}

func (c *Client) canPrompt() bool {
	return c.cfg.AgentPromptFunc != nil && c.cfg.CommandPath != "" && (c.cfg.JournalReady == nil || c.cfg.JournalReady())
}

func (c *Client) agentPrompt(ctx context.Context, request agentReadRequest) agentReadResponse {
	reply := agentReadResponse{ID: request.ID, Method: request.Method, Code: "invalid_request"}
	var selection struct {
		Session string `json:"sessionId"`
	}
	if request.Method != "SendAgentPrompt" || uuid.Validate(request.ID) != nil ||
		len(request.Params) > 128*1024 || json.Unmarshal(request.Params, &selection) != nil ||
		uuid.Validate(selection.Session) != nil || request.Deadline.IsZero() || time.Until(request.Deadline) > 10*time.Second {
		return reply
	}
	if !c.canPrompt() {
		reply.Code = "unsupported"
		return reply
	}
	ctx, cancel := context.WithDeadline(ctx, request.Deadline)
	defer cancel()
	if ctx.Err() != nil {
		reply.Code = "deadline_exceeded"
		return reply
	}
	if !c.leaseMu.TryLock() {
		reply.Code = "unavailable"
		return reply
	}
	defer c.leaseMu.Unlock()
	c.identityMu.Lock()
	org, install := c.organizationID, c.installationID
	c.identityMu.Unlock()
	sealed, err := c.sessionInputSealed(org, install, selection.Session)
	bound, boundErr := c.sessionExecutionBound(org, install, selection.Session)
	if err != nil || boundErr != nil || org == "" || install == "" || sealed || bound {
		reply.Code = "unavailable"
		return reply
	}
	if ctx.Err() != nil {
		reply.Code = "deadline_exceeded"
		return reply
	}
	reply.Result, reply.Code = c.cfg.AgentPromptFunc(ctx, request.Params)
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
