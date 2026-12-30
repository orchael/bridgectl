package codexapp

import (
	"context"
	"encoding/json"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/telemetry"
)

type codexResultItem struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Phase string `json:"phase"`
	Text  string `json:"text"`
}

// observeActivityLocked emits allowlisted lifecycle labels and a bounded,
// redacted final answer only after the provider reports a completed turn.
// It never forwards reasoning, command arguments, or tool output.
func (c *ResponseClient) observeActivityLocked(env envelope) bool {
	var p struct {
		ThreadID string `json:"threadId"`
		TurnID   string `json:"turnId"`
		Turn     struct {
			ID     string            `json:"id"`
			Status string            `json:"status"`
			Items  []codexResultItem `json:"items"`
		} `json:"turn"`
		Item struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Phase    string `json:"phase"`
			Text     string `json:"text"`
			Status   string `json:"status"`
			ExitCode *int   `json:"exitCode"`
		} `json:"item"`
		Delta string `json:"delta"`
	}
	if json.Unmarshal(env.Params, &p) != nil || c.state.threadID == "" || p.ThreadID != c.state.threadID {
		return false
	}
	previousTurn := c.turnID
	label, kind := "", "status"
	switch env.Method {
	case "turn/started":
		if p.Turn.ID != "" && slices.Contains(c.completedTurns, p.Turn.ID) {
			return false
		}
		if c.acknowledged != nil && c.acknowledged.turn != p.Turn.ID {
			c.acknowledged = nil
			c.deferred = nil
		}
		c.turnID = p.Turn.ID
		if c.acknowledged != nil {
			c.activeTaskID, c.activePromptID = c.acknowledged.task, c.acknowledged.prompt
		} else {
			c.activeTaskID, c.activePromptID = c.pendingTaskID, c.pendingPromptID
		}
		c.pendingTaskID, c.pendingPromptID = "", ""
		c.promptInFlight = false
		c.promptRequestID = ""
		c.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "turn.started", TaskID: c.activeTaskID, PromptID: c.activePromptID, TurnID: p.Turn.ID})
		label = "Agent started work"
	case "turn/completed":
		if p.Turn.ID != "" && (c.turnID != "" && p.Turn.ID != c.turnID ||
			slices.Contains(c.completedTurns, p.Turn.ID) ||
			c.turnID == "" && c.lastCompletedTurnID != "" && len(c.instructionResults) == 0 && !c.promptInFlight) {
			return false
		}
		if p.Turn.Status == "completed" {
			identified := false
			for _, item := range p.Turn.Items {
				if item.Type != "agentMessage" || item.Phase != "final_answer" || item.ID == "" || p.Turn.ID == "" {
					continue
				}
				identified = true
				c.emitAssistantMessageLocked(p.Turn.ID, item)
			}
			if !identified {
				// Older notifications can omit item IDs. Retain the bounded
				// final snapshot fallback; do not collapse messages by text.
				if final := durableFinalAnswer(p.Turn.Items); final != "" {
					c.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "assistant.message", TurnID: p.Turn.ID, Payload: map[string]string{"text": final, "phase": "final_answer"}})
				}
			}
		}
		turnType := ""
		switch p.Turn.Status {
		case "completed":
			turnType = "turn.completed"
		case "failed":
			turnType = "turn.failed"
		case "interrupted":
			turnType = "turn.interrupted"
		}
		if turnType != "" {
			payload := map[string]string{"status": p.Turn.Status}
			if p.Turn.Status == "completed" {
				if finalAnswerOmitted(p.Turn.Items) {
					payload["final_omitted"] = "true"
				} else if final := durableFinalAnswer(p.Turn.Items); final != "" {
					// A snapshot can recover an earlier missing item after a
					// later one was journaled. Preserve the authoritative result.
					payload["result"] = final
				}
			}
			c.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: turnType, TurnID: p.Turn.ID, Payload: payload})
		} else {
			c.emitEventLocked(bridge.AgentEvent{Source: "observation", Type: "agent.error", TurnID: p.Turn.ID, Payload: map[string]string{"code": "unknown_turn_status"}})
		}
		c.retireTurnRPCsLocked(c.turnGeneration)
		c.acknowledged = nil
		c.deferred = nil
		c.turnGeneration++
		c.lastCompletedTurnID = p.Turn.ID
		if p.Turn.ID != "" {
			if len(c.completedTurns) == 128 {
				c.completedTurns = c.completedTurns[1:]
			}
			c.completedTurns = append(c.completedTurns, p.Turn.ID)
		}
		c.turnID = ""
		c.promptInFlight = false
		c.interruptInFlight = false
		c.promptRequestID = ""
		c.interruptRequestID = ""
		c.activeTaskID, c.activePromptID = "", ""
		c.pendingTaskID, c.pendingPromptID = "", ""
		switch p.Turn.Status {
		case "completed":
			label = "Agent completed the turn"
			if final := redactedFinalAnswer(p.Turn.Items); final != "" {
				c.activity.Append("result", final, time.Now())
			} else {
				c.activity.Append("outcome", "completed_without_result", time.Now())
			}
		case "failed":
			label = "Agent turn failed"
			c.activity.Append("outcome", "failed", time.Now())
		case "interrupted":
			label = "Agent turn was interrupted"
			c.activity.Append("outcome", "interrupted", time.Now())
		default:
			label = "Agent turn ended with unknown status"
			c.activity.Append("outcome", "unknown", time.Now())
		}
	case "item/started", "item/completed":
		if p.TurnID != "" && p.TurnID != c.turnID {
			return false
		}
		labels := map[string]string{"agentMessage": "Assistant message", "commandExecution": "Command execution", "fileChange": "File change", "mcpToolCall": "Tool call", "dynamicToolCall": "Tool call", "webSearch": "Web search"}
		label = labels[p.Item.Type]
		if label == "" {
			return false
		}
		kind = "tool"
		if p.Item.Type == "agentMessage" {
			kind = "message"
			if env.Method == "item/completed" {
				c.emitAssistantMessageLocked(c.turnID, codexResultItem{ID: p.Item.ID, Type: p.Item.Type, Phase: p.Item.Phase, Text: p.Item.Text})
			}
		} else {
			eventType := "tool.started"
			if env.Method == "item/completed" {
				eventType = "tool.completed"
			}
			if env.Method == "item/completed" && (p.Item.Status == "failed" || p.Item.ExitCode != nil && *p.Item.ExitCode != 0) {
				eventType = "tool.failed"
			}
			c.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: eventType, TurnID: c.turnID, Payload: map[string]string{"kind": p.Item.Type, "itemId": p.Item.ID}})
		}
		if env.Method == "item/started" {
			label += " started"
		} else {
			label += " completed"
			if p.Item.Status == "failed" || (p.Item.ExitCode != nil && *p.Item.ExitCode != 0) {
				label += " with an error"
			}
		}
	}
	if label != "" {
		c.activity.Append(kind, label, time.Now())
	}
	return previousTurn != c.turnID
}

