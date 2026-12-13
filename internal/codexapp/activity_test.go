package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/orchael/bridgectl/internal/bridge"
)

func TestCancelledTurnRPCWaitingForClientLockCreatesNoInFlightState(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		t.Run(map[bool]string{false: "start", true: "interrupt"}[interrupt], func(t *testing.T) {
			client := &ResponseClient{state: observerState{threadID: "thread"}}
			client.mu.Lock()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				if interrupt {
					done <- client.Interrupt(ctx, "turn")
				} else {
					_, err := client.StartTurn(ctx, "hello")
					done <- err
				}
			}()
			cancel()
			client.mu.Unlock()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("expired turn RPC = %v", err)
			}
			if client.promptInFlight || client.interruptInFlight || len(client.instructionResults) != 0 {
				t.Fatal("expired turn RPC reserved in-flight state")
			}
		})
	}
}

func TestMAR95ActivityPrivacyAndThreadBinding(t *testing.T) {
	c := &ResponseClient{state: observerState{threadID: "owner"}}
	for _, kind := range []string{"reasoning", "agentMessage", "commandExecution", "fileChange", "mcpToolCall"} {
		for _, thread := range []string{"owner", "other"} {
			c.observeActivityLocked(notif("item/completed", map[string]any{"threadId": thread, "item": map[string]any{"type": kind, "text": "SECRET", "command": "TOKEN=SECRET env", "aggregatedOutput": "SECRET", "summary": []string{"hidden SECRET"}, "changes": []string{"SECRET"}}}))
		}
	}
	w := c.Observe(0, 128, 32768)
	raw, _ := json.Marshal(w)
	if len(w.Events) != 4 || strings.Contains(string(raw), "SECRET") || strings.Contains(string(raw), "reasoning") {
		t.Fatal(string(raw))
	}
}

func TestStructuredTurnOutcomeIsBoundedAndStatusAware(t *testing.T) {
	for _, tc := range []struct{ status, wantKind, wantText string }{
		{"completed", "result", "Finished"},
		{"failed", "outcome", "failed"},
		{"interrupted", "outcome", "interrupted"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			c := &ResponseClient{state: observerState{threadID: "owner"}}
			c.observeActivityLocked(notif("turn/completed", map[string]any{"threadId": "other", "turn": map[string]any{"status": "completed", "items": []any{map[string]string{"type": "agentMessage", "phase": "final_answer", "text": "foreign"}}}}))
			c.observeActivityLocked(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]any{"status": tc.status, "items": []any{map[string]string{"type": "agentMessage", "phase": "commentary", "text": "not final"}, map[string]string{"type": "agentMessage", "phase": "final_answer", "text": "Finished token=SECRET"}}}}))
			window := c.Observe(0, 128, 32768)
			if len(window.Events) == 0 || window.Events[0].Kind != tc.wantKind || !strings.Contains(window.Events[0].Summary, tc.wantText) {
				t.Fatalf("%+v", window.Events)
			}
			raw, _ := json.Marshal(window)
			if strings.Contains(string(raw), "token=SECRET") || strings.Contains(string(raw), "foreign") || strings.Contains(string(raw), "not final") {
				t.Fatalf("unredacted or cross-thread output: %s", raw)
			}
		})
	}
	long := &ResponseClient{state: observerState{threadID: "owner"}}
	long.observeActivityLocked(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]any{"status": "completed", "items": []any{map[string]string{"type": "agentMessage", "phase": "final_answer", "text": strings.Repeat("a", 1024)}}}}))
	if got := long.Observe(0, 128, 32768).Events[0]; got.Kind != "result" || len(got.Summary) != 512 {
		t.Fatalf("unbounded result: %+v", got)
	}
}

