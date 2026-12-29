package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/orchael/bridgectl/internal/bridge"
)

func fixtureOwner(c *ResponseClient) {
	c.sessionID = "session"
	c.receipts = make(map[receiptKey]directReceipt)
	c.peer = peerProof{live: func() bool { return true }}
	c.turnID, c.activeTaskID, c.activePromptID = "turn", "task", "prompt"
	c.recordTurnLocked(rpcResult{method: "turn/start", owner: c.conn, threadID: c.state.threadID, generation: c.turnGeneration, taskID: "task", promptID: "prompt"}, "turn")
}

func fixtureEnvironment() (*ResponseClient, commandApprovalParams) {
	c := &ResponseClient{conn: new(websocket.Conn), state: observerState{threadID: "owner", status: threadStatusPayload{Type: threadStatusActive, ActiveFlags: []string{activeFlagWaitingOnApproval}}}}
	fixtureOwner(c)
	return c, commandApprovalParams{ThreadID: "owner", TurnID: "turn", ItemID: "item", Command: "printf " + strings.Repeat("x", 286), Cwd: "/synthetic", EnvironmentID: mustJSON("local"), StartedAtMs: mustJSON(1798416000000)}
}

func fixtureCapture(c *ResponseClient, p commandApprovalParams) envelope {
	e := envelope{Method: methodItemCommandExecApproval, ID: mustJSON(42), Params: mustJSON(p)}
	c.state.pending = approvalPending(e, p)
	c.directPendingLocked(e)
	return e
}

func TestLocalEnvironmentProof(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	c, p := fixtureEnvironment()
	e := fixtureCapture(c, p)
	d := c.GetPendingRequest()
	if d == nil || d.Digest == requestDigest(e) || !strings.Contains(d.PermissionScope, `"executionEnvironment":"verified local Codex 0.174.0"`) ||
		strings.Contains(d.PermissionScope, "environmentId") || len(d.AvailableDecisions) != 2 || c.approval {
		t.Fatal("expected exact-only bound local review")
	}
	for _, bad := range []string{"acceptForSession", "acceptWithExecpolicyAmendment", "approve_session"} {
		if err := c.DecideExact(context.Background(), d.ID, d.Revision, d.Digest, bad); !errors.Is(err, bridge.ErrInvalidResponse) {
			t.Fatal("unsupported decision offered")
		}
	}
	fixtureCapture(c, p)
	if c.pendingDetail.Digest == d.Digest {
		t.Fatal("replacement reused digest")
	}
	if err := c.DecideExact(context.Background(), d.ID, d.Revision, d.Digest, "approve_once"); !errors.Is(err, bridge.ErrStaleAgentRequest) {
		t.Fatal("replacement accepted old decision")
	}
}

func TestEnvironmentDenied(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	for name, mutate := range map[string]func(*ResponseClient, *commandApprovalParams){
		"flag":      func(*ResponseClient, *commandApprovalParams) {},
		"unknown":   func(_ *ResponseClient, p *commandApprovalParams) { p.EnvironmentID = mustJSON("private-marker") },
		"alternate": func(_ *ResponseClient, p *commandApprovalParams) { p.EnvironmentID = mustJSON("remote") },
		"case":      func(_ *ResponseClient, p *commandApprovalParams) { p.EnvironmentID = mustJSON("LOCAL") },
		"missing":   func(_ *ResponseClient, p *commandApprovalParams) { p.EnvironmentID = nil },
		"null":      func(_ *ResponseClient, p *commandApprovalParams) { p.EnvironmentID = mustJSON(nil) },
		"version": func(c *ResponseClient, _ *commandApprovalParams) {
			c.peer = peerProof{reason: "executor_version_unverified"}
		},
		"no ack":            func(c *ResponseClient, _ *commandApprovalParams) { c.acknowledged = nil },
		"unverified":        func(c *ResponseClient, _ *commandApprovalParams) { c.peer = peerProof{} },
		"stale turn":        func(_ *ResponseClient, p *commandApprovalParams) { p.TurnID = "prior" },
		"missing timestamp": func(_ *ResponseClient, p *commandApprovalParams) { p.StartedAtMs = nil },
		"callback":          func(_ *ResponseClient, p *commandApprovalParams) { p.ApprovalID = mustJSON("callback") },
		"network": func(_ *ResponseClient, p *commandApprovalParams) {
			p.Network = json.RawMessage(`{"host":"example.org","protocol":"https"}`)
		},
		"persistent only": func(_ *ResponseClient, p *commandApprovalParams) {
			p.AvailableDecisions = []json.RawMessage{mustJSON("acceptForSession")}
		},
		"extra permissions": func(_ *ResponseClient, p *commandApprovalParams) { p.Permissions = json.RawMessage(`{}`) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
			c, p := fixtureEnvironment()
			if name == "flag" {
				t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
			}
			mutate(c, &p)
			fixtureCapture(c, p)
			d := c.GetPendingRequest()
			if d == nil || d.ReasonCode == "" || len(d.AvailableDecisions) != 0 || c.exactApproval || c.approval || strings.Contains(d.PermissionScope+d.ReasonCode, "private-marker") {
				t.Fatal("unsafe environment not denied")
			}
		})
	}
}

