package bridge

import "errors"

// AgentTurnResult is reconstructed from the bounded, durable, user-visible
// journal. It cannot infer external task completion from a provider turn.
type AgentTurnResult struct {
	SessionID    string
	TurnID       string
	TaskID       string
	PromptID     string
	Status       string
	Text         string
	Gap          bool
	LastSequence uint64
}

var ErrAgentTurnNotFound = errors.New("agent turn not found in retained events")

func (s *Supervisor) GetAgentTurnResult(sessionID, turnID string) (AgentTurnResult, error) {
	if turnID == "" || len(turnID) > 256 {
		return AgentTurnResult{}, ErrInvalidArgument
	}
	result := AgentTurnResult{SessionID: sessionID, TurnID: turnID, Status: "unknown"}
	var cursor uint64
	found := false
	for pageIndex := 0; pageIndex < agentEventRetention/agentEventPageLimit+1; pageIndex++ {
		page, err := s.GetAgentEvents(sessionID, cursor, agentEventPageLimit)
		if err != nil {
			return AgentTurnResult{}, err
		}
		result.Gap = result.Gap || page.Gap
		result.LastSequence = page.LastSequence
		for _, event := range page.Events {
			if event.Type == "agent.error" && event.Payload["code"] == "upstream_event_gap" {
				result.Gap = true
				if result.Status == "running" {
					result.Status = "unknown"
				}
			}
			// A provider connection can disappear without a correlated turn
			// event. Its result is then unknowable until a terminal event arrives.
			if found && result.Status == "running" && (event.Type == "session.disconnected" || event.Type == "session.stopped") {
				result.Status = "unknown"
			}
			if event.TurnID != turnID {
				continue
			}
			found = true
			if event.TaskID != "" {
				result.TaskID = event.TaskID
			}
			if event.PromptID != "" {
				result.PromptID = event.PromptID
			}
			switch event.Type {
			case "agent.error":
				switch event.Payload["code"] {
				case "local_takeover", "terminal_stop_unconfirmed", "terminal_interrupt_unconfirmed":
					result.Status = "unknown"
				}
			case "turn.started":
				if result.Status == "unknown" {
					result.Status = "running"
				}
			case "assistant.message":
				if event.Payload["phase"] == "final_answer" {
					result.Text = event.Payload["text"]
				}
			case "turn.completed":
				result.Status = "completed"
				if event.Payload["final_omitted"] == "true" {
					result.Text = "[final answer omitted: exceeds size limit]"
				}
				if text := event.Payload["result"]; text != "" {
					result.Text = text
				}
			case "turn.failed":
				result.Status = "failed"
				if text := event.Payload["result"]; text != "" {
					result.Text = text
				}
			case "turn.interrupted":
				result.Status = "interrupted"
				if text := event.Payload["result"]; text != "" {
					result.Text = text
				}
			}
		}
		if len(page.Events) == 0 || page.NextSequence >= page.LastSequence {
			break
		}
		cursor = page.NextSequence
	}
	if !found && !result.Gap {
		return AgentTurnResult{}, ErrAgentTurnNotFound
	}
	if result.Status == "running" {
		// Historical sessions and terminated processes cannot prove that an
		// in-flight turn completed. Keep the last known output, but do not
		// present a live running turn to Bridge after ownership was lost.
		s.mu.RLock()
		ms := s.sessions[sessionID]
		s.mu.RUnlock()
		if ms == nil {
			result.Status = "unknown"
		} else {
			ms.mu.Lock()
			turn := ms.terminalTurn
			if ms.info.State == SessionStateFailed || ms.info.State == SessionStateStopped || ms.info.Recovered ||
				(turn != nil && turn.turnID == turnID && turn.timedOut) {
				result.Status = "unknown"
			}
			ms.mu.Unlock()
		}
	}
	return result, nil
}
