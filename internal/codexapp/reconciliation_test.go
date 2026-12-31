package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestLargeNativeReviewAndResolution(t *testing.T) {
	t.Setenv(verifiedReviewEnv, "1")
	c, p := fixtureEnvironment()
	p.Command = strings.Repeat("printf 'λ界 <>&'\n", 260)
	p.CommandActions = mustJSON([]map[string]string{{"type": "unknown", "command": p.Command}})
	p.ProposedAmendment = mustJSON([]string{"bash", "-lc", p.Command})
	var events []bridge.AgentEvent
	c.eventSink = func(e bridge.AgentEvent) error { events = append(events, e); return nil }
	frame := fixtureCapture(c, p)
	d := c.GetPendingRequest()
	if d == nil || d.Command != p.Command || len(d.PermissionScope) <= 8192 || len(d.AvailableDecisions) != 2 || c.approval || d.Digest != c.GetPendingRequest().Digest {
		t.Fatalf("incomplete native review: reason=%s", c.approvalReason)
	}
	for _, bad := range []struct {
		id     string
		rev    uint64
		digest string
	}{{d.ID, 2, d.Digest}, {d.ID, 1, strings.Repeat("0", 64)}, {"other", 1, d.Digest}} {
		if !errors.Is(c.DecideExact(context.Background(), bad.id, bad.rev, bad.digest, "approve_once"), bridge.ErrStaleAgentRequest) {
			t.Fatal("accepted altered binding")
		}
	}
	if !c.markRemoteAnswered() {
		t.Fatal("claim")
	}
	c.submitted = true
	c.rememberReceiptLocked("approval.approved", false)
	resolve := envelope{Method: "serverRequest/resolved", Params: mustJSON(map[string]any{"threadId": "owner", "requestId": 42})}
	if !c.directPendingLocked(resolve) || c.state.pending != nil || c.GetPendingRequest() != nil || len(events) != 2 || events[0].Type != "response.acknowledged" || events[0].RequestID != d.ID {
		t.Fatal("acknowledgement did not retire exact request")
	}
	failed := envelope{Method: "item/completed", Params: json.RawMessage(`{"threadId":"owner","turnId":"turn","item":{"id":"item","type":"commandExecution","status":"failed","exitCode":1,"text":"private-output"}}`)}
	c.observeActivityLocked(failed)
	if len(events) != 3 || events[2].Type != "tool.failed" || strings.Contains(string(mustJSON(events)), "private-output") {
		t.Fatal("failure event missing or leaked data")
	}
	p.ItemID = "second"
	p.Command = "printf next"
	p.CommandActions = nil
	p.ProposedAmendment = nil
	next := envelope{ID: mustJSON(43), Method: frame.Method, Params: mustJSON(p)}
	snapshot, emit := handleMessage(&c.state, next, nil)
	c.directPendingLocked(next)
	after := c.GetPendingRequest()
	if !emit || after == nil || after.ID == d.ID || after.Command != p.Command || snapshot.Pending.ID != after.ID || len(after.AvailableDecisions) != 2 {
		t.Fatal("new request not projected")
	}
	if c.directPendingLocked(resolve) || !c.replayedRequestLocked(frame) || c.GetPendingRequest().Digest != after.Digest || len(events) != 3 {
		t.Fatal("stale ack/replay changed next request")
	}
	if !c.directPendingLocked(envelope{Method: "turn/completed", Params: json.RawMessage(`{"threadId":"owner","turn":{"id":"turn","status":"interrupted"}}`)}) || c.state.pending != nil || len(events) != 3 {
		t.Fatal("interrupt did not clear locally without ack")
	}
}

func TestLocalResolutionIsNotRemoteAcknowledgement(t *testing.T) {
	c, p := fixtureEnvironment()
	fixtureCapture(c, p)
	c.submitted = true
	c.eventSink = func(bridge.AgentEvent) error { t.Fatal("local decline manufactured a receipt"); return nil }
	for _, params := range []string{`{"threadId":"foreign","requestId":42}`, `{"threadId":"owner","requestId":43}`, `{"threadId":"owner","requestId":43,"requestId":42}`} {
		if c.directPendingLocked(envelope{Method: "serverRequest/resolved", Params: json.RawMessage(params)}) || c.state.pending == nil {
			t.Fatal("mismatched resolution")
		}
	}
	if !c.directPendingLocked(envelope{Method: "serverRequest/resolved", Params: json.RawMessage(`{"threadId":"owner","requestId":42}`)}) || c.state.pending != nil {
		t.Fatal("local decision remained pending")
	}
}

