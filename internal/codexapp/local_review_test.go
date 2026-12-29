package codexapp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/orchael/bridgectl/internal/bridge"
)

func TestConsoleReviewBoundary(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	c, p := fixtureEnvironment()
	fixtureCapture(c, p)
	r, err := c.LocalReview("session")
	if err != nil || r.Parameters == "" || !strings.Contains(r.Parameters, p.Command) {
		t.Fatal("missing native review", err)
	}
	d := c.GetPendingRequest()
	if d == nil || d.ReasonCode != "experimental_disabled" || len(d.AvailableDecisions) != 0 || d.Digest == r.Digest {
		t.Fatal("remote authority leaked")
	}
	if c.DecideExact(t.Context(), r.RequestID, r.Revision, r.Digest, "approve_once") == nil || c.Decide(t.Context(), r.RequestID, "accept") == nil {
		t.Fatal("remote dispatch")
	}
	for name, mutate := range map[string]func(*bridge.LocalReview){
		"session":  func(r *bridge.LocalReview) { r.SessionID = "other" },
		"turn":     func(r *bridge.LocalReview) { r.TurnID = "other" },
		"request":  func(r *bridge.LocalReview) { r.RequestID = "other" },
		"revision": func(r *bridge.LocalReview) { r.Revision++ },
		"digest":   func(r *bridge.LocalReview) { r.Digest = d.Digest },
		"body":     func(r *bridge.LocalReview) { r.Parameters = "{}" },
		"rpc":      func(r *bridge.LocalReview) { r.ProviderRequestID = "5" },
	} {
		t.Run(name, func(t *testing.T) {
			bad := r
			mutate(&bad)
			if c.ResolveLocal(t.Context(), bad, "approve_once") == nil {
				t.Fatal("mismatch accepted")
			}
		})
	}
	if c.ResolveLocal(t.Context(), r, "acceptForSession") == nil {
		t.Fatal("persistent decision")
	}
	fixtureCapture(c, p)
	if c.ResolveLocal(t.Context(), r, "reject") == nil {
		t.Fatal("replacement reused review")
	}
}

func TestConsoleReviewUnsafe(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	for name, change := range map[string]func(*ResponseClient, *commandApprovalParams){
		"peer":       func(c *ResponseClient, _ *commandApprovalParams) { c.peer.live = func() bool { return false } },
		"owner":      func(c *ResponseClient, _ *commandApprovalParams) { c.acknowledged = nil },
		"scope":      func(_ *ResponseClient, p *commandApprovalParams) { p.Permissions = json.RawMessage("{}") },
		"secret":     func(_ *ResponseClient, p *commandApprovalParams) { p.Command += " TOKEN=synthetic-secret" },
		"redacted":   func(_ *ResponseClient, p *commandApprovalParams) { p.Reason = "[REDACTED]" },
		"remote":     func(_ *ResponseClient, p *commandApprovalParams) { p.EnvironmentID = mustJSON("remote") },
		"missing":    func(_ *ResponseClient, p *commandApprovalParams) { p.StartedAtMs = nil },
		"disconnect": func(c *ResponseClient, _ *commandApprovalParams) { c.closed = true },
		"journal":    func(c *ResponseClient, _ *commandApprovalParams) { c.journalFailed = true },
		"reconnect":  func(c *ResponseClient, _ *commandApprovalParams) { c.conn = new(websocket.Conn) },
		"interrupt":  func(c *ResponseClient, _ *commandApprovalParams) { c.interruptInFlight = true },
	} {
		t.Run(name, func(t *testing.T) {
			c, p := fixtureEnvironment()
			change(c, &p)
			fixtureCapture(c, p)
			r, _ := c.LocalReview("session")
			if r.Parameters != "" || c.ResolveLocal(t.Context(), r, "approve_once") == nil {
				t.Fatal("unsafe action")
			}
		})
	}
	c, _ := fixtureEnvironment()
	c.directPendingLocked(envelope{Method: "mcpServer/elicitation/request", ID: mustJSON(43)})
	r, err := c.LocalReview("session")
	if err != nil || r.Parameters != "" || r.TurnID != "turn" || c.ResolveLocal(t.Context(), r, "reject") == nil {
		t.Fatal("expected only turn cancellation")
	}
}

func TestConsoleReviewBeforeAcknowledgement(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	c, p := fixtureEnvironment()
	fixtureAwaitTurn(c)
	fixtureCapture(c, p)
	if _, err := c.LocalReview("session"); err == nil {
		t.Fatal("early request actionable")
	}
	c.directRPCResultLocked(fixtureTurnReply(), make(chan bridge.Interaction, 3))
	if r, err := c.LocalReview("session"); err != nil || r.Parameters == "" {
		t.Fatal("missing correlated review", err)
	}
}