func TestLocalReviewExpires(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	for name, mutate := range map[string]func(*ResponseClient){
		"no approval status": func(c *ResponseClient) { c.state.status.ActiveFlags = nil },
		"owner":              func(c *ResponseClient) { c.conn = new(websocket.Conn) },
		"reconnect":          func(c *ResponseClient) { fixtureOwner(c) },
		"generation":         func(c *ResponseClient) { c.turnGeneration++ },
		"thread":             func(c *ResponseClient) { c.state.threadID = "other" },
		"turn":               func(c *ResponseClient) { c.turnID = "other" },
		"session":            func(c *ResponseClient) { c.sessionID = "other" },
		"prompt":             func(c *ResponseClient) { c.activePromptID = "other" },
		"task":               func(c *ResponseClient) { c.activeTaskID = "other" },
		"scope":              func(c *ResponseClient) { c.pendingDetail.PermissionScope = "{}" },
		"command":            func(c *ResponseClient) { c.pendingDetail.Command = "other" },
		"cwd":                func(c *ResponseClient) { c.pendingDetail.WorkingDirectory = "/other" },
		"rpc":                func(c *ResponseClient) { c.requestID = mustJSON(90) },
		"peer exit":          func(c *ResponseClient) { c.peer.live = func() bool { return false } },
	} {
		t.Run(name, func(t *testing.T) {
			c, p := fixtureEnvironment()
			fixtureCapture(c, p)
			d := c.GetPendingRequest()
			if d == nil || len(d.AvailableDecisions) != 2 {
				t.Fatal("fixture unavailable")
			}
			mutate(c)
			if c.GetPendingRequest() != nil {
				t.Fatal("stale read")
			}
			for _, decision := range []string{"approve_once", "reject"} {
				if err := c.DecideExact(context.Background(), d.ID, d.Revision, d.Digest, decision); !errors.Is(err, bridge.ErrStaleAgentRequest) {
					t.Fatal("stale decision")
				}
			}
		})
	}
}

func TestPeerTurnMustBeCorrelated(t *testing.T) {
	c, _ := fixtureEnvironment()
	c.acknowledged = nil
	valid := rpcResult{method: "turn/start", owner: c.conn, threadID: "owner", taskID: "task", promptID: "prompt"}
	for _, change := range []func(*rpcResult){
		func(p *rpcResult) { p.owner = new(websocket.Conn) },
		func(p *rpcResult) { p.generation++ },
		func(p *rpcResult) { p.threadID = "another" },
		func(p *rpcResult) { p.taskID = "" },
		func(p *rpcResult) { p.promptID = "" },
		func(p *rpcResult) { p.method = "turn/interrupt" },
	} {
		bad := valid
		change(&bad)
		c.recordTurnLocked(bad, "turn")
		if c.acknowledged != nil {
			t.Fatal("mismatched RPC established owner")
		}
	}
	c.recordTurnLocked(valid, "prior")
	if c.acknowledged != nil {
		t.Fatal("non-current turn established owner")
	}
}

func fixtureAwaitTurn(c *ResponseClient) {
	c.acknowledged = nil
	c.instructionResults = map[string]rpcResult{`"bridgectl-synthetic"`: {method: "turn/start", owner: c.conn, threadID: c.state.threadID, generation: c.turnGeneration, taskID: "task", promptID: "prompt"}}
}
func fixtureTurnReply() envelope {
	return envelope{ID: mustJSON("bridgectl-synthetic"), Result: json.RawMessage(`{"turn":{"id":"turn"}}`)}
}

func TestDirectApprovalBeforeAck(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	for _, name := range []string{"matching", "changed scope", "other turn", "different generation", "replaced owner", "submitted"} {
		t.Run(name, func(t *testing.T) {
			c, p := fixtureEnvironment()
			fixtureAwaitTurn(c)
			fixtureCapture(c, p)
			early := c.GetPendingRequest()
			if early == nil || early.ReasonCode != "executor_turn_unverified" || len(early.AvailableDecisions) != 0 {
				t.Fatal("early review actionable")
			}
			reply := fixtureTurnReply()
			switch name {
			case "changed scope":
				c.pendingDetail.PermissionScope = "{}"
			case "other turn":
				reply.Result = json.RawMessage(`{"turn":{"id":"other"}}`)
			case "different generation":
				c.turnGeneration++
			case "replaced owner":
				c.conn = new(websocket.Conn)
			case "submitted":
				c.submitted = true
			}
			c.directRPCResultLocked(reply, make(chan bridge.Interaction, 3))
			d := c.GetPendingRequest()
			if name == "matching" {
				if d == nil || len(d.AvailableDecisions) != 2 || d.Digest == early.Digest || d.ID != early.ID || c.GetPendingRequest().Digest != d.Digest {
					t.Fatal("late acknowledgement did not bind stable review")
				}
			} else if d != nil && len(d.AvailableDecisions) > 0 {
				t.Fatal("stale approval revived")
			}
		})
	}
}

func TestBoundPolicyOptionIsDisplayOnly(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "1")
	for name, raw := range map[string]string{
		"matching": `{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf","x"]}}`,
		"changed":  `{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf","other"]}}`,
		"extra":    `{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["printf","x"],"hidden":true}}`,
		"network":  `{"applyNetworkPolicyAmendment":{}}`,
		"null":     `{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":[null]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, p := fixtureEnvironment()
			p.ProposedAmendment = json.RawMessage(`["printf","x"]`)
			p.AvailableDecisions = []json.RawMessage{mustJSON("accept"), json.RawMessage(raw), mustJSON("cancel")}
			fixtureCapture(c, p)
			d := c.GetPendingRequest()
			if d == nil {
				t.Fatal("missing detail")
			}
			if name == "matching" {
				if strings.Join(d.AvailableDecisions, ",") != "approve_once,reject" {
					t.Fatal("wrong decision list")
				}
			} else if len(d.AvailableDecisions) != 0 || d.ReasonCode != "provider_decision_unavailable" {
				t.Fatal("invalid policy option")
			}
		})
	}
}
