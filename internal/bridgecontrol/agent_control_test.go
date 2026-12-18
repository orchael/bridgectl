package bridgecontrol

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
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

// Model a full TCP send buffer on the client side after the handshake. The
// server also leaves the replies unread while it sends the stop.
type blockedAgentReplyConn struct {
	net.Conn
	block   *atomic.Bool
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (c *blockedAgentReplyConn) Write(p []byte) (int, error) {
	if c.block.Load() {
		c.once.Do(func() { close(c.entered) })
		<-c.resume
	}
	return c.Conn.Write(p)
}

func TestAgentReadOverflowBackpressureDoesNotBlockStop(t *testing.T) {
	var block atomic.Bool
	org, install := uuid.NewString(), uuid.NewString()
	entered, resume, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { block.Store(false); close(resume) }) }
	defer unblock()
	done := make(chan struct{})
	fs := newFakeServer(t, nil, func(conn *websocket.Conn, _ int) {
		defer close(done)
		if _, err := serverReadEnvelope(conn); err != nil {
			t.Error(err)
			return
		}
		ack := helloAckPayload{OrganizationID: org, InstallationID: install, ProtocolVersion: ProtocolVersion, HeartbeatIntervalSeconds: 30}
		if err := serverWriteEnvelope(conn, msgHelloAck, "ack", ack); err != nil {
			t.Error(err)
			return
		}
		if _, err := serverReadEnvelope(conn); err != nil {
			t.Error(err)
			return
		}
		block.Store(true)
		read := agentReadRequest{ID: uuid.NewString(), Method: "GetAgentEvents", Deadline: time.Now().Add(4 * time.Second), Params: json.RawMessage(`{}`)}
		if err := serverWriteEnvelope(conn, "agent_control_read", read.ID, read); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-entered:
		case <-time.After(testTimeout):
			t.Error("saturated reply did not enter the blocked socket write")
			return
		}
		// More overflows must never add a writer waiter to the reader.
		read.ID = uuid.NewString()
		if err := serverWriteEnvelope(conn, "agent_control_read", read.ID, read); err != nil {
			t.Error(err)
			return
		}
		stop := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: install, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: read.Deadline}
		if err := serverWriteEnvelope(conn, "stop_session", stop.ID, stop); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-stopped:
		case <-time.After(2 * time.Second):
			t.Error("stop did not execute with replies backpressured")
		}
		unblock()
	})
	defer fs.Close()
	c := newTestClient(t, fs.wsURL(), "bri_valid", func() []SessionSnapshot { return nil })
	for i := 0; i < cap(c.agentReadSlots); i++ {
		c.agentReadSlots <- struct{}{}
	}
	dialer := &net.Dialer{}
	c.cfg.HTTPClient = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &blockedAgentReplyConn{Conn: conn, block: &block, entered: entered, resume: resume}, nil
	}}}
	c.cfg.CommandPath = t.TempDir()
	c.cfg.StopFunc = func(context.Context, StopRequest) error { close(stopped); return nil }
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer func() { unblock(); cancel(); c.stopStartWorkers(); c.workerWG.Wait() }()
	go func() { _ = c.connectAndServe(ctx) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("peer did not finish the backpressure test")
	}
}