// Reconcile the item/completed notification and the terminal turn snapshot
// using the native item identity, scoped to its exact provider thread/turn.
// Identical text from different item IDs remains independently replayable.
func (c *ResponseClient) emitAssistantMessageLocked(turnID string, item codexResultItem) {
	if item.Text == "" || !utf8.ValidString(item.Text) || c.eventSink == nil || c.journalFailed {
		return
	}
	eventID := ""
	if turnID != "" && item.ID != "" {
		if len(item.ID) > 256 || len(turnID) > 256 {
			c.journalFailed = true
			return
		}
		if c.messageThreadID != c.state.threadID || c.messageTurnID != turnID {
			c.messageThreadID, c.messageTurnID = c.state.threadID, turnID
			c.completedMessages = make(map[string]struct{})
		}
		if _, seen := c.completedMessages[item.ID]; seen {
			return
		}
		// A bounded live turn must fail closed rather than evict item
		// identities and silently duplicate/reorder its journal.
		if len(c.completedMessages) >= 4096 {
			c.journalFailed = true
			return
		}
		c.completedMessages[item.ID] = struct{}{}
		identity, _ := json.Marshal([]string{"codex-assistant-message", c.state.threadID, turnID, item.ID})
		eventID = uuid.NewSHA1(uuid.NameSpaceOID, identity).String()
	}
	text := item.Text
	if len(text) > 2048 {
		text = "[omitted: message size limit]"
	}
	payload := map[string]string{"text": text, "phase": item.Phase}
	if item.ID != "" && len(item.ID) <= 256 {
		payload["itemId"] = item.ID
	}
	c.emitEventLocked(bridge.AgentEvent{EventID: eventID, Source: "provider", Type: "assistant.message", TurnID: turnID, Payload: payload})
}