func TestUnknownCodexTurnStatusDoesNotCompletePrompt(t *testing.T) {
	client := &ResponseClient{state: observerState{threadID: "owner"}, activePromptID: "prompt"}
	var events []bridge.AgentEvent
	client.SetEventSink(func(event bridge.AgentEvent) error { events = append(events, event); return nil })
	client.observeActivityLocked(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn", "status": "future_status"}}))
	foundUnknown := false
	for _, event := range events {
		if event.Type == "turn.completed" {
			t.Fatal("unknown terminal status reported success")
		}
		foundUnknown = foundUnknown || event.Type == "agent.error" && event.Payload["code"] == "unknown_turn_status"
	}
	if !foundUnknown {
		t.Fatalf("missing unknown-status observation: %+v", events)
	}
}

func TestOversizedFinalAnswerIsMarkedOmitted(t *testing.T) {
	client := &ResponseClient{state: observerState{threadID: "owner"}}
	var events []bridge.AgentEvent
	client.SetEventSink(func(event bridge.AgentEvent) error { events = append(events, event); return nil })
	client.observeActivityLocked(notif("item/completed", map[string]any{"threadId": "owner", "item": map[string]string{"type": "agentMessage", "phase": "commentary", "text": "Still working"}}))
	client.observeActivityLocked(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]any{"id": "turn", "status": "completed", "items": []map[string]string{{"type": "agentMessage", "phase": "final_answer", "text": strings.Repeat("x", 65537)}}}}))
	if len(events) != 2 || events[0].Payload["phase"] != "commentary" || events[1].Type != "turn.completed" || events[1].Payload["final_omitted"] != "true" {
		t.Fatalf("oversized final answer events = %+v", events)
	}
}

func TestCompletedTurnDoesNotTruncateDurableFinalAnswer(t *testing.T) {
	client := &ResponseClient{state: observerState{threadID: "owner"}}
	var events []bridge.AgentEvent
	client.SetEventSink(func(event bridge.AgentEvent) error { events = append(events, event); return nil })
	answer := strings.Repeat("z", 1000)
	client.observeActivityLocked(notif("item/completed", map[string]any{"threadId": "owner", "item": map[string]string{"type": "agentMessage", "phase": "final_answer", "text": answer}}))
	client.observeActivityLocked(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]any{"id": "turn", "status": "completed", "items": []map[string]string{{"type": "agentMessage", "phase": "final_answer", "text": answer}}}}))
	if len(events) < 3 || events[0].Payload["text"] != answer || events[1].Payload["text"] != answer || events[2].Payload["final_omitted"] != "" {
		t.Fatalf("1000-byte final answer was truncated or marked omitted: %+v", events)
	}
}
func TestMAR95InstructionOwnerRPC(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(map[bool]string{false: "start", true: "busy"}[active], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			server := newFakeAppServer(t)
			endpoint, client, err := Proxy(ctx, server.wsURL())
			if err != nil {
				t.Fatal(err)
			}
			tui, _, err := websocket.Dial(ctx, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tui.CloseNow() }()
			upstream := server.acceptConn(t)
			defer func() { _ = upstream.CloseNow() }()
			serverSend(t, tui, envelope{ID: json.RawMessage(`7`), Method: "thread/start", Params: mustJSON(map[string]any{})})
			serverReadEnvelope(t, upstream)
			forward := func(env envelope) { serverSend(t, upstream, env); serverReadEnvelope(t, tui) }
			forward(envelope{ID: json.RawMessage(`7`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]string{"type": "idle"}}})})
			<-client.Updates
			if active {
				forward(notif("turn/started", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn"}}))
				forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]any{"type": "active", "activeFlags": []string{}}}))
				<-client.Updates
			}
			result := make(chan error, 1)
			go func() { result <- client.Instruct(ctx, "Run tests") }()
			if active {
				if err := <-result; !errors.Is(err, bridge.ErrPendingRequestMismatch) {
					t.Fatalf("active turn accepted a new prompt: %v", err)
				}
				return
			}
			request := serverReadEnvelope(t, upstream)
			if err := client.Instruct(ctx, "duplicate"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
				t.Fatalf("second prompt while first RPC pending = %v", err)
			}
			if request.Method != "turn/start" || !strings.Contains(string(request.Params), `"threadId":"owner"`) || strings.Contains(string(request.Params), "approvalPolicy") {
				t.Fatal(request)
			}
			serverSend(t, upstream, envelope{ID: request.ID, Result: mustJSON(map[string]any{"turn": map[string]string{"id": "turn"}})})
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			// The injected response must be swallowed, the next notification is the
			// next frame the TUI receives. Its own response IDs remain untouched.
			forward(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn"}}))
		})
	}
}

func TestInterruptUsesExactActiveTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := newFakeAppServer(t)
	endpoint, client, err := Proxy(ctx, server.wsURL())
	if err != nil {
		t.Fatal(err)
	}
	if caps := client.AgentControlCapabilities(); caps.StructuredPromptSupported || caps.TurnInterruptionSupported {
		t.Fatalf("unowned connection advertised control: %+v", caps)
	}
	tui, _, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tui.CloseNow() }()
	upstream := server.acceptConn(t)
	defer func() { _ = upstream.CloseNow() }()
	serverSend(t, tui, envelope{ID: json.RawMessage(`7`), Method: "thread/start", Params: mustJSON(map[string]any{})})
	serverReadEnvelope(t, upstream)
	forward := func(env envelope) { serverSend(t, upstream, env); serverReadEnvelope(t, tui) }
	forward(envelope{ID: json.RawMessage(`7`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]string{"type": "idle"}}})})
	<-client.Updates
	if caps := client.AgentControlCapabilities(); !caps.StructuredPromptSupported || !caps.TurnInterruptionSupported || caps.EventReplaySupported || caps.SessionResumeSupported {
		t.Fatalf("incorrect relay capabilities: %+v", caps)
	}
	if err := client.Interrupt(ctx, "turn-1"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
		t.Fatalf("idle interrupt = %v", err)
	}
	forward(notif("turn/started", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn-1"}}))
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]any{"type": "active", "activeFlags": []string{}}}))
	<-client.Updates
	result := make(chan error, 1)
	if err := client.Interrupt(ctx, "stale-turn"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
		t.Fatalf("stale turn interrupt = %v", err)
	}
	go func() { result <- client.Interrupt(ctx, "turn-1") }()
	request := serverReadEnvelope(t, upstream)
	if err := client.Interrupt(ctx, "turn-1"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
		t.Fatalf("duplicate in-flight interrupt = %v", err)
	}
	if request.Method != "turn/interrupt" || !strings.Contains(string(request.Params), `"threadId":"owner"`) || !strings.Contains(string(request.Params), `"turnId":"turn-1"`) {
		t.Fatal(request)
	}
	serverSend(t, upstream, envelope{ID: request.ID, Result: mustJSON(map[string]any{})})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := client.Interrupt(ctx, "turn-1"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
		t.Fatalf("duplicate acknowledged interrupt = %v", err)
	}
	forward(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn-1", "status": "interrupted"}}))
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "idle"}}))
	<-client.Updates
	got := client.Observe(0, 20, 10000)
	found := false
	for _, event := range got.Events {
		found = found || event.Kind == "outcome" && event.Summary == "interrupted"
	}
	if !found {
		t.Fatalf("missing authoritative interrupted turn: %+v", got)
	}
}

func TestDelayedPromptRejectionAfterCallerDeadlineReleasesFence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := newFakeAppServer(t)
	endpoint, client, err := Proxy(ctx, server.wsURL())
	if err != nil {
		t.Fatal(err)
	}
	lateEvents := make(chan bridge.AgentEvent, 4)
	client.SetEventSink(func(event bridge.AgentEvent) error { lateEvents <- event; return nil })
	tui, _, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tui.CloseNow() }()
	upstream := server.acceptConn(t)
	defer func() { _ = upstream.CloseNow() }()
	serverSend(t, tui, envelope{ID: json.RawMessage(`7`), Method: "thread/start"})
	serverReadEnvelope(t, upstream)
	serverSend(t, upstream, envelope{ID: json.RawMessage(`7`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]string{"type": "idle"}}})})
	serverReadEnvelope(t, tui)
	<-client.Updates
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	result := make(chan error, 1)
	go func() {
		_, err := client.StartCorrelatedTurn(short, bridge.AgentPrompt{TaskID: "task", PromptID: "prompt", Content: "first"})
		result <- err
	}()
	request := serverReadEnvelope(t, upstream)
	if err := <-result; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first result = %v", err)
	}
	stop()
	if err := client.Instruct(ctx, "duplicate"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
		t.Fatalf("unsettled prompt = %v", err)
	}
	serverSend(t, upstream, envelope{ID: request.ID, Error: &rpcError{Code: -32602, Message: "rejected"}})
	for {
		select {
		case event := <-lateEvents:
			if event.Type == "prompt.failed" {
				if event.PromptID != "prompt" || event.TaskID != "task" {
					t.Fatalf("late rejection event = %+v", event)
				}
				goto lateRecorded
			}
		case <-ctx.Done():
			t.Fatal("late rejection was not correlated")
		}
	}
