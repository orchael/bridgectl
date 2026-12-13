package codexapp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/orchael/bridgectl/internal/bridge"
)

func TestDirectStructuredTurnAndEventCorrelation(t *testing.T) {
	serverErr := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			serverErr <- err
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		read := func() (envelope, bool) {
			_, data, err := conn.Read(ctx)
			if err != nil {
				serverErr <- err
				return envelope{}, false
			}
			var frame envelope
			if err := json.Unmarshal(data, &frame); err != nil {
				serverErr <- err
				return envelope{}, false
			}
			return frame, true
		}
		write := func(frame envelope) bool {
			if err := conn.Write(ctx, websocket.MessageText, mustJSON(frame)); err != nil {
				serverErr <- err
				return false
			}
			return true
		}
		initialize, ok := read()
		if !ok || initialize.Method != methodInitialize || !write(envelope{JSONRPC: "2.0", ID: initialize.ID, Result: mustJSON(map[string]any{})}) {
			return
		}
		start, ok := read()
		if !ok || start.Method != "thread/start" || !write(envelope{JSONRPC: "2.0", ID: start.ID, Result: mustJSON(map[string]any{"thread": map[string]any{"id": "thread-1", "ephemeral": false, "status": map[string]string{"type": "idle"}}})}) {
			return
		}
		turn, ok := read()
		if !ok || turn.Method != "turn/start" {
			serverErr <- bridge.ErrInvalidArgument
			return
		}
		if !strings.Contains(string(turn.Params), "Review this code") {
			serverErr <- bridge.ErrInvalidResponse
			return
		}
		if !write(envelope{JSONRPC: "2.0", ID: turn.ID, Result: mustJSON(map[string]any{"turn": map[string]string{"id": "turn-1"}})}) {
			return
		}
		if !write(envelope{JSONRPC: "2.0", Method: "turn/started", Params: mustJSON(map[string]any{"threadId": "thread-1", "turn": map[string]string{"id": "turn-1"}})}) {
			return
		}
		if !write(envelope{JSONRPC: "2.0", Method: "item/completed", Params: mustJSON(map[string]any{"threadId": "thread-1", "item": map[string]string{"id": "message-1", "type": "agentMessage", "text": "Review complete"}})}) {
			return
		}
		_ = write(envelope{JSONRPC: "2.0", Method: "turn/completed", Params: mustJSON(map[string]any{"threadId": "thread-1", "turn": map[string]any{"id": "turn-1", "status": "completed", "items": []map[string]string{{"type": "agentMessage", "phase": "final_answer", "text": "Review complete"}}}})})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	endpoint := "ws" + strings.TrimPrefix(server.URL, "http")
	events := make(chan bridge.AgentEvent, 16)
	client, err := Direct(ctx, endpoint, "session-1", t.TempDir(), func(event bridge.AgentEvent) error { events <- event; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if event := <-events; event.Type != "session.started" || event.SessionID != "session-1" {
		t.Fatalf("startup event missing before first turn: %+v", event)
	}
	if client.AgentControlCapabilities().StructuredQuestionsSupported {
		t.Fatal("default Codex mode advertised an unavailable question tool")
	}
	client.SetQuestionSupport(true)
	if !client.AgentControlCapabilities().StructuredQuestionsSupported {
		t.Fatal("explicit question feature was not advertised")
	}
	turnID, err := client.StartCorrelatedTurn(ctx, bridge.AgentPrompt{SessionID: "session-1", TaskID: "task-1", PromptID: "prompt-1", Content: "Review this code"})
	if err != nil || turnID != "turn-1" {
		t.Fatalf("start turn = %q, %v", turnID, err)
	}
	var started, completed, message bool
	for !completed {
		select {
		case event := <-events:
			switch event.Type {
			case "turn.started":
				started = event.TaskID == "task-1" && event.PromptID == "prompt-1" && event.TurnID == "turn-1"
			case "assistant.message":
				message = event.Payload["text"] == "Review complete"
			case "turn.completed":
				completed = event.TurnID == "turn-1"
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for structured turn result")
		}
	}
	if !started || !message {
		t.Fatalf("missing correlated events: started=%v message=%v", started, message)
	}
	last := bridge.InteractionStateValue("")
	lastSource := ""
	for update := range client.Updates {
		last = update.State
		lastSource = update.Evidence.Source
	}
	if last != bridge.InteractionUnknown || lastSource != evidenceSource || client.GetPendingRequest() != nil || !client.ControlUnavailable() {
		t.Fatalf("disconnect retained stale control state: %s, source %q", last, lastSource)
	}
	select {
	case err := <-serverErr:
		t.Fatalf("fake app-server error: %v", err)
	default:
	}
}

func TestDirectTurnStartRPCPublishesLateTurnID(t *testing.T) {
	updates := make(chan bridge.Interaction, 1)
	client := &ResponseClient{state: observerState{threadID: "thread", status: threadStatusPayload{Type: threadStatusActive}},
		instructionResults: map[string]rpcResult{`"bridgectl-test"`: {method: "turn/start", generation: 0}}}
	client.directRPCResultLocked(envelope{ID: json.RawMessage(`"bridgectl-test"`), Result: mustJSON(map[string]any{"turn": map[string]string{"id": "turn-1"}})}, updates)
	if client.turnID != "turn-1" {
		t.Fatalf("turn id = %q", client.turnID)
	}
	select {
	case update := <-updates:
		if update.State != bridge.InteractionWorking || update.Evidence.Source != evidenceSource {
			t.Fatalf("late response update = %+v", update)
		}
	default:
		t.Fatal("late turn ID did not publish an interaction")
	}
}

func TestDirectLateTurnStartReplyRetainsPromptIdentity(t *testing.T) {
	for _, rejected := range []bool{false, true} {
		client := &ResponseClient{sessionID: "s", state: observerState{threadID: "thread", status: threadStatusPayload{Type: threadStatusIdle}},
			instructionResults: map[string]rpcResult{`"bridgectl-test"`: {method: "turn/start", taskID: "task", promptID: "prompt", generation: 0}}}
		var events []bridge.AgentEvent
		client.SetEventSink(func(event bridge.AgentEvent) error { events = append(events, event); return nil })
		response := envelope{ID: json.RawMessage(`"bridgectl-test"`), Result: mustJSON(map[string]any{"turn": map[string]string{"id": "turn-1"}})}
		want := "prompt.acknowledged"
		if rejected {
			response.Error = &rpcError{Code: -32602, Message: "rejected"}
			want = "prompt.failed"
		}
		client.directRPCResultLocked(response, make(chan bridge.Interaction, 2))
		if len(events) != 1 || events[0].Type != want || events[0].TaskID != "task" || events[0].PromptID != "prompt" {
			t.Fatalf("rejected=%t events=%+v", rejected, events)
		}
	}
}
