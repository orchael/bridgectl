package bridgecontrol

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

func TestAgentReadDeadlineAndAllowlist(t *testing.T) {
	called := 0
	c := &Client{cfg: Config{AgentReadFunc: func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, string) {
		called++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("dispatch has no deadline")
		}
		return json.RawMessage(`{"sessionId":"s1","promptId":"p1","status":"delivery_unknown"}`), ""
	}}}
	request := agentReadRequest{
		ID: "5b644704-ae03-4d26-9bc2-d2335d52550c", Method: "GetAgentPrompt",
		Deadline: time.Now().Add(-time.Second), Params: json.RawMessage(`{"sessionId":"s1","promptId":"p1"}`),
	}
	if reply := c.agentRead(context.Background(), request); reply.Code != "deadline_exceeded" || called != 0 {
		t.Fatalf("expired dispatch: %+v, calls=%d", reply, called)
	}
	request.Deadline = time.Now().Add(time.Second)
	request.Method = "SendAgentPrompt"
	if reply := c.agentRead(context.Background(), request); reply.Code != "unsupported" || called != 0 {
		t.Fatalf("mutation dispatch: %+v, calls=%d", reply, called)
	}
	request.Method = "GetAgentPrompt"
	if reply := c.agentRead(context.Background(), request); reply.Code != "" || len(reply.Result) == 0 ||
		reply.ID != request.ID || reply.Method != request.Method || called != 1 {
		t.Fatalf("correlated dispatch: %+v, calls=%d", reply, called)
	}
}

func TestAgentReadRejections(t *testing.T) {
	request := agentReadRequest{ID: uuid.NewString(), Method: "GetAgentEvents",
		Deadline: time.Now().Add(time.Second), Params: json.RawMessage(`{}`)}
	for _, tc := range []struct {
		name   string
		change func(*agentReadRequest)
		code   string
	}{
		{"id", func(r *agentReadRequest) { r.ID = "invalid" }, "invalid_request"},
		{"empty", func(r *agentReadRequest) { r.Params = nil }, "invalid_request"},
		{"large", func(r *agentReadRequest) { r.Params = json.RawMessage(strings.Repeat(" ", 4097)) }, "invalid_request"},
		{"zero deadline", func(r *agentReadRequest) { r.Deadline = time.Time{} }, "invalid_request"},
		{"long deadline", func(r *agentReadRequest) { r.Deadline = time.Now().Add(time.Minute) }, "invalid_request"},
		{"oversized reply", func(*agentReadRequest) {}, "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := request
			tc.change(&req)
			c := New(Config{AgentReadFunc: func(context.Context, string, json.RawMessage) (json.RawMessage, string) {
				if tc.name != "oversized reply" {
					t.Fatal("invalid request reached callback")
				}
				return json.RawMessage(strings.Repeat(" ", 240*1024+1)), ""
			}})
			defer c.stopStartWorkers()
			if reply := c.agentRead(context.Background(), req); reply.Code != tc.code || reply.Result != nil {
				t.Fatalf("reply = %+v", reply)
			}
		})
	}
	if reply := (&Client{}).agentRead(context.Background(), request); reply.Code != "unsupported" {
		t.Fatalf("unconfigured callback: %+v", reply)
	}
}

func TestAgentReadSocketStaysResponsiveUnderContention(t *testing.T) {
	entered := make(chan context.Context, agentReadConcurrency)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	done := make(chan struct{})
	fs := newFakeServer(t, nil, func(conn *websocket.Conn, _ int) {
		defer close(done)
		hello, _, err := serverHandshake(conn, 30)
		if err != nil || !strings.Contains(string(hello.Payload), `"agent_control_read_v1":true`) {
			t.Errorf("missing negotiation: %+v %v", hello, err)
			return
		}
		request := agentReadRequest{Method: "GetAgentEvents", Deadline: time.Now().Add(2 * time.Second), Params: json.RawMessage(`{"sessionId":"blocked"}`)}
		for i := 0; i < agentReadConcurrency; i++ {
			request.ID = uuid.NewString()
			if err := serverWriteEnvelope(conn, "agent_control_read", request.ID, request); err != nil {
				t.Error(err)
				return
			}
			select {
			case <-entered:
			case <-time.After(testTimeout):
				t.Error("read did not enter worker")
				return
			}
		}
		request.ID = uuid.NewString()
		if err := serverWriteEnvelope(conn, "agent_control_read", request.ID, request); err != nil {
			t.Error(err)
			return
		}
		env, err := serverReadEnvelope(conn)
		var reply agentReadResponse
		if err != nil || env.Type != "agent_control_read_result" || json.Unmarshal(env.Payload, &reply) != nil ||
			reply.ID != request.ID || reply.Code != "unavailable" {
			t.Errorf("saturated read: %+v %v", env, err)
			return
		}
		stop := StopRequest{ID: uuid.NewString(), OrganizationID: "org-1", InstallationID: "install-1",
			UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: request.Deadline}
		if err := serverWriteEnvelope(conn, "stop_session", stop.ID, stop); err != nil {
			t.Error(err)
			return
		}
		env, err = serverReadEnvelope(conn)
		if err != nil || env.Type != "stop_session_result" {
			t.Errorf("independent stop blocked: %+v %v", env, err)
			return
		}
		env, err = serverReadEnvelope(conn)
		if err != nil || json.Unmarshal(env.Payload, &reply) != nil || reply.Code != "deadline_exceeded" {
			t.Errorf("missing deadline reply while lock held: %+v %v", env, err)
		}
	})
	defer fs.Close()
	c := newTestClient(t, fs.wsURL(), "bri_valid", func() []SessionSnapshot { return nil })
	c.cfg.AgentReadFunc = func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, string) {
		entered <- ctx
		<-release // Model a supervisor mutex that cannot be interrupted.
		return json.RawMessage(`{}`), ""
	}
	c.cfg.StopFunc = func(context.Context, StopRequest) error { return nil }
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer func() { unblock(); cancel(); c.stopStartWorkers(); c.workerWG.Wait() }()
	go func() { _ = c.connectAndServe(ctx) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("socket did not respond under read contention")
	}
}

func TestAgentReadCancelsOnSocketDisconnect(t *testing.T) {
	entered, cancelled := make(chan struct{}), make(chan struct{})
	fs := newFakeServer(t, nil, func(conn *websocket.Conn, _ int) {
		if _, _, err := serverHandshake(conn, 30); err != nil {
			t.Error(err)
			return
		}
		request := agentReadRequest{ID: uuid.NewString(), Method: "GetAgentPrompt",
			Deadline: time.Now().Add(8 * time.Second), Params: json.RawMessage(`{}`)}
		if err := serverWriteEnvelope(conn, "agent_control_read", request.ID, request); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-entered:
		case <-time.After(testTimeout):
			t.Error("read did not start")
		}
		_ = conn.CloseNow()
	})
	defer fs.Close()
	c := newTestClient(t, fs.wsURL(), "bri_valid", func() []SessionSnapshot { return nil })
	c.cfg.AgentReadFunc = func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, string) {
		close(entered)
		<-ctx.Done()
		if ctx.Err() != context.Canceled {
			t.Errorf("read context: %v", ctx.Err())
		}
		close(cancelled)
		return nil, "unavailable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer func() { cancel(); c.stopStartWorkers(); c.workerWG.Wait() }()
	_ = c.connectAndServe(ctx)
	select {
	case <-cancelled:
	case <-ctx.Done():
		t.Fatal("disconnect failed to cancel read")
	}
}
