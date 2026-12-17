package codexapp

import (
	"errors"
	"path/filepath"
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

func TestCodexFinalItemsReconcileByExactTurnAndItem(t *testing.T) {
	var events []bridge.AgentEvent
	client := &ResponseClient{sessionID: "s", state: observerState{threadID: "thread"}, pendingTaskID: "task", pendingPromptID: "prompt",
		eventSink: func(event bridge.AgentEvent) error { events = append(events, event); return nil }}
	item := func(id, text string) map[string]string {
		return map[string]string{"id": id, "type": "agentMessage", "phase": "final_answer", "text": text}
	}
	start := func(turn string) {
		client.observeActivityLocked(notif("turn/started", map[string]any{"threadId": "thread", "turn": map[string]string{"id": turn}}))
	}
	completed := func(turn string, value map[string]string) {
		client.observeActivityLocked(notif("item/completed", map[string]any{"threadId": "thread", "turnId": turn, "item": value}))
	}
	finish := func(turn string, values ...map[string]string) {
		client.observeActivityLocked(notif("turn/completed", map[string]any{"threadId": "thread", "turn": map[string]any{"id": turn, "status": "completed", "items": values}}))
	}
	start("turn-a")
	first, second, missing := item("item-1", "same"), item("item-2", "same"), item("item-3", "last")
	completed("turn-a", first)
	completed("turn-a", first)
	completed("turn-a", second)
	finish("turn-a", first, second, missing)
	finish("turn-a", first, second, missing)
	client.pendingTaskID, client.pendingPromptID = "other-task", "other-prompt"
	start("turn-b")
	completed("turn-a", item("late", "wrong"))
	finish("turn-a", first)
	completed("turn-b", item("item-1", "same"))
	finish("turn-b", item("item-1", "same"))
	var answers []bridge.AgentEvent
	var completions int
	for _, event := range events {
		if event.Type == "assistant.message" {
			answers = append(answers, event)
		}
		if event.Type == "turn.completed" {
			completions++
		}
	}
	if len(answers) != 4 || completions != 2 {
		t.Fatalf("expected four distinct final items and two completions; events=%+v", events)
	}
	ids := map[string]bool{}
	for i, want := range []string{"task", "task", "task", "other-task"} {
		if answers[i].EventID == "" || ids[answers[i].EventID] {
			t.Fatalf("missing or reused native item event identity: %+v", answers[i])
		}
		ids[answers[i].EventID] = true
		if answers[i].TaskID != want || (i < 3 && answers[i].TurnID != "turn-a") || (i == 3 && answers[i].TurnID != "turn-b") {
			t.Fatalf("unverified correlation: %+v", answers[i])
		}
	}
}

func TestCodexFinalReplayReconcilesMissingEarlierItem(t *testing.T) {
	store, err := bridge.NewBoltSessionStore(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	c := &ResponseClient{sessionID: "s", state: observerState{threadID: "thread"}, eventSink: func(e bridge.AgentEvent) error { _, err := store.AppendAgentEvent(e); return err }}
	first := map[string]string{"id": "first", "type": "agentMessage", "phase": "final_answer", "text": "first answer"}
	last := map[string]string{"id": "last", "type": "agentMessage", "phase": "final_answer", "text": "final answer"}
	c.observeActivityLocked(notif("turn/started", map[string]any{"threadId": "thread", "turn": map[string]string{"id": "turn"}}))
	c.observeActivityLocked(notif("item/completed", map[string]any{"threadId": "thread", "turnId": "turn", "item": last}))
	terminal := notif("turn/completed", map[string]any{"threadId": "thread", "turn": map[string]any{"id": "turn", "status": "completed", "items": []map[string]string{first, last}}})
	c.observeActivityLocked(terminal)
	c.observeActivityLocked(terminal)
	page, err := store.LoadAgentEvents("s", 0, 16)
	if err != nil || page.Gap || len(page.Events) != 4 || page.LastSequence != 4 {
		t.Fatalf("unexpected durable replay: %+v %v", page, err)
	}
	if page.Events[1].Payload["itemId"] != "last" || page.Events[2].Payload["itemId"] != "first" ||
		page.Events[3].Type != "turn.completed" || page.Events[3].Payload["result"] != "final answer" {
		t.Fatalf("projection/replay lost native item or authoritative final: %+v", page.Events)
	}
	for i, event := range page.Events {
		if event.Sequence != uint64(i+1) || event.TurnID != "turn" {
			t.Fatalf("unexpected cursor/turn: %+v", event)
		}
	}
}
