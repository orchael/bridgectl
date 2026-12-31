package bridgecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/factoryread"
)

// This is deliberately separate from DecideAgentApproval. No shell request,
// grant or provider decision is accepted on this channel.
func (c *Client) factoryRead(ctx context.Context, wire agentReadRequest) agentReadResponse {
	reply := agentReadResponse{ID: wire.ID, Method: wire.Method, Code: "unsupported"}
	if c.cfg.FactoryRead == nil || c.cfg.CommandPath == "" {
		return reply
	}
	reply.Code = "invalid_request"
	if len(wire.Params) > 4096 || !bridge.ValidReviewJSON(wire.Params) || uuid.Validate(wire.ID) != nil || time.Until(wire.Deadline) > 10*time.Second || !time.Now().Before(wire.Deadline) {
		return reply
	}
	ctx, cancel := context.WithDeadline(ctx, wire.Deadline)
	defer cancel()
	var req factoryread.Request
	dec := json.NewDecoder(bytes.NewReader(wire.Params))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || uuid.Validate(req.Session) != nil {
		return reply
	}
	canonical, _ := json.Marshal(req)
	if wire.Method == "Discover" {
		canonical, _ = json.Marshal(struct {
			Session string `json:"sessionId"`
		}{req.Session})
	} else if wire.Method != "Execute" || req.ID != wire.ID {
		return reply
	}
	// Canonical form also rejects field aliases and ambiguous null values.
	if !bytes.Equal(wire.Params, canonical) {
		return reply
	}
	reply.Code = "unavailable"
	if !c.leaseMu.TryLock() {
		return reply
	}
	defer c.leaseMu.Unlock()
	c.identityMu.Lock()
	org, install := c.organizationID, c.installationID
	c.identityMu.Unlock()
	sealed, err := c.sessionInputSealed(org, install, req.Session)
	bound, bindingErr := c.sessionExecutionBound(org, install, req.Session)
	if org == "" || install == "" || sealed || bound || err != nil || bindingErr != nil {
		return reply
	}
	reply.Code = "escalate"
	executor := c.cfg.FactoryRead(ctx, org, install, req.Session)
	if executor == nil {
		return reply
	}
	if wire.Method == "Discover" {
		policy, ok := executor.Discover(ctx, org, install, req.Session)
		if !ok {
			return reply
		}
		reply.Result, err = json.Marshal(policy)
	} else {
		result, runErr := executor.Run(ctx, org, install, req)
		if runErr != nil {
			return reply
		}
		reply.Result, err = json.Marshal(result)
	}
	if err == nil && ctx.Err() == nil {
		reply.Code = ""
	} else {
		reply.Result = nil
	}
	return reply
}
