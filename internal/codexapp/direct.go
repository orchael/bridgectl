package codexapp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/orchael/bridgectl/internal/bridge"
)

// Direct owns one app-server thread without a terminal client. This is the
// structured execution mode; the interactive relay remains a separate path.
func Direct(ctx context.Context, endpoint, sessionID, repoPath string, sink func(bridge.AgentEvent) error) (*ResponseClient, error) {
	return direct(ctx, endpoint, sessionID, repoPath, sink, false)
}

func direct(ctx context.Context, endpoint, sessionID, repoPath string, sink func(bridge.AgentEvent) error, verifyConsole bool) (*ResponseClient, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, peer, err := dialOwner(dialCtx, endpoint, verifyConsole)
	cancel()
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(relayReadLimit)
	if err := sendInitialize(ctx, conn); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	startID := json.RawMessage(`"bridgectl-thread-start"`)
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(envelope{JSONRPC: "2.0", ID: startID, Method: "thread/start", Params: mustJSON(map[string]any{"cwd": repoPath, "ephemeral": false})})); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	var started threadStartedParams
	startCtx, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	for {
		_, data, err := conn.Read(startCtx)
		if err != nil {
			_ = conn.CloseNow()
			return nil, fmt.Errorf("codex direct thread/start: %w", err)
		}
		var response envelope
		if json.Unmarshal(data, &response) != nil || string(response.ID) != string(startID) {
			continue
		}
		if response.Error != nil || json.Unmarshal(response.Result, &started) != nil || started.Thread.ID == "" || started.Thread.Ephemeral {
			_ = conn.CloseNow()
			return nil, bridge.ErrRemoteResponseUnsupported
		}
		break
	}
	updates := make(chan bridge.Interaction, 64)
	client := &ResponseClient{receipts: make(map[receiptKey]directReceipt), conn: conn, peer: peer, sessionID: sessionID, state: observerState{threadID: started.Thread.ID, status: started.Thread.Status}, Updates: updates, everConnected: true, eventSink: sink}
	client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "session.started"})
	if started.Thread.Status.Type == threadStatusIdle {
		updates <- statusToInteraction(&client.state, started.Thread.Status)
	}
	go client.directRead(ctx, updates)
	return client, nil
}

func (c *ResponseClient) directRead(ctx context.Context, updates chan bridge.Interaction) {
	defer close(updates)
	defer func() {
		c.mu.Lock()
		c.emitEventLocked(bridge.AgentEvent{Source: "bridgectl", Type: "session.disconnected"})
		c.closed, c.conn, c.turnID = true, nil, ""
		c.binding, c.acknowledged = nil, nil
		c.deferred = nil
		c.localReview = nil
		c.receipts = nil
		c.peer = peerProof{}
		c.pendingDetail, c.state.pending = nil, nil
		c.state.status = threadStatusPayload{Type: threadStatusNotLoaded}
		c.abandonRPCsLocked()
		c.publishInteractionLocked(updates, bridge.Interaction{State: bridge.InteractionUnknown, Evidence: bridge.InteractionEvidence{Source: evidenceSource, Capability: Capabilities}})
		c.mu.Unlock()
	}()
	for {
		_, data, err := c.conn.Read(ctx)
		if err != nil {
			return
		}
		var env envelope
		if json.Unmarshal(data, &env) != nil {
			c.mu.Lock()
			c.localReview = nil
			c.mu.Unlock()
			continue
		}
		c.mu.Lock()
		if env.Method == "" && strings.HasPrefix(string(env.ID), `"bridgectl-`) {
			c.directRPCResultLocked(env, updates)
			c.mu.Unlock()
			continue
		}
		if c.foreignRequestLocked(env) || c.replayedRequestLocked(env) {
			c.mu.Unlock()
			continue
		}
		turnChanged := c.observeActivityLocked(env)
		interaction, emit := handleMessage(&c.state, env, slog.Default())
		if !emit && turnChanged && c.state.status.Type != "" {
			interaction, emit = statusToInteraction(&c.state, c.state.status), true
		}
		if env.Method == "serverRequest/resolved" && !bridge.ValidReviewJSON(data) {
			c.localReview = nil
			c.mu.Unlock()
			continue
		}
		if c.directPendingLocked(env) {
			interaction, emit = statusToInteraction(&c.state, c.state.status), true
		}
		if env.Method == methodItemCommandExecApproval && (len(data) > maxReviewParams+2048 || !bridge.ValidReviewJSON(data) || !validLocalEnvelope(data)) {
			c.localReview = nil
		}
		if emit {
			switch interaction.State {
			case bridge.InteractionIdle:
				c.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "session.ready"})
			case bridge.InteractionWaitingForInput:
				if interaction.Pending != nil {
					c.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "question.requested", TurnID: c.turnID, RequestID: interaction.Pending.ID})
				}
			case bridge.InteractionWaitingForApproval:
				if interaction.Pending != nil {
					c.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "approval.requested", TurnID: c.turnID, RequestID: interaction.Pending.ID})
				}
			}
			c.publishInteractionLocked(updates, interaction)
		}
		c.mu.Unlock()
	}
}

