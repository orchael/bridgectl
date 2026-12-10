package codexapp

import (
	"context"
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/telemetry"
)

type codexResultItem struct {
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
		Turn     struct {
			ID     string            `json:"id"`
			Status string            `json:"status"`
			Items  []codexResultItem `json:"items"`
		} `json:"turn"`
		Item struct {
			Type     string `json:"type"`
			Status   string `json:"status"`
			ExitCode *int   `json:"exitCode"`
		} `json:"item"`
	}
	if json.Unmarshal(env.Params, &p) != nil || c.state.threadID == "" || p.ThreadID != c.state.threadID {
		return false
	}
	previousTurn := c.turnID
	label, kind := "", "status"
	switch env.Method {
	case "turn/started":
		c.turnID = p.Turn.ID
		c.promptInFlight = false
		c.promptRequestID = ""
		label = "Agent started work"
	case "turn/completed":
		c.retireTurnRPCsLocked(c.turnGeneration)
		c.turnGeneration++
		c.lastCompletedTurnID = p.Turn.ID
		c.turnID = ""
		c.promptInFlight = false
		c.interruptInFlight = false
		c.promptRequestID = ""
		c.interruptRequestID = ""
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
		labels := map[string]string{"agentMessage": "Assistant message", "commandExecution": "Command execution", "fileChange": "File change", "mcpToolCall": "Tool call", "dynamicToolCall": "Tool call", "webSearch": "Web search"}
		label = labels[p.Item.Type]
		if label == "" {
			return false
		}
		kind = "tool"
		if p.Item.Type == "agentMessage" {
			kind = "message"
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
	if err := bridge.ValidateResponse(text); err != nil {
		return err
	}
	c.mu.Lock()
	if c.closed || c.conn == nil || c.state.threadID == "" {
		c.mu.Unlock()
		return bridge.ErrRemoteResponseUnsupported
	}
	params := map[string]any{"threadId": c.state.threadID, "input": []any{map[string]any{"type": "text", "text": text, "text_elements": []any{}}}}
	// A new prompt is a new turn. Steering an active turn is a separate
	// operation with different semantics and must never happen implicitly.
	if c.state.status.Type != threadStatusIdle || c.turnID != "" || c.promptInFlight {
		c.mu.Unlock()
		return bridge.ErrPendingRequestMismatch
	}
	id := mustJSON("bridgectl-" + uuid.NewString())
	ch := make(chan error, 1)
	if c.instructionResults == nil {
		c.instructionResults = make(map[string]rpcResult)
	}
	if len(c.instructionResults) >= 32 {
		c.mu.Unlock()
		return bridge.ErrProviderDeliveryUnknown
	}
	c.instructionResults[string(id)] = rpcResult{method: "turn/start", owner: c.conn, threadID: c.state.threadID, generation: c.turnGeneration, ch: ch}
	c.promptInFlight = true
	c.promptRequestID = string(id)
	conn := c.conn
	c.mu.Unlock()
	if err := conn.Write(ctx, websocket.MessageText, mustJSON(envelope{JSONRPC: "2.0", ID: id, Method: "turn/start", Params: mustJSON(params)})); err != nil {
		c.mu.Lock()
		c.markRPCUnobservedLocked(string(id))
		c.mu.Unlock()
		return err
	}
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		c.mu.Lock()
		c.markRPCUnobservedLocked(string(id))
		c.mu.Unlock()
		return ctx.Err()
	}
}

// Interrupt requests cancellation of exactly the active provider turn. A
// successful RPC only means Codex accepted the request; turn/completed with
// status interrupted is the authoritative outcome.
func (c *ResponseClient) Interrupt(ctx context.Context, expectedTurnID string) error {
	c.mu.Lock()
	if c.closed || c.conn == nil || c.state.threadID == "" {
		c.mu.Unlock()
		return bridge.ErrRemoteResponseUnsupported
	}
	if c.state.status.Type != threadStatusActive || c.turnID == "" || c.turnID != expectedTurnID || c.interruptInFlight {
		c.mu.Unlock()
		return bridge.ErrPendingRequestMismatch
	}
	id := mustJSON("bridgectl-" + uuid.NewString())
	ch := make(chan error, 1)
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
	case err := <-ch:
		return err
	case <-ctx.Done():
		c.mu.Lock()
		c.markRPCUnobservedLocked(string(id))
		c.mu.Unlock()
		return ctx.Err()
	}
}