// Hosted integration exercises the adapter's actual one-shot WebSocket writer.
func TestConsoleProviderIntegration(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	for decision, want := range map[string]string{"approve_once": "accept", "reject": "cancel"} {
		t.Run(decision, func(t *testing.T) {
			fs := newFakeAppServer(t)
			ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
			defer cancel()
			conn, _, err := websocket.Dial(ctx, fs.wsURL(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.CloseNow() }()
			peer := fs.acceptConn(t)
			defer func() { _ = peer.CloseNow() }()
			c, p := fixtureEnvironment()
			c.conn = conn
			fixtureOwner(c)
			p.AvailableDecisions = []json.RawMessage{mustJSON("accept"), mustJSON("cancel")}
			fixtureCapture(c, p)
			r, err := c.LocalReview("session")
			if err != nil {
				t.Fatal(err)
			}
			foreign := p
			foreign.ThreadID = "unrelated"
			for _, method := range []string{methodItemCommandExecApproval, methodItemToolRequestUserInput, "mcpServer/elicitation/request"} {
				c.directPendingLocked(envelope{Method: method, ID: mustJSON(55), Params: mustJSON(foreign)})
				if current, e := c.LocalReview("session"); e != nil || current != r {
					t.Fatal("foreign thread erased review")
				}
			}
			var events []bridge.AgentEvent
			c.eventSink = func(e bridge.AgentEvent) error { events = append(events, e); return nil }
			results := make(chan error, 2)
			for range 2 {
				go func() { results <- c.ResolveLocal(ctx, r, decision) }()
			}
			first, second := <-results, <-results
			if (first == nil) == (second == nil) {
				t.Fatal("expected one winner")
			}
			got := serverReadEnvelope(t, peer)
			if string(got.ID) != "42" || string(got.Result) != string(mustJSON(map[string]string{"decision": want})) || len(events) != 0 {
				t.Fatal("wrong response or premature ack")
			}
			for _, id := range []int{99, 42} {
				c.directPendingLocked(envelope{Method: "serverRequest/resolved", Params: mustJSON(map[string]any{"threadId": "owner", "requestId": id})})
				if id == 99 && len(events) != 0 {
					t.Fatal("foreign ack")
				}
			}
			if len(events) != 2 || events[0].Type != "response.acknowledged" || events[0].RequestID != r.RequestID || events[0].TurnID != r.TurnID {
				t.Fatal("missing correlated ack")
			}
			// A resolved request has no authority, but must not disable the
			// next turn's cancellation-only fallback.
			c.turnGeneration++
			c.turnID = "next"
			c.recordTurnLocked(rpcResult{method: "turn/start", owner: c.conn, threadID: c.state.threadID, generation: c.turnGeneration, taskID: "task", promptID: "prompt"}, "next")
			c.directPendingLocked(envelope{Method: "mcpServer/elicitation/request", ID: mustJSON(43)})
			later, e := c.LocalReview("session")
			if e != nil || later.TurnID != "next" || later.Parameters != "" {
				t.Fatal("previous answer blocked cancellation")
			}
			p.TurnID = "next"
			fixtureCapture(c, p)
			if fresh, _ := c.LocalReview("session"); fresh.Parameters != "" {
				t.Fatal("replayed RPC")
			}
		})
	}
}

func TestConsoleReviewCancellationFence(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	c, p := fixtureEnvironment()
	r, err := c.LocalReview("session")
	if err != nil || r.Parameters != "" {
		t.Fatal("missing turn cancellation")
	}
	c.state.status.ActiveFlags = nil
	if c.ResolveLocal(t.Context(), r, "cancel_turn") == nil {
		t.Fatal("no longer waiting")
	}
	c.state.status.ActiveFlags = []string{activeFlagWaitingOnApproval}
	fixtureCapture(c, p)
	if c.ResolveLocal(t.Context(), r, "cancel_turn") == nil {
		t.Fatal("request changed")
	}
}

func TestConsoleReviewLateReceipt(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	for _, completed := range []bool{true, false} {
		c, p := fixtureEnvironment()
		fixtureCapture(c, p)
		first, err := c.LocalReview("session")
		if err != nil || first.Parameters == "" {
			t.Fatal("missing first request")
		}
		if !c.markRemoteAnswered() {
			t.Fatal("missing claim")
		}
		c.submitted, c.remoteSubmitted = true, true
		c.rememberReceiptLocked("approval.approved", true)
		if completed {
			c.observeActivityLocked(envelope{Method: "turn/completed", Params: mustJSON(map[string]any{"threadId": "owner", "turn": map[string]string{"id": "turn", "status": "completed"}})})
			if c.acknowledged != nil {
				t.Fatal("owner not retired")
			}
		} else {
			p.ItemID = "second"
			e := envelope{Method: methodItemCommandExecApproval, ID: mustJSON(43), Params: mustJSON(p)}
			c.state.pending = approvalPending(e, p)
			c.directPendingLocked(e)
			if r, e := c.LocalReview("session"); e != nil || r.Parameters == "" || r.RequestID == first.RequestID {
				t.Fatal("replacement blocked")
			}
		}
		var events []bridge.AgentEvent
		c.eventSink = func(e bridge.AgentEvent) error { events = append(events, e); return nil }
		resolved := envelope{Method: "serverRequest/resolved", Params: mustJSON(map[string]any{"threadId": "owner", "requestId": 42})}
		c.directPendingLocked(resolved)
		c.directPendingLocked(resolved)
		if len(events) != 2 || events[0].RequestID != first.RequestID || events[0].TurnID != first.TurnID || events[0].TaskID != first.TaskID || events[0].PromptID != first.PromptID {
			t.Fatal("receipt lost or misattributed")
		}
		if !completed {
			if r, e := c.LocalReview("session"); e != nil || r.ProviderRequestID != "43" {
				t.Fatal("late receipt cleared replacement")
			}
		}
	}
}

func TestConsoleReviewForeignThread(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	c, p := fixtureEnvironment()
	fixtureCapture(c, p)
	before, err := c.LocalReview("session")
	if err != nil || before.Parameters == "" {
		t.Fatal("missing initial review")
	}
	p.ThreadID = "foreign"
	frame := envelope{Method: methodItemCommandExecApproval, ID: mustJSON(43), Params: mustJSON(p)}
	if !c.foreignRequestLocked(frame) {
		t.Fatal("foreign request passed reader filter")
	}
	c.directPendingLocked(frame)
	if after, e := c.LocalReview("session"); e != nil || after != before {
		t.Fatal("foreign request replaced review")
	}
}