// Only final-answer agent messages from a provider-confirmed completed turn
// become a result. This text is ephemeral in ActivityBuffer (15 minutes),
// redacted, and capped to 512 bytes; it is never a stored transcript.
func redactedFinalAnswer(items []codexResultItem) string {
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if item.Type != "agentMessage" || item.Phase != "final_answer" || !utf8.ValidString(item.Text) || len(item.Text) > 65536 {
			continue
		}
		redacted := telemetry.DefaultRedactor(item.Text)
		if redacted == "" {
			return ""
		}
		if len(redacted) > 512 {
			for n := 512; n > 0; n-- {
				if utf8.RuneStart(redacted[n]) {
					return redacted[:n]
				}
			}
			return ""
		}
		return redacted
	}
	return ""
}

func durableFinalAnswer(items []codexResultItem) string {
	for i := len(items) - 1; i >= 0; i-- {
		item := items[i]
		if item.Type == "agentMessage" && item.Phase == "final_answer" && utf8.ValidString(item.Text) && len(item.Text) <= 2048 {
			return telemetry.DefaultRedactor(item.Text)
		}
	}
	return ""
}

func finalAnswerOmitted(items []codexResultItem) bool {
	for _, item := range items {
		if item.Type == "agentMessage" && item.Phase == "final_answer" && (!utf8.ValidString(item.Text) || len(item.Text) > 2048) {
			return true
		}
	}
	return false
}
func (c *ResponseClient) Observe(after uint64, events, bytes int) bridge.ActivityWindow {
	w := c.activity.Window(after, events, bytes, time.Now())
	c.mu.Lock()
	w.InstructionSupported = !c.closed && c.conn != nil && c.state.threadID != ""
	c.mu.Unlock()
	return w
}

// Instruct sends to the existing owner thread. It waits for the actual RPC
// result; an uncertain write/result remains unknown in the command ledger.
func (c *ResponseClient) Instruct(ctx context.Context, text string) error {
	_, err := c.StartTurn(ctx, text)
	return err
}

// StartTurn returns the provider's actual turn ID from turn/start. It never
// infers acknowledgement from a socket write or from a status notification.
func (c *ResponseClient) StartTurn(ctx context.Context, text string) (string, error) {
	return c.startTurn(ctx, text, "", "")
}

func (c *ResponseClient) StartCorrelatedTurn(ctx context.Context, prompt bridge.AgentPrompt) (string, error) {
	return c.startTurn(ctx, prompt.Content, prompt.TaskID, prompt.PromptID)
}

