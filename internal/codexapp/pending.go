package codexapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
)

func requestDigest(env envelope) string {
	sum := sha256.Sum256(mustJSON([]string{env.Method, string(env.ID), string(env.Params)}))
	return hex.EncodeToString(sum[:])
}

func (c *ResponseClient) captureQuestionLocked(env envelope, p toolRequestUserInputParams) {
	if c.state.pending == nil || len(p.Questions) != 1 || p.Questions[0].IsSecret || c.questionID == "" {
		return
	}
	c.questionSupport = true
	q := p.Questions[0]
	detail := &bridge.AgentPendingRequest{ID: c.state.pending.ID, Revision: 1, Digest: requestDigest(env), Type: bridge.PendingRequestInput,
		SessionID: c.sessionID, TaskID: c.activeTaskID, PromptID: c.activePromptID, TurnID: c.turnID,
		Question: q.Text, FreeTextSupported: q.IsOther || len(q.Options) == 0, CreatedAt: time.Now().UTC()}
	descriptions := make([]string, 0, len(q.Options))
	for _, option := range q.Options {
		detail.Choices = append(detail.Choices, option.Label)
		descriptions = append(descriptions, option.Description)
	}
	detail.Justification = bridge.AgentQuestionContext(q.Header, descriptions)
	c.pendingDetail = detail
}

func (c *ResponseClient) captureApprovalLocked(env envelope, p commandApprovalParams) {
	if c.state.pending == nil {
		return
	}
	detail := &bridge.AgentPendingRequest{ID: c.state.pending.ID, Revision: 1, Digest: requestDigest(env), Type: bridge.PendingRequestApproval,
		SessionID: c.sessionID, TaskID: c.activeTaskID, PromptID: c.activePromptID, TurnID: p.TurnID,
		Command: p.Command, WorkingDirectory: p.Cwd, CreatedAt: time.Now().UTC()}
	detail.Justification = p.Reason
	c.rejectDecision = "cancel"
	for _, raw := range p.AvailableDecisions {
		if string(raw) == `"decline"` {
			c.rejectDecision = "decline"
		}
	}
	scope, _ := json.Marshal(map[string]json.RawMessage{"networkApprovalContext": p.Network, "additionalPermissions": p.Permissions,
		"commandActions": p.CommandActions, "proposedExecpolicyAmendment": p.ProposedAmendment})
	if len(scope) <= 16384 {
		detail.PermissionScope = string(scope)
	}
	if c.approval && len(scope) <= 16384 {
		detail.AvailableDecisions = []string{"approve_once", "reject"}
	}
	c.pendingDetail = detail
}

// GetPendingRequest returns exact live details without persisting a raw
// command. The adapter revalidates this digest before a decision is sent.
func (c *ResponseClient) GetPendingRequest() *bridge.AgentPendingRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.submitted || c.state.pending == nil || c.pendingDetail == nil || c.state.pending.ID != c.pendingDetail.ID {
		return nil
	}
	copy := *c.pendingDetail
	copy.Choices = append([]string(nil), copy.Choices...)
	copy.AvailableDecisions = append([]string(nil), copy.AvailableDecisions...)
	return &copy
}

func (c *ResponseClient) DecideExact(ctx context.Context, requestID string, revision uint64, digest, decision string) error {
	c.mu.Lock()
	detail := c.pendingDetail
	rejectDecision := c.rejectDecision
	valid := detail != nil && detail.Type == bridge.PendingRequestApproval && detail.ID == requestID && detail.Revision == revision && detail.Digest == digest
	c.mu.Unlock()
	if !valid {
		return bridge.ErrStaleAgentRequest
	}
	switch decision {
	case "approve_once":
		decision = "accept"
	case "reject":
		decision = rejectDecision
		if decision == "" {
			decision = "cancel"
		}
	default:
		return bridge.ErrInvalidResponse
	}
	return c.Decide(ctx, requestID, decision)
}

func (c *ResponseClient) AnswerExact(ctx context.Context, requestID string, revision uint64, digest string, answers []string) error {
	c.mu.Lock()
	detail := c.pendingDetail
	valid := detail != nil && detail.Type == bridge.PendingRequestInput && detail.ID == requestID && detail.Revision == revision && detail.Digest == digest &&
		len(answers) == 1 && (!detail.MultipleChoice)
	if !valid {
		c.mu.Unlock()
		return bridge.ErrStaleAgentRequest
	}
	err := c.respondLocked(ctx, requestID, answers[0])
	c.mu.Unlock()
	return err
}