lateRecorded:
	deadline := time.After(time.Second)
	for {
		client.mu.Lock()
		pending := client.promptInFlight
		client.mu.Unlock()
		if !pending {
			break
		}
		select {
		case <-deadline:
			t.Fatal("late rejection did not release prompt fence")
		case <-time.After(time.Millisecond):
		}
	}
	go func() { result <- client.Instruct(ctx, "second") }()
	second := serverReadEnvelope(t, upstream)
	if second.Method != "turn/start" {
		t.Fatalf("second request = %+v", second)
	}
	serverSend(t, upstream, envelope{ID: second.ID, Result: mustJSON(map[string]any{"turn": map[string]string{"id": "turn-2"}})})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestMalformedProviderSuccessKeepsPromptFenced(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := newFakeAppServer(t)
	endpoint, client, err := Proxy(ctx, server.wsURL())
	if err != nil {
		t.Fatal(err)
	}
	tui, _, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tui.CloseNow() }()
	upstream := server.acceptConn(t)
	defer func() { _ = upstream.CloseNow() }()
	serverSend(t, tui, envelope{ID: json.RawMessage(`7`), Method: "thread/start"})
	serverReadEnvelope(t, upstream)
	serverSend(t, upstream, envelope{ID: json.RawMessage(`7`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]string{"type": "idle"}}})})
	serverReadEnvelope(t, tui)
	<-client.Updates
	result := make(chan error, 1)
	go func() { result <- client.Instruct(ctx, "first") }()
	request := serverReadEnvelope(t, upstream)
	serverSend(t, upstream, envelope{ID: request.ID, Result: mustJSON(map[string]any{"unexpected": true})})
	if err := <-result; !errors.Is(err, bridge.ErrProviderDeliveryUnknown) {
		t.Fatalf("malformed result = %v", err)
	}
	if err := client.Instruct(ctx, "duplicate"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
		t.Fatalf("uncertain prompt = %v", err)
	}
}

func TestTurnBoundaryPublishesUpdateAfterStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := newFakeAppServer(t)
	endpoint, client, err := Proxy(ctx, server.wsURL())
	if err != nil {
		t.Fatal(err)
	}
	tui, _, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tui.CloseNow() }()
	upstream := server.acceptConn(t)
	defer func() { _ = upstream.CloseNow() }()
	serverSend(t, tui, envelope{ID: json.RawMessage(`7`), Method: "thread/start"})
	serverReadEnvelope(t, upstream)
	forward := func(env envelope) { serverSend(t, upstream, env); serverReadEnvelope(t, tui) }
	forward(envelope{ID: json.RawMessage(`7`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]string{"type": "idle"}}})})
	<-client.Updates
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "active"}}))
	<-client.Updates
	forward(notif("turn/started", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn-1"}}))
	if update := <-client.Updates; update.State != bridge.InteractionWorking || client.ActiveTurnID() != "turn-1" {
		t.Fatalf("turn start update=%+v turn=%q", update, client.ActiveTurnID())
	}
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "idle"}}))
	<-client.Updates
	forward(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn-1", "status": "completed"}}))
	if update := <-client.Updates; update.State != bridge.InteractionIdle || client.ActiveTurnID() != "" {
		t.Fatalf("turn completion update=%+v turn=%q", update, client.ActiveTurnID())
	}
}