func (c *ResponseClient) startTurn(ctx context.Context, text, taskID, promptID string) (string, error) {
	if err := bridge.ValidateResponse(text); err != nil {
		return "", err
	}
	c.mu.Lock()
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return "", err
	}
	if c.closed || c.conn == nil || c.journalFailed || c.state.threadID == "" {
		c.mu.Unlock()
		return "", bridge.ErrRemoteResponseUnsupported
	}
	params := map[string]any{"threadId": c.state.threadID, "input": []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}}}
	// A new prompt is a new turn. Steering an active turn is a separate
	// operation with different semantics and must never happen implicitly.
	if c.state.status.Type != threadStatusIdle || c.turnID != "" || c.promptInFlight {
		c.mu.Unlock()
		return "", bridge.ErrPendingRequestMismatch
	}
	id := mustJSON("bridgectl-" + uuid.NewString())
	ch := make(chan rpcOutcome, 1)
	if c.instructionResults == nil {
		c.instructionResults = make(map[string]rpcResult)
	}
	if len(c.instructionResults) >= 32 {
		c.mu.Unlock()
		return "", bridge.ErrProviderDeliveryUnknown
	}
	c.instructionResults[string(id)] = rpcResult{method: "turn/start", owner: c.conn, threadID: c.state.threadID, taskID: taskID, promptID: promptID, generation: c.turnGeneration, ch: ch}
	c.acknowledged = nil
	c.deferred = nil
	c.promptInFlight = true
	c.promptRequestID = string(id)
	c.pendingTaskID, c.pendingPromptID = taskID, promptID
	conn := c.conn
	c.mu.Unlock()
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(envelope{JSONRPC: "2.0", ID: id, Method: "turn/start", Params: mustJSON(params)})); err != nil {
		c.mu.Lock()
		c.markRPCUnobservedLocked(string(id))
		c.mu.Unlock()
		return "", err
	}
	select {
	case result := <-ch:
		return result.turnID, result.err
	case <-ctx.Done():
		c.mu.Lock()
		c.markRPCUnobservedLocked(string(id))
		c.mu.Unlock()
		return "", ctx.Err()
	}
}

// Interrupt requests cancellation of exactly the active provider turn. A
// successful RPC only means Codex accepted the request; turn/completed with
// status interrupted is the authoritative outcome.
func (c *ResponseClient) Interrupt(ctx context.Context, expectedTurnID string) error {
	return c.interrupt(ctx, expectedTurnID, nil)
}

func (c *ResponseClient) interrupt(ctx context.Context, expectedTurnID string, local *bridge.LocalReview) error {
	c.mu.Lock()
	if local != nil {
		current, err := c.localReviewLocked(local.SessionID)
		if err != nil || current != *local || current.Parameters != "" {
			c.mu.Unlock()
			return bridge.ErrStaleAgentRequest
		}
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	if c.closed || c.conn == nil || c.journalFailed || c.state.threadID == "" {
		c.mu.Unlock()
		return bridge.ErrRemoteResponseUnsupported
	}
	if c.state.status.Type != threadStatusActive || c.turnID == "" || c.turnID != expectedTurnID || c.interruptInFlight {
		c.mu.Unlock()
		return bridge.ErrPendingRequestMismatch
	}
	id := mustJSON("bridgectl-" + uuid.NewString())
	ch := make(chan rpcOutcome, 1)
	if c.instructionResults == nil {
		c.instructionResults = make(map[string]rpcResult)
	}
	if len(c.instructionResults) >= 32 {
		c.mu.Unlock()
		return bridge.ErrProviderDeliveryUnknown
	}
	c.instructionResults[string(id)] = rpcResult{method: "turn/interrupt", owner: c.conn, threadID: c.state.threadID, generation: c.turnGeneration, ch: ch}
	c.interruptInFlight = true
	c.interruptRequestID = string(id)
	conn := c.conn
	params := mustJSON(map[string]string{"threadId": c.state.threadID, "turnId": c.turnID})
	c.mu.Unlock()
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(envelope{JSONRPC: "2.0", ID: id, Method: "turn/interrupt", Params: params})); err != nil {
		c.mu.Lock()
		c.markRPCUnobservedLocked(string(id))
		c.mu.Unlock()
		return err
	}
	select {
	case result := <-ch:
		return result.err
	case <-ctx.Done():
		c.mu.Lock()
		c.markRPCUnobservedLocked(string(id))
		c.mu.Unlock()
		return ctx.Err()
	}
}