func TestAgentReplyUsesShortWriteBudget(t *testing.T) {
	c := New(Config{})
	defer c.stopStartWorkers()
	for i := 0; i < cap(c.agentReadSlots); i++ {
		c.agentReadSlots <- struct{}{}
	}
	request := agentReadRequest{ID: uuid.NewString(), Method: "GetAgentEvents", Deadline: time.Now().Add(5 * time.Second)}
	finished := make(chan error, 1)
	c.scheduleAgentReply(context.Background(), c.agentReadSlots, request, c.agentRead, func(ctx context.Context, reply agentReadResponse) error {
		if reply.Code != "unavailable" || reply.ID != request.ID {
			t.Errorf("unexpected overflow reply: %+v", reply)
		}
		<-ctx.Done()
		finished <- ctx.Err()
		return ctx.Err()
	})
	select {
	case err := <-finished:
		if err != context.DeadlineExceeded {
			t.Fatalf("reply budget: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("overflow reply exceeded its write budget")
	}
}

func TestAgentPromptDispatchFencesAndCorrelation(t *testing.T) {
	session := uuid.NewString()
	request := agentReadRequest{ID: uuid.NewString(), Method: "SendAgentPrompt", Deadline: time.Now().Add(time.Second),
		Params: json.RawMessage(`{"sessionId":"` + session + `"}`)}
	calls := 0
	c := New(Config{CommandPath: t.TempDir(), AgentPromptFunc: func(ctx context.Context, raw json.RawMessage) (json.RawMessage, string) {
		calls++
		if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(request.Deadline) || string(raw) != string(request.Params) {
			t.Errorf("lost prompt params or deadline: %s %v", raw, deadline)
		}
		return json.RawMessage(`{"status":"provider_acknowledged","turnId":"turn-1"}`), ""
	}})
	defer c.stopStartWorkers()
	c.organizationID, c.installationID = uuid.NewString(), uuid.NewString()
	invalid := request
	invalid.Method = "InterruptTurn"
	if reply := c.agentPrompt(context.Background(), invalid); reply.Code != "invalid_request" {
		t.Fatalf("unexpected operation accepted: %+v", reply)
	}
	expired := request
	expired.Deadline = time.Now().Add(-time.Second)
	if reply := c.agentPrompt(context.Background(), expired); reply.Code != "deadline_exceeded" {
		t.Fatalf("expired prompt accepted: %+v", reply)
	}
	if reply := (&Client{}).agentPrompt(context.Background(), request); reply.Code != "unsupported" {
		t.Fatalf("unconfigured prompt transport: %+v", reply)
	}
	c.leaseMu.Lock()
	reply := c.agentPrompt(context.Background(), request)
	c.leaseMu.Unlock()
	if reply.Code != "unavailable" || calls != 0 {
		t.Fatalf("concurrent lease operation was bypassed: %+v", reply)
	}
	reply = c.agentPrompt(context.Background(), request)
	if reply.Code != "" || reply.ID != request.ID || reply.Method != request.Method ||
		!strings.Contains(string(reply.Result), "provider_acknowledged") || calls != 1 {
		t.Fatalf("correlated prompt reply: %+v", reply)
	}
	if err := c.reserveSessionExecution(c.organizationID, c.installationID, session, LeaseBinding{LeaseID: "lease"}); err != nil {
		t.Fatal(err)
	}
	if reply := c.agentPrompt(context.Background(), request); reply.Code != "unavailable" || calls != 1 {
		t.Fatalf("scoped session accepted ordinary prompt: %+v", reply)
	}
}

func TestAgentPromptSocketPreservesProviderAcknowledgement(t *testing.T) {
	finished := make(chan struct{})
	fs := newFakeServer(t, nil, func(conn *websocket.Conn, _ int) {
		defer close(finished)
		hello, _, err := serverHandshake(conn, 30)
		if err != nil || !strings.Contains(string(hello.Payload), `"agent_control_write_v1":true`) {
			t.Errorf("prompt transport negotiation: %v %s", err, hello.Payload)
			return
		}
		request := agentReadRequest{ID: uuid.NewString(), Method: "SendAgentPrompt", Deadline: time.Now().Add(2 * time.Second), Params: json.RawMessage(`{"sessionId":"` + uuid.NewString() + `"}`)}
		if err := serverWriteEnvelope(conn, "agent_control_prompt", request.ID, request); err != nil {
			t.Error(err)
			return
		}
		env, err := serverReadEnvelope(conn)
		var reply agentReadResponse
		if err != nil || env.Type != "agent_control_prompt_result" || json.Unmarshal(env.Payload, &reply) != nil ||
			reply.ID != request.ID || reply.Method != request.Method || reply.Code != "" ||
			!strings.Contains(string(reply.Result), "provider_acknowledged") || !strings.Contains(string(reply.Result), "turn-1") {
			t.Errorf("provider acknowledgement lost: %+v %v", env, err)
		}
	})
	defer fs.Close()
	c := newTestClient(t, fs.wsURL(), "bri_valid", func() []SessionSnapshot { return nil })
	c.cfg.CommandPath = t.TempDir()
	c.cfg.AgentPromptFunc = func(context.Context, json.RawMessage) (json.RawMessage, string) {
		return json.RawMessage(`{"status":"provider_acknowledged","turnId":"turn-1"}`), ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer func() { cancel(); c.stopStartWorkers(); c.workerWG.Wait() }()
	go func() { _ = c.connectAndServe(ctx) }()
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("prompt reply was not received")
	}
}