func TestDelayedOldPromptReplyCannotResurrectCompletedTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := newFakeAppServer(t)
	endpoint, client, err := Proxy(ctx, server.wsURL())
	if err != nil {
		t.Fatal(err)
	}
	tui, _, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tui.CloseNow() }()
	upstream := server.acceptConn(t)
	defer func() { _ = upstream.CloseNow() }()
	serverSend(t, tui, envelope{ID: json.RawMessage(`7`), Method: "thread/start"})
	serverReadEnvelope(t, upstream)
	forward := func(env envelope) { serverSend(t, upstream, env); serverReadEnvelope(t, tui) }
	forward(envelope{ID: json.RawMessage(`7`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]string{"type": "idle"}}})})
	<-client.Updates
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	first := make(chan error, 1)
	go func() { first <- client.Instruct(short, "A") }()
	a := serverReadEnvelope(t, upstream)
	if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("A result=%v", err)
	}
	stop()
	forward(notif("turn/started", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "A"}}))
	forward(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "A", "status": "completed"}}))
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "idle"}}))
	second := make(chan error, 1)
	go func() { second <- client.Instruct(ctx, "B") }()
	b := serverReadEnvelope(t, upstream)
	serverSend(t, upstream, envelope{ID: b.ID, Result: mustJSON(map[string]any{"turn": map[string]string{"id": "B"}})})
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	forward(notif("turn/started", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "B"}}))
	forward(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "B", "status": "completed"}}))
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "idle"}}))
	serverSend(t, upstream, envelope{ID: a.ID, Result: mustJSON(map[string]any{"turn": map[string]string{"id": "A"}})})
	third := make(chan error, 1)
	go func() { third <- client.Instruct(ctx, "C") }()
	c := serverReadEnvelope(t, upstream)
	if c.Method != "turn/start" || client.ActiveTurnID() != "" {
		t.Fatalf("stale reply resurrected turn: %+v", c)
	}
	serverSend(t, upstream, envelope{ID: c.ID, Result: mustJSON(map[string]any{"turn": map[string]string{"id": "C"}})})
	if err := <-third; err != nil {
		t.Fatal(err)
	}
}

func TestCompletedTurnsRetireMissingRPCReplies(t *testing.T) {
	c := &ResponseClient{state: observerState{threadID: "owner"}, instructionResults: make(map[string]rpcResult)}
	for i := 0; i < 40; i++ {
		id := string(rune('a' + i))
		c.instructionResults[id] = rpcResult{method: "turn/start", generation: c.turnGeneration}
		c.observeActivityLocked(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]string{"id": id, "status": "completed"}}))
		if len(c.instructionResults) != 0 {
			t.Fatalf("turn %d retained %d RPCs", i, len(c.instructionResults))
		}
	}
}

