package codexapp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"slices"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/orchael/bridgectl/internal/bridge"
)

// The desktop opt-in is stricter than the legacy DEV switch: every
// command must have a live verified executor, even below the summary cap.
// An explicit setting (including 0 or a typo) supersedes the DEV switch.
const verifiedReviewEnv = "BRIDGECTL_VERIFIED_CODEX_APPROVALS"

func verifiedReviewOnly() bool {
	return os.Getenv(verifiedReviewEnv) == "1"
}

// RemoteReviewEnabled selects the peer verification path. It never grants a
// decision. Read this only from the daemon, never from project or child env.
func RemoteReviewEnabled() bool {
	if v, set := os.LookupEnv(verifiedReviewEnv); set {
		return v == "1"
	}
	return os.Getenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS") == "1"
}

// Only the native Unix dial path can supply a production liveness check.
type peerProof struct {
	live   func() bool
	reason string
}

type ownerTurn struct {
	owner                               *websocket.Conn
	session, thread, turn, task, prompt string
	generation                          uint64
}

type reviewBinding struct {
	turn                                                 *ownerTurn
	rpc, id, digest, scope, command, cwd, reason, reject string
}

// A status notification or a write receipt cannot establish this binding.
func (c *ResponseClient) recordTurnLocked(p rpcResult, turn string) {
	if c.peer.live == nil || p.method != "turn/start" || p.owner == nil || p.owner != c.conn || p.threadID == "" || p.threadID != c.state.threadID ||
		p.generation != c.turnGeneration || p.taskID == "" || p.promptID == "" || c.sessionID == "" || turn == "" || slices.Contains(c.completedTurns, turn) ||
		(c.turnID != "" && c.turnID != turn) {
		return
	}
	c.acknowledged = &ownerTurn{c.conn, c.sessionID, p.threadID, turn, p.taskID, p.promptID, c.turnGeneration}
}

func (c *ResponseClient) currentOwnerLocked(t *ownerTurn) bool {
	return RemoteReviewEnabled() && c.liveOwnerLocked(t)
}
func (c *ResponseClient) liveOwnerLocked(t *ownerTurn) bool {
	return t != nil && t == c.acknowledged && !c.closed && !c.journalFailed && c.conn != nil && c.conn == t.owner &&
		c.sessionID == t.session && c.state.threadID == t.thread && c.turnID == t.turn && c.turnGeneration == t.generation &&
		c.activeTaskID == t.task && c.activePromptID == t.prompt && c.state.status.Type == threadStatusActive &&
		c.peer.live != nil && c.peer.live()
}

func (c *ResponseClient) reviewReasonLocked(env envelope, p commandApprovalParams) string {
	c.binding = nil
	c.deferred = nil
	reason := exactApprovalReason(env, p)
	if nullOrAbsent(p.EnvironmentID) {
		if reason == "" && (verifiedReviewOnly() || len(approvalSummary(p)) > summaryCap || c.peer.live != nil) {
			return "environment_missing"
		}
		return reason
	}
	if reason != "environment_id_present" {
		return reason
	}
	// The pinned release reserves this value for LocalProcess. Do not normalize,
	// echo provider IDs, or infer an executor from cwd or sticky thread settings.
	if string(p.EnvironmentID) != `"local"` {
		return "environment_not_local"
	}
	if !RemoteReviewEnabled() {
		return "experimental_disabled"
	}
	if c.peer.live == nil {
		if c.peer.reason != "" {
			return c.peer.reason
		}
		return "executor_identity_unavailable"
	}
	if !c.currentOwnerLocked(c.acknowledged) || p.ThreadID != c.state.threadID || p.TurnID != c.turnID {
		c.deferReviewLocked(env, p)
		return "executor_turn_unverified"
	}
	if len(p.StartedAtMs) == 0 || !nullOrAbsent(p.Network) || !nullOrAbsent(p.Permissions) {
		return "unknown_scope"
	}
	return exactReviewReason(env, p, c.acknowledged)
}

