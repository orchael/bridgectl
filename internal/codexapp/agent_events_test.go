package codexapp

import (
	"errors"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestCodexProviderEventsExcludeReasoningAndCorrelateTurn(t *testing.T) {
	var events []bridge.AgentEvent
	client := &ResponseClient{sessionID: "s", pendingTaskID: "task", pendingPromptID: "prompt", eventSink: func(event bridge.AgentEvent) error {
		events = append(events, event)
		return nil
	}, state: observerState{threadID: "thread"}}
	client.observeActivityLocked(envelope{Method: "turn/started", Params: mustJSON(map[string]any{"threadId": "thread", "turn": map[string]string{"id": "turn"}})})
	client.observeActivityLocked(envelope{Method: "item/completed", Params: mustJSON(map[string]any{"threadId": "thread", "item": map[string]string{"id": "hidden", "type": "reasoning", "text": "secret thought"}})})
	client.observeActivityLocked(envelope{Method: "item/completed", Params: mustJSON(map[string]any{"threadId": "thread", "item": map[string]string{"id": "visible", "type": "agentMessage", "text": "Hello"}})})
	client.observeActivityLocked(envelope{Method: "turn/completed", Params: mustJSON(map[string]any{"threadId": "thread", "turn": map[string]any{"id": "turn", "status": "completed"}})})
	if len(events) != 3 {
		t.Fatalf("events = %+v", events)
	}
	if events[0].Type != "turn.started" || events[0].TaskID != "task" || events[0].PromptID != "prompt" || events[0].TurnID != "turn" {
		t.Fatalf("start = %+v", events[0])
	}
	if events[1].Type != "assistant.message" || events[1].Payload["text"] != "Hello" {
		t.Fatalf("message = %+v", events[1])
	}
	if events[2].Type != "turn.completed" {
		t.Fatalf("completion = %+v", events[2])
	}
	client.observeActivityLocked(envelope{Method: "turn/started", Params: mustJSON(map[string]any{"threadId": "thread", "turn": map[string]string{"id": "local-turn"}})})
	if events[3].TaskID != "" || events[3].PromptID != "" {
		t.Fatalf("local turn inherited remote prompt correlation: %+v", events[3])
	}
}

func TestCodexJournalFailureFailsClosed(t *testing.T) {
	client := &ResponseClient{sessionID: "s", state: observerState{threadID: "thread"}, eventSink: func(bridge.AgentEvent) error { return errors.New("disk full") }}
	client.emitEventLocked(bridge.AgentEvent{Source: "provider", Type: "turn.started"})
	if !client.journalFailed {
		t.Fatal("journal failure was ignored")
	}
}