func TestManualOriginRequiresVerifiedTUIRoundTrip(t *testing.T) {
	t.Setenv(verifiedReviewEnv, "1")
	c, p := fixtureEnvironment()
	c.acknowledged = nil
	c.turnID, c.activeTaskID, c.activePromptID = "", "", ""
	if c.ManualOrigin("session", "", "") != nil {
		t.Fatal("blank correlation fabricated origin")
	}
	c.manualStartLocked(envelope{Method: "turn/start", ID: mustJSON(7), Params: json.RawMessage(`{"threadId":"owner"}`)})
	c.manualResultLocked(envelope{ID: mustJSON(7), Result: json.RawMessage(`{"turn":{"id":"turn"}}`)})
	c.turnID = "turn"
	frame := fixtureCapture(c, p)
	c.observeManualFrameLocked(frame, p)
	d := c.GetPendingRequest()
	if d == nil || d.TaskID != "" || d.PromptID != "" || len(d.AvailableDecisions) > 0 || c.exactApproval || c.acknowledged != nil {
		t.Fatal("manual origin granted control")
	}
	origin := c.ManualOrigin("session", d.ID, d.Digest)
	if origin == nil || !origin.Verified || origin.TurnID != "turn" || c.ManualOrigin("other", d.ID, d.Digest) != nil || c.ManualOrigin("session", d.ID, "changed") != nil {
		t.Fatal("manual binding mismatch")
	}
	c.peer.live = func() bool { return false }
	if c.ManualOrigin("session", d.ID, d.Digest) != nil {
		t.Fatal("accepted stale peer")
	}
	c.peer.live = func() bool { return true }
	end := envelope{Method: "turn/completed", Params: json.RawMessage(`{"threadId":"owner","turn":{"id":"turn","status":"completed"}}`)}
	c.observeActivityLocked(end)
	c.retirePendingLocked(end)
	c.state.status = threadStatusPayload{Type: threadStatusIdle}
	if idle := c.ManualOrigin("session", "", ""); idle == nil || idle.SessionGeneration != origin.SessionGeneration || idle.TurnID != "" {
		t.Fatal("idle lineage lost")
	}
}

func TestManualApprovalBeforeStartResult(t *testing.T) {
	t.Setenv(verifiedReviewEnv, "1")
	for _, tc := range []struct {
		name, turn    string
		replace, want bool
	}{
		{"matching", "turn", false, true},
		{"different turn", "other", false, false},
		{"superseded", "turn", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, p := fixtureEnvironment()
			c.acknowledged = nil
			c.turnID, c.activeTaskID, c.activePromptID = "", "", ""
			c.manualStartLocked(envelope{Method: "turn/start", ID: mustJSON(7), Params: json.RawMessage(`{"threadId":"owner"}`)})
			frame := fixtureCapture(c, p)
			c.observeManualFrameLocked(frame, p)
			d := c.GetPendingRequest()
			if d == nil || c.ManualOrigin("session", d.ID, d.Digest) != nil {
				t.Fatal("expected unconfirmed callback")
			}
			if tc.replace {
				p.Command = "printf changed"
				fixtureCapture(c, p)
				d = c.GetPendingRequest()
			}
			c.manualResultLocked(envelope{ID: mustJSON(7), Result: mustJSON(map[string]any{"turn": map[string]string{"id": tc.turn}})})
			c.turnID = "turn"
			if (c.ManualOrigin("session", d.ID, d.Digest) != nil) != tc.want || c.exactApproval || c.acknowledged != nil ||
				len(d.AvailableDecisions) != 0 || d.PromptID != "" || d.TaskID != "" {
				t.Fatal("incorrect manual evidence or mutation authority")
			}
		})
	}
}

func TestOverlappingApprovalReceiptKeepsNewCallback(t *testing.T) {
	t.Setenv(verifiedReviewEnv, "1")
	c, p := fixtureEnvironment()
	var events []bridge.AgentEvent
	c.eventSink = func(e bridge.AgentEvent) error { events = append(events, e); return nil }
	fixtureCapture(c, p)
	old := c.GetPendingRequest()
	if !c.markRemoteAnswered() {
		t.Fatal("first claim")
	}
	c.submitted = true
	c.rememberReceiptLocked("approval.approved", false)
	p.ItemID = "next"
	p.Command = "printf next"
	next := envelope{Method: methodItemCommandExecApproval, ID: mustJSON(43), Params: mustJSON(p)}
	snapshot, emit := handleMessage(&c.state, next, nil)
	c.directPendingLocked(next)
	d := c.GetPendingRequest()
	if d == nil || !emit || snapshot.Pending.ID != d.ID || d.ID == old.ID {
		t.Fatal("second projection missing")
	}
	resolution := envelope{Method: "serverRequest/resolved", Params: json.RawMessage(`{"threadId":"owner","requestId":42}`)}
	first := c.directPendingLocked(resolution)
	duplicate := c.directPendingLocked(resolution)
	if first || duplicate || len(events) != 2 || events[0].RequestID != old.ID {
		t.Fatal("ack not isolated")
	}
	c.observeActivityLocked(envelope{Method: "item/completed", Params: json.RawMessage(`{"threadId":"owner","turnId":"turn","item":{"type":"commandExecution","id":"item","status":"completed","exitCode":0}}`)})
	if len(events) != 3 || events[2].Type != "tool.completed" || c.GetPendingRequest().Digest != d.Digest || c.state.pending.ID != d.ID {
		t.Fatal("late completion retired the wrong callback")
	}
}
