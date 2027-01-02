package codexapp

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
)

// Only the native TUI side of the owner relay records these requests.
// Absence of an MCP prompt is never positive proof of manual origin.
type manualState struct {
	generation, rpc, turn, approvedFrame string
	turnGeneration                       uint64
}

func (c *ResponseClient) manualStartLocked(e envelope) {
	c.manual = manualState{}
	var params struct {
		Thread string `json:"threadId"`
	}
	if c.peer.live == nil || !c.peer.live() || c.promptInFlight || c.turnID != "" || c.state.threadID == "" ||
		len(e.ID) == 0 || len(e.ID) > 256 || nullOrAbsent(e.ID) || strings.HasPrefix(string(e.ID), `"bridgectl-`) ||
		!bridge.ValidReviewJSON(e.Params) || json.Unmarshal(e.Params, &params) != nil || params.Thread != c.state.threadID {
		return
	}
	c.manual = manualState{generation: uuid.NewString(), rpc: string(e.ID), turnGeneration: c.turnGeneration}
}

func (c *ResponseClient) manualResultLocked(e envelope) {
	if c.manual.rpc == "" || string(e.ID) != c.manual.rpc {
		return
	}
	var result struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if e.Error != nil || !bridge.ValidReviewJSON(e.Result) || json.Unmarshal(e.Result, &result) != nil || result.Turn.ID == "" ||
		c.turnGeneration != c.manual.turnGeneration || (c.turnID != "" && c.turnID != result.Turn.ID) {
		c.manual = manualState{}
		return
	}
	c.manual.rpc = ""
	c.manual.turn = result.Turn.ID
}

func (c *ResponseClient) observeManualFrameLocked(e envelope, p commandApprovalParams) {
	c.manual.approvedFrame = ""
	// A callback may precede the native turn/start reply. Keep only its
	// validated digest. ManualOrigin still requires a confirmed matching
	// turn, generation and current pending digest before exposing evidence.
	if (c.manual.rpc == "" && c.manual.turn != p.TurnID) || c.manual.turnGeneration != c.turnGeneration ||
		c.approvalReason != "executor_turn_unverified" || len(p.StartedAtMs) == 0 || !nullOrAbsent(p.Network) || !nullOrAbsent(p.Permissions) {
		return
	}
	// Reuse only the metadata validator. Never populate acknowledged, binding,
	// exactApproval, or the task and prompt IDs from a TUI response.
	if validateExactReview(e, p, &ownerTurn{thread: c.state.threadID, turn: p.TurnID}) == "" {
		c.manual.approvedFrame = requestDigest(e)
	}
}

func (c *ResponseClient) ManualOrigin(sessionID, id, digest string) *bridge.ManualOrigin {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.manual
	if !verifiedReviewOnly() || sessionID == "" || c.sessionID != sessionID || m.generation == "" || m.rpc != "" || c.closed || c.conn == nil ||
		c.journalFailed || c.peer.live == nil || !c.peer.live() || c.acknowledged != nil || c.promptInFlight || c.interruptInFlight ||
		c.activeTaskID != "" || c.activePromptID != "" || c.pendingPromptID != "" || c.pendingTaskID != "" {
		return nil
	}
	origin := &bridge.ManualOrigin{Version: 1, Verified: true, Provider: "codex", SessionGeneration: m.generation, ExpiresAt: time.Now().UTC().Add(30 * time.Second)}
	if id == "" {
		if digest != "" || c.state.status.Type != threadStatusIdle || c.turnID != "" || c.state.pending != nil || c.pendingDetail != nil || m.turn == "" || c.lastCompletedTurnID != m.turn || m.turnGeneration+1 != c.turnGeneration {
			return nil
		}
		return origin
	}
	d := c.pendingDetail
	if c.submitted || m.turn == "" || m.turn != c.turnID || m.turnGeneration != c.turnGeneration || c.state.status.Type != threadStatusActive ||
		!hasFlag(c.state.status.ActiveFlags, activeFlagWaitingOnApproval) || c.state.pending == nil || c.state.pending.ID != id ||
		d == nil || d.Type != bridge.PendingRequestApproval || d.ID != id || d.TurnID != m.turn || d.Digest != digest || digest == "" || digest != m.approvedFrame ||
		d.ReasonCode != "executor_turn_unverified" || d.PromptID != "" || d.TaskID != "" || d.SessionID != sessionID || d.Revision != 1 {
		return nil
	}
	origin.TurnID, origin.RequestID, origin.Revision, origin.Digest = m.turn, id, strconv.FormatUint(d.Revision, 10), digest
	return origin
}