func (c *ResponseClient) directRPCResultLocked(env envelope, updates chan bridge.Interaction) {
	pending, ok := c.instructionResults[string(env.ID)]
	if !ok {
		return
	}
	delete(c.instructionResults, string(env.ID))
	outcome := rpcOutcome{}
	if env.Error != nil {
		outcome.err = bridge.ErrPendingRequestMismatch
	} else if pending.method == "turn/start" {
		var response struct {
			Turn struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if json.Unmarshal(env.Result, &response) != nil || response.Turn.ID == "" {
			outcome.err = bridge.ErrProviderDeliveryUnknown
		} else {
			outcome.turnID = response.Turn.ID
			c.recordTurnLocked(pending, outcome.turnID)
			if pending.generation == c.turnGeneration && c.lastCompletedTurnID != outcome.turnID {
				changed := c.turnID != outcome.turnID
				c.turnID = outcome.turnID
				if changed && c.state.status.Type != "" {
					c.publishInteractionLocked(updates, statusToInteraction(&c.state, c.state.status))
				}
			}
			if c.activePromptID == "" {
				c.activeTaskID, c.activePromptID = c.pendingTaskID, c.pendingPromptID
			}
		}
	} else if pending.method == "turn/interrupt" {
		var response map[string]json.RawMessage
		if json.Unmarshal(env.Result, &response) != nil || response == nil {
			outcome.err = bridge.ErrProviderDeliveryUnknown
		}
	}
	if outcome.err != nil {
		if pending.method == "turn/start" {
			if outcome.err != bridge.ErrProviderDeliveryUnknown {
				c.promptInFlight = false
				c.promptRequestID = ""
				c.pendingTaskID, c.pendingPromptID = "", ""
			}
		}
		if pending.method == "turn/interrupt" {
			c.interruptInFlight = false
			c.interruptRequestID = ""
		}
	}
	if pending.method == "turn/start" && pending.ch == nil && pending.promptID != "" {
		if outcome.err == nil {
			c.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "prompt.acknowledged", TaskID: pending.taskID, PromptID: pending.promptID, TurnID: outcome.turnID})
		} else if env.Error != nil {
			c.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "prompt.failed", TaskID: pending.taskID, PromptID: pending.promptID, Payload: map[string]string{"code": "provider_rejected"}})
		}
	}
	select {
	case pending.ch <- outcome:
	default:
	}
}

// Filter before both the interaction observer and pending-request mutation.
// Only an unambiguous, explicit foreign thread can be ignored safely.
func (c *ResponseClient) foreignRequestLocked(env envelope) bool {
	if env.Method == "" || len(env.ID) == 0 {
		return false
	}
	var identity struct {
		ThreadID string `json:"threadId"`
	}
	return json.Unmarshal(env.Params, &identity) == nil && identity.ThreadID != "" && identity.ThreadID != c.state.threadID && bridge.ValidReviewJSON(env.Params)
}

func (c *ResponseClient) directPendingLocked(env envelope) bool {
	if c.foreignRequestLocked(env) {
		return false
	}
	if len(env.ID) > 0 && env.Method != "" {
		// New requests never inherit an earlier submission, even for a tool
		// without a response adapter. Outstanding receipts are independent.
		if _, answered := c.answered[c.conn][string(env.ID)]; answered {
			c.localReview = nil
			return false
		}
		c.clearDirectRequestLocked()
	}
	if env.Method == methodItemToolRequestUserInput {
		var p toolRequestUserInputParams
		if json.Unmarshal(env.Params, &p) == nil && p.ThreadID == c.state.threadID && len(p.Questions) == 1 && p.Questions[0].ID != "" && !p.Questions[0].IsSecret && len(env.ID) > 0 {
			c.requestID = append(json.RawMessage(nil), env.ID...)
			c.questionID, c.approval, c.submitted = p.Questions[0].ID, false, false
			c.exactApproval = false
			c.captureQuestionLocked(env, p)
		}
	}
	if env.Method == methodItemCommandExecApproval || env.Method == methodItemFileChangeApproval || env.Method == methodItemPermissionsApproval {
		var p commandApprovalParams
		if json.Unmarshal(env.Params, &p) == nil && p.ThreadID == c.state.threadID {
			c.requestID = append(json.RawMessage(nil), env.ID...)
			c.questionID, c.submitted = "", false
			c.approval = approvalSupported(env, p)
			c.approvalReason = c.reviewReasonLocked(env, p)
			c.exactApproval = c.approvalReason == ""
			c.captureApprovalLocked(env, p)
			c.captureLocalReviewLocked(env, p)
		}
	}
	return c.retirePendingLocked(env)
}