func TestTurnCompletionBeforeRPCReplyPreservesLiveWaiter(t *testing.T) {
	for _, method := range []string{"turn/start", "turn/interrupt"} {
		t.Run(method, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			server := newFakeAppServer(t)
			endpoint, client, err := Proxy(ctx, server.wsURL())
			if err != nil {
				t.Fatal(err)
			}
			tui, _, err := websocket.Dial(ctx, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tui.CloseNow() }()
			upstream := server.acceptConn(t)
			defer func() { _ = upstream.CloseNow() }()
			serverSend(t, tui, envelope{ID: json.RawMessage(`7`), Method: "thread/start"})
			serverReadEnvelope(t, upstream)
			forward := func(env envelope) { serverSend(t, upstream, env); serverReadEnvelope(t, tui) }
			forward(envelope{ID: json.RawMessage(`7`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]string{"type": "idle"}}})})
			<-client.Updates
			if method == "turn/interrupt" {
				forward(notif("turn/started", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn-1"}}))
				forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "active"}}))
			}
			result := make(chan error, 1)
			if method == "turn/start" {
				go func() { result <- client.Instruct(ctx, "prompt") }()
			} else {
				go func() { result <- client.Interrupt(ctx, "turn-1") }()
			}
			request := serverReadEnvelope(t, upstream)
			if request.Method != method {
				t.Fatalf("request=%+v", request)
			}
			forward(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn-1", "status": "completed"}}))
			select {
			case err := <-result:
				t.Fatalf("waiter ended before provider RPC reply: %v", err)
			default:
			}
			providerResult := map[string]any{}
			if method == "turn/start" {
				providerResult["turn"] = map[string]string{"id": "turn-1"}
			}
			serverSend(t, upstream, envelope{ID: request.ID, Result: mustJSON(providerResult)})
			if err := <-result; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDelayedPromptReplyPublishesTurnAfterActiveStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := newFakeAppServer(t)
	endpoint, client, err := Proxy(ctx, server.wsURL())
	if err != nil {
		t.Fatal(err)
	}
	tui, _, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tui.CloseNow() }()
	upstream := server.acceptConn(t)
	defer func() { _ = upstream.CloseNow() }()
	serverSend(t, tui, envelope{ID: json.RawMessage(`7`), Method: "thread/start"})
	serverReadEnvelope(t, upstream)
	forward := func(env envelope) { serverSend(t, upstream, env); serverReadEnvelope(t, tui) }
	forward(envelope{ID: json.RawMessage(`7`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]string{"type": "idle"}}})})
	<-client.Updates
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	result := make(chan error, 1)
	go func() { result <- client.Instruct(short, "start") }()
	request := serverReadEnvelope(t, upstream)
	if err := <-result; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("result=%v", err)
	}
	stop()
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "active"}}))
	if update := <-client.Updates; update.State != bridge.InteractionWorking || client.ActiveTurnID() != "" {
		t.Fatalf("early status=%+v", update)
	}
	serverSend(t, upstream, envelope{ID: request.ID, Result: mustJSON(map[string]any{"turn": map[string]string{"id": "turn-1"}})})
	select {
	case update := <-client.Updates:
		if update.State != bridge.InteractionWorking || client.ActiveTurnID() != "turn-1" {
			t.Fatalf("late acknowledgement update=%+v", update)
		}
	case <-ctx.Done():
		t.Fatal("no turn update after late acknowledgement")
	}
	forward(notif("turn/started", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn-1"}}))
}

func TestOldInterruptErrorCannotClearNewTurnGuard(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server := newFakeAppServer(t)
	endpoint, client, err := Proxy(ctx, server.wsURL())
	if err != nil {
		t.Fatal(err)
	}
	tui, _, err := websocket.Dial(ctx, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tui.CloseNow() }()
	upstream := server.acceptConn(t)
	defer func() { _ = upstream.CloseNow() }()
	serverSend(t, tui, envelope{ID: json.RawMessage(`7`), Method: "thread/start"})
	serverReadEnvelope(t, upstream)
	forward := func(env envelope) { serverSend(t, upstream, env); serverReadEnvelope(t, tui) }
	forward(envelope{ID: json.RawMessage(`7`), Result: mustJSON(map[string]any{"thread": map[string]any{"id": "owner", "status": map[string]string{"type": "idle"}}})})
	<-client.Updates
	forward(notif("turn/started", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "A"}}))
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "active"}}))
	short, stop := context.WithTimeout(ctx, 30*time.Millisecond)
	first := make(chan error, 1)
	go func() { first <- client.Interrupt(short, "A") }()
	a := serverReadEnvelope(t, upstream)
	if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("A interrupt=%v", err)
	}
	stop()
	forward(notif("turn/completed", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "A", "status": "interrupted"}}))
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "idle"}}))
	forward(notif("turn/started", map[string]any{"threadId": "owner", "turn": map[string]string{"id": "B"}}))
	forward(notif(methodThreadStatusChanged, map[string]any{"threadId": "owner", "status": map[string]string{"type": "active"}}))
	second := make(chan error, 1)
	go func() { second <- client.Interrupt(ctx, "B") }()
	b := serverReadEnvelope(t, upstream)
	serverSend(t, upstream, envelope{ID: a.ID, Error: &rpcError{Code: -32602, Message: "late rejection"}})
	if err := client.Interrupt(ctx, "B"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
		t.Fatalf("B guard cleared by A error: %v", err)
	}
	serverSend(t, upstream, envelope{ID: b.ID, Result: mustJSON(map[string]any{})})
	if err := <-second; err != nil {
		t.Fatal(err)
	}
}