func (c *ResponseClient) bindLocalLocked(d *bridge.AgentPendingRequest, p commandApprovalParams) {
	scope := localScope(p)
	// A fresh nonce prevents an identical provider frame reissued after
	// reconnect or replacement from reusing an earlier human decision.
	sum := sha256.Sum256(mustJSON([]string{"codex-local-v1", uuid.NewString(), d.Digest, d.ID, d.SessionID, d.TaskID, d.PromptID, d.TurnID, scope}))
	d.Digest = hex.EncodeToString(sum[:])
	d.PermissionScope = scope
	c.binding = &reviewBinding{c.acknowledged, string(c.requestID), d.ID, d.Digest, scope, d.Command, d.WorkingDirectory, d.Justification, c.rejectDecision}
}

func localScope(p commandApprovalParams) string {
	var s map[string]json.RawMessage
	if json.Unmarshal([]byte(approvalScope(p)), &s) != nil || s == nil {
		return ""
	}
	s["executionEnvironment"] = mustJSON("verified local Codex 0.174.0")
	return string(mustJSON(s))
}

func (c *ResponseClient) bindingCurrentLocked() bool {
	b, d := c.binding, c.pendingDetail
	if b == nil {
		return true
	}
	return hasFlag(c.state.status.ActiveFlags, activeFlagWaitingOnApproval) && c.currentOwnerLocked(b.turn) && d != nil && d.SessionID == c.sessionID && d.TurnID == c.turnID && d.TaskID == c.activeTaskID && d.PromptID == c.activePromptID &&
		d.ID == b.id && d.Revision == 1 && d.Digest == b.digest && d.PermissionScope == b.scope && d.Command == b.command && d.WorkingDirectory == b.cwd &&
		d.Justification == b.reason && c.rejectDecision == b.reject && string(c.requestID) == b.rpc && d.ReasonCode == "" && c.exactApproval
}

// Keep at most one validated, size-bounded command frame in memory while
// awaiting the corresponding turn/start result. Never dispatch on refresh.
type deferredReview struct {
	frame    envelope
	expected ownerTurn
}

func (c *ResponseClient) deferReviewLocked(env envelope, p commandApprovalParams) {
	if c.conn == nil || c.closed || c.submitted || c.state.pending == nil || p.ThreadID != c.state.threadID || len(env.ID) > 256 || len(env.Params) > maxReviewParams {
		return
	}
	var expected ownerTurn
	if c.acknowledged != nil {
		expected = *c.acknowledged
	} else {
		for _, r := range c.instructionResults {
			if r.method != "turn/start" || r.owner != c.conn || r.threadID != p.ThreadID || r.generation != c.turnGeneration || r.taskID == "" || r.promptID == "" {
				continue
			}
			if expected.owner != nil {
				return
			}
			expected = ownerTurn{c.conn, c.sessionID, p.ThreadID, p.TurnID, r.taskID, r.promptID, c.turnGeneration}
		}
	}
	if expected.owner == nil || expected.turn != p.TurnID {
		return
	}
	// Don't retain an unbounded envelope result, error or backing buffer.
	c.deferred = &deferredReview{envelope{Method: env.Method, ID: slices.Clone(env.ID), Params: slices.Clone(env.Params)}, expected}
}

func (c *ResponseClient) refreshReviewLocked() {
	r, d := c.deferred, c.pendingDetail
	if r == nil || d == nil || c.state.pending == nil || c.submitted || c.closed || c.acknowledged == nil ||
		*c.acknowledged != r.expected || !c.currentOwnerLocked(c.acknowledged) || !hasFlag(c.state.status.ActiveFlags, activeFlagWaitingOnApproval) ||
		d.ReasonCode != "executor_turn_unverified" || d.Digest != requestDigest(r.frame) || string(c.requestID) != string(r.frame.ID) {
		return
	}
	var p commandApprovalParams
	if json.Unmarshal(r.frame.Params, &p) != nil {
		return
	}
	pending := approvalPending(r.frame, p)
	if pending == nil || pending.ID != d.ID || pending.ID != c.state.pending.ID || d.Command != p.Command || d.WorkingDirectory != p.Cwd || d.Justification != p.Reason || d.PermissionScope != approvalScope(p) {
		return
	}
	c.approvalReason = c.reviewReasonLocked(r.frame, p)
	c.exactApproval = c.approvalReason == ""
	c.captureApprovalLocked(r.frame, p)
}
