package codexapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
)

// Separate from pendingDetail: no local authority or nonce reaches GetPendingRequest.
type localFrame struct {
	deferredReview
	nonce string
	owner *ownerTurn
}

func validLocalEnvelope(raw []byte) bool {
	var fields map[string]json.RawMessage
	if !utf8.Valid(raw) || json.Unmarshal(raw, &fields) != nil {
		return false
	}
	for key := range fields {
		switch key {
		case "id", "method", "params":
		case "jsonrpc":
			if string(fields[key]) != `"2.0"` {
				return false
			}
		default:
			return false
		}
	}
	return fields["id"] != nil && fields["method"] != nil && fields["params"] != nil
}

func (c *ResponseClient) captureLocalReviewLocked(env envelope, p commandApprovalParams) {
	c.localReview = nil
	if c.peer.live == nil || c.approvalReason != "experimental_disabled" || env.Method != methodItemCommandExecApproval ||
		c.remoteSubmitted || c.pendingDetail == nil || c.state.pending == nil || c.exactApproval || c.approval {
		return
	}
	// Use the same bounded frame and acknowledgement correlation as remote review.
	c.deferReviewLocked(env, p)
	if c.deferred != nil {
		c.localReview = &localFrame{*c.deferred, uuid.NewString(), c.acknowledged}
		c.deferred = nil
	}
}

func (c *ResponseClient) LocalReview(id string) (bridge.LocalReview, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.localReviewLocked(id)
}

func (c *ResponseClient) localReviewLocked(id string) (bridge.LocalReview, error) {
	var empty bridge.LocalReview
	t := c.acknowledged
	if id == "" || id != c.sessionID || !c.liveOwnerLocked(t) || c.interruptInFlight || c.submitted || c.remoteSubmitted ||
		!hasFlag(c.state.status.ActiveFlags, activeFlagWaitingOnApproval) || os.Getenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS") == "1" ||
		!safeReviewString(id) || !safeReviewString(t.turn) || !safeReviewString(t.task) || !safeReviewString(t.prompt) {
		return empty, bridge.ErrStaleAgentRequest
	}
	// Cancellation is scoped to the verified turn, never an answer to an unknown tool.
	cancel := bridge.LocalReview{SessionID: id, TurnID: t.turn, TaskID: t.task, PromptID: t.prompt}
	r, d := c.localReview, c.pendingDetail
	if r == nil || d == nil || c.state.pending == nil || c.approval || c.exactApproval || r.expected != *t || (r.owner != nil && r.owner != t) ||
		string(c.requestID) != string(r.frame.ID) || d.ID != c.state.pending.ID || d.Revision != 1 || d.Digest != requestDigest(r.frame) ||
		d.SessionID != id || d.TurnID != t.turn || d.ReasonCode != "experimental_disabled" || len(d.AvailableDecisions) != 0 {
		return cancel, nil
	}
	r.owner = t
	var p commandApprovalParams
	if json.Unmarshal(r.frame.Params, &p) != nil || len(p.StartedAtMs) == 0 || !nullOrAbsent(p.Network) ||
		validateExactReview(r.frame, p, t) != "" || !safeLocalParameters(r.frame.Params) || !safeReviewString(p.Command) ||
		!safeReviewString(p.Cwd) || !safeReviewString(p.Reason) || !safeReviewString(p.ItemID) || !safeReviewString(p.ThreadID) ||
		d.Command != p.Command || d.WorkingDirectory != p.Cwd || d.Justification != p.Reason || d.PermissionScope != approvalScope(p) {
		return cancel, nil
	}
	rpc := string(r.frame.ID)
	if _, answered := c.answered[c.conn][rpc]; answered {
		return empty, bridge.ErrStaleAgentRequest
	}
	if n, err := strconv.ParseUint(rpc, 10, 64); err != nil || strconv.FormatUint(n, 10) != rpc {
		return cancel, nil
	}
	pending := approvalPending(r.frame, p)
	if pending == nil || pending.ID != d.ID {
		return cancel, nil
	}
	review := cancel
	review.RequestID, review.Revision = d.ID, d.Revision
	review.Parameters = string(r.frame.Params)
	review.ProviderRequestID = rpc
	review.Reject = c.rejectDecision
	sum := sha256.Sum256(mustJSON([]any{"console-v1", r.nonce, d.Digest, review}))
	review.Digest = hex.EncodeToString(sum[:])
	return review, nil
}

func safeReviewString(s string) bool {
	return exactDisplayText(s) && !strings.Contains(strings.ToLower(s), "redacted")
}

func (c *ResponseClient) ResolveLocal(ctx context.Context, review bridge.LocalReview, choice string) error {
	if choice == "cancel_turn" && review.Parameters == "" {
		return c.interrupt(ctx, review.TurnID, &review)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := c.localReviewLocked(review.SessionID)
	if err != nil || current != review || review.Parameters == "" {
		return bridge.ErrStaleAgentRequest
	}
	switch choice {
	case "approve_once":
		choice = "accept"
	case "reject":
		if review.Reject != "cancel" && review.Reject != "decline" {
			return bridge.ErrInvalidResponse
		}
		choice = review.Reject
	default:
		return bridge.ErrInvalidResponse
	}
	c.localReceipt = &current
	return c.sendDecisionLocked(ctx, choice)
}

// Never attribute a late resolution to a replacement request or owner.
func (c *ResponseClient) localReceiptCurrentLocked() bool {
	r := c.localReceipt
	if r == nil {
		return true
	}
	return c.localReview != nil && c.liveOwnerLocked(c.localReview.owner) && c.pendingDetail.ID == r.RequestID &&
		c.turnID == r.TurnID && string(c.requestID) == r.ProviderRequestID && c.sessionID == r.SessionID
}

func safeLocalParameters(raw []byte) bool {
	if !exactScopeStrings(string(raw)) {
		return false
	}
	var decoded any
	if json.Unmarshal(raw, &decoded) != nil {
		return false
	}
	return !strings.Contains(strings.ToLower(string(mustJSON(decoded))), "redacted")
}