// Ignore a replay before it can overwrite the observer's newer pending ID.
func (c *ResponseClient) replayedRequestLocked(env envelope) bool {
	if env.Method == "" || len(env.ID) == 0 {
		return false
	}
	_, seen := c.answered[c.conn][string(env.ID)]
	return seen
}

// The provider can resolve A after B has already been exposed. A's receipt
// survives replacement, but only the current callback may clear the projection.
// A failed tool is an outcome, never an approval or resolution.
func (c *ResponseClient) retirePendingLocked(env envelope) bool {
	switch env.Method {
	case "serverRequest/resolved":
		var p struct {
			ThreadID  string          `json:"threadId"`
			RequestID json.RawMessage `json:"requestId"`
		}
		if len(env.ID) != 0 || !bridge.ValidReviewJSON(env.Params) || json.Unmarshal(env.Params, &p) != nil || p.ThreadID == "" || p.ThreadID != c.state.threadID || nullOrAbsent(p.RequestID) {
			return false
		}
		c.resolveReceiptLocked(string(p.RequestID))
		if string(p.RequestID) != string(c.requestID) {
			return false
		}
	case "turn/completed":
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"turn"`
		}
		if c.pendingDetail == nil || !bridge.ValidReviewJSON(env.Params) || json.Unmarshal(env.Params, &p) != nil || p.ThreadID != c.state.threadID || p.Turn.ID == "" || p.Turn.ID != c.pendingDetail.TurnID || (p.Turn.Status != "completed" && p.Turn.Status != "interrupted" && p.Turn.Status != "failed") {
			return false
		}
	default:
		return false
	}
	matched := c.state.pending != nil && c.pendingDetail != nil && c.state.pending.ID == c.pendingDetail.ID
	if matched {
		c.state.pending = nil
	}
	c.clearDirectRequestLocked()
	return matched
}

func (c *ResponseClient) clearDirectRequestLocked() {
	c.localReview, c.binding, c.deferred = nil, nil, nil
	c.questionID, c.pendingDetail, c.approval, c.exactApproval, c.remoteSubmitted, c.remoteDecision, c.rejectDecision, c.requestID, c.submitted = "", nil, false, false, false, "", "", nil, false
}

// The answer history bounds this table to remoteAnswerCap per connection.
// Retain only correlation metadata, never a command or permission profile.
type receiptKey struct {
	owner *websocket.Conn
	rpc   string
}
type directReceipt struct {
	thread, session, kind string
	local                 bool
	event                 bridge.AgentEvent
}

func (c *ResponseClient) rememberReceiptLocked(kind string, local bool) {
	if c.receipts == nil || c.pendingDetail == nil {
		return
	}
	event := bridge.AgentEvent{Source: "provider", Type: "response.acknowledged", TurnID: c.turnID, TaskID: c.activeTaskID, PromptID: c.activePromptID, RequestID: c.pendingDetail.ID}
	c.receipts[receiptKey{c.conn, string(c.requestID)}] = directReceipt{c.state.threadID, c.sessionID, kind, local, event}
}

func (c *ResponseClient) resolveReceiptLocked(rpc string) {
	key := receiptKey{c.conn, rpc}
	r, ok := c.receipts[key]
	if !ok || c.closed || c.conn == nil || r.thread != c.state.threadID || r.session != c.sessionID || (r.local && (c.peer.live == nil || !c.peer.live())) {
		return
	}
	delete(c.receipts, key)
	c.emitEventLocked(r.event)
	r.event.Type = r.kind
	c.emitEventLocked(r.event)
}

// DirectStart waits for the app-server socket and then establishes the owner.
func DirectStart(ctx context.Context, endpoint, sessionID, repoPath string, sink func(bridge.AgentEvent) error, verifyConsole bool) (*ResponseClient, error) {
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	for {
		client, err := direct(ctx, endpoint, sessionID, repoPath, sink, verifyConsole)
		if err == nil {
			return client, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, err
		case <-time.After(150 * time.Millisecond):
		}
	}
}
