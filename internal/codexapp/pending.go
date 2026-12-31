package codexapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	c.binding = nil
	c.deferred = nil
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
	detail.ReasonCode = c.approvalReason
	// The v0.174 command-approval response contract permits decline even when
	// the request omits the older availableDecisions extension.
	c.rejectDecision = "decline"
	hasDecline, hasCancel := false, false
	for _, raw := range p.AvailableDecisions {
		if string(raw) == `"cancel"` {
			hasCancel = true
		}
		if string(raw) == `"decline"` {
			hasDecline = true
		}
	}
	if !hasDecline && hasCancel {
		c.rejectDecision = "cancel"
	}
	scope := approvalScope(p)
	if len(scope) <= maxReviewScope {
		detail.PermissionScope = scope
	}
	if c.exactApproval && !nullOrAbsent(p.EnvironmentID) {
		c.bindLocalLocked(detail, p)
	}
	if c.exactApproval && len(scope) <= maxReviewScope {
		detail.AvailableDecisions = []string{"approve_once", "reject"}
	}
	c.pendingDetail = detail
}

// GetPendingRequest returns exact live details without persisting a raw
// command. The adapter revalidates this digest before a decision is sent.
func (c *ResponseClient) GetPendingRequest() *bridge.AgentPendingRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.submitted || c.state.pending == nil || c.pendingDetail == nil || c.state.pending.ID != c.pendingDetail.ID || !c.bindingCurrentLocked() {
		return nil
	}
	c.refreshReviewLocked()
	copy := *c.pendingDetail
	copy.Choices = append([]string(nil), copy.Choices...)
	copy.AvailableDecisions = append([]string(nil), copy.AvailableDecisions...)
	return &copy
}

func (c *ResponseClient) DecideExact(ctx context.Context, requestID string, revision uint64, digest, decision string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	detail := c.pendingDetail
	rejectDecision := c.rejectDecision
	valid := c.exactApproval && detail != nil && detail.Type == bridge.PendingRequestApproval && detail.ID == requestID && detail.Revision == revision && detail.Digest == digest
	if !valid || !c.bindingCurrentLocked() {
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
	return c.decideLocked(ctx, requestID, decision, true)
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
