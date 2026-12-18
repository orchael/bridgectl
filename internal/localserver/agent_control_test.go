package localserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/bridgecontrol"
	"github.com/orchael/bridgectl/internal/server"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAgentReadUsesTypedSessionRPC(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	config := filepath.Join(t.TempDir(), "bridge.yaml")
	if err := os.WriteFile(config, []byte("providers:\n  testprovider:\n    binary: cat\n    startup_probe: none\n"), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := Start(Config{StateDir: t.TempDir(), DBPath: filepath.Join(t.TempDir(), "sessions.db"), ConfigPath: config, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id := uuid.NewString()
	start := newRemoteStartFunc(srv.supervisor, srv.stateDir, testLogger(), "test", server.RateLimitConfig{}, nil, nil)
	if err := start(ctx, bridgecontrol.StartRequest{SessionID: id, Directory: home, Provider: "testprovider", ProjectID: "project"}); err != nil {
		t.Fatal(err)
	}
	promptID := uuid.NewString()
	store := srv.store.(*bridge.BoltSessionStore)
	prompt, _, err := store.ClaimAgentPrompt(bridge.AgentPrompt{
		SessionID: id, PromptID: promptID, TaskID: "task-1", IdempotencyKey: "key-1", Content: "test prompt",
	})
	if err != nil {
		t.Fatal(err)
	}
	prompt.Status = "delivered"
	if err := store.UpdateAgentPrompt(prompt); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.supervisor.AppendAgentEvent(bridge.AgentEvent{
		SessionID: id, Provider: "testprovider", Source: "provider", Type: "turn.completed",
		TaskID: "task-1", PromptID: promptID, TurnID: "turn-1",
	}); err != nil {
		t.Fatal(err)
	}
	rpc := server.New(srv.supervisor, nil, testLogger(), server.RateLimitConfig{}, "", nil, nil, "", "test")
	read := newAgentReadFunc(rpc, srv.supervisor)
	for _, tc := range []struct {
		name, method, raw, code, field, value string
	}{
		{name: "caps", method: "GetAgentCapabilities", raw: `{"sessionId":"` + id + `"}`, field: "capabilities"},
		{name: "events", method: "GetAgentEvents", raw: `{"sessionId":"` + id + `","afterSequence":"42","limit":16}`, field: "nextSequence", value: "1"},
		{name: "correlated prompt", method: "GetAgentPrompt", raw: `{"sessionId":"` + id + `","promptId":"` + promptID + `"}`, field: "taskId", value: "task-1"},
		{name: "correlated turn", method: "GetAgentTurnResult", raw: `{"sessionId":"` + id + `","turnId":"turn-1"}`, field: "promptId", value: promptID},
		{name: "bad selection", method: "GetAgentCapabilities", raw: `{}`, code: "invalid_request"},
		{name: "unknown session", method: "GetAgentCapabilities", raw: `{"sessionId":"` + uuid.NewString() + `"}`, code: "not_found"},
		{name: "extra field", method: "GetAgentCapabilities", raw: `{"sessionId":"` + id + `","extra":true}`, code: "invalid_request"},
		{name: "bad prompt JSON", method: "GetAgentPrompt", raw: `{"sessionId":"` + id + `","promptId":true}`, code: "invalid_request"},
		{name: "invalid prompt ID", method: "GetAgentPrompt", raw: `{"sessionId":"` + id + `","promptId":"not-a-uuid"}`, code: "invalid_request"},
		{name: "bad turn JSON", method: "GetAgentTurnResult", raw: `{"sessionId":"` + id + `","turnId":true}`, code: "invalid_request"},
		{name: "missing turn", method: "GetAgentTurnResult", raw: `{"sessionId":"` + id + `","turnId":"unknown"}`, code: "not_found"},
		{name: "zero page limit", method: "GetAgentEvents", raw: `{"sessionId":"` + id + `","limit":0}`, code: "invalid_request"},
		{name: "excessive page limit", method: "GetAgentEvents", raw: `{"sessionId":"` + id + `","limit":17}`, code: "invalid_request"},
		{name: "invalid pending request", method: "GetAgentPendingRequest", raw: `{"sessionId":"` + id + `","unexpected":true}`, code: "invalid_request"},
		{name: "provider has no pending request support", method: "GetAgentPendingRequest", raw: `{"sessionId":"` + id + `"}`, code: "unsupported"},
		{name: "mutation", method: "SendAgentPrompt", raw: `{"sessionId":"` + id + `"}`, code: "unsupported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, code := read(ctx, tc.method, json.RawMessage(tc.raw))
			if code != tc.code {
				t.Fatalf("code = %q, want %q (payload %s)", code, tc.code, payload)
			}
			if tc.code != "" {
				if payload != nil {
					t.Fatalf("unexpected payload: %s", payload)
				}
				return
			}
			var result map[string]any
			if err := json.Unmarshal(payload, &result); err != nil || result[tc.field] == nil ||
				(tc.value != "" && result[tc.field] != tc.value) {
				t.Fatalf("invalid %s response: %s (%v)", tc.field, payload, err)
			}
		})
	}
	cancelled, stop := context.WithCancel(ctx)
	stop()
	if payload, code := read(cancelled, "GetAgentCapabilities", json.RawMessage(`{"sessionId":"`+id+`"}`)); code != "deadline_exceeded" || payload != nil {
		t.Fatalf("cancelled read: %s %s", code, payload)
	}
	write := newAgentPromptFunc(rpc, srv.supervisor)
	deadline, _ := ctx.Deadline()
	request := func(session string, expires time.Time) json.RawMessage {
		raw, _ := json.Marshal(map[string]any{"sessionId": session, "promptId": uuid.NewString(), "taskId": "task-1",
			"idempotencyKey": uuid.NewString(), "content": "test prompt", "executionDeadline": expires.UTC()})
		return raw
	}
	for _, tc := range []struct {
		label string
		raw   json.RawMessage
		code  string
	}{
		{"missing deadline", json.RawMessage(`{}`), "invalid_request"},
		{"different deadline", request(id, deadline.Add(time.Millisecond)), "deadline_exceeded"},
		{"missing session", request(uuid.NewString(), deadline), "not_found"},
		{"provider without structured prompt support", request(id, deadline), "unsupported"},
	} {
		if raw, code := write(ctx, tc.raw); raw != nil || code != tc.code {
			t.Errorf("%s: payload %s, code %s", tc.label, raw, code)
		}
	}

	limited := server.New(srv.supervisor, nil, testLogger(),
		server.RateLimitConfig{GlobalRPS: 0.0001, GlobalBurst: 1}, "", nil, nil, "", "test")
	limitedRead := newAgentReadFunc(limited, srv.supervisor)
	raw := json.RawMessage(`{"sessionId":"` + id + `"}`)
	_, _ = limitedRead(ctx, "GetAgentCapabilities", raw)
	if payload, code := limitedRead(ctx, "GetAgentCapabilities", raw); code != "unavailable" || payload != nil {
		t.Fatalf("rate-limited read: %s %s", code, payload)
	}
}

func TestAgentRPCErrorCode(t *testing.T) {
	if got := agentRPCErrorCode(status.Error(codes.FailedPrecondition, "stale agent request")); got != "stale_request" {
		t.Fatalf("explicit stale request mapped to %s", got)
	}
	for code, want := range map[codes.Code]string{
		codes.InvalidArgument: "invalid_request", codes.Unimplemented: "unsupported", codes.AlreadyExists: "idempotency_conflict",
		codes.NotFound: "not_found", codes.DeadlineExceeded: "deadline_exceeded", codes.Canceled: "deadline_exceeded", codes.Internal: "unavailable", codes.FailedPrecondition: "unavailable",
	} {
		if got := agentRPCErrorCode(status.Error(code, "private error detail")); got != want {
			t.Errorf("%s = %s, want %s", code, got, want)
		}
	}
}
