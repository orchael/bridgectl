package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestPendingApprovalExposesExactScopeAndRejectsChangedDigest(t *testing.T) {
	params := commandApprovalParams{ThreadID: "thread", TurnID: "turn", ItemID: "item", Command: "python3 -c 'print(1)'", Cwd: "/repo"}
	env := envelope{Method: methodItemCommandExecApproval, ID: mustJSON(42), Params: mustJSON(params)}
	pending := approvalPending(env, params)
	client := &ResponseClient{sessionID: "session", state: observerState{threadID: "thread", pending: pending}, approval: true, activeTaskID: "task", activePromptID: "prompt", turnID: "turn"}
	client.captureApprovalLocked(env, params)
	detail := client.GetPendingRequest()
	if detail == nil || detail.ID != pending.ID || detail.Command != params.Command || detail.WorkingDirectory != "/repo" || detail.Digest == "" || len(detail.AvailableDecisions) != 2 {
		t.Fatalf("detail = %+v", detail)
	}
	if err := client.DecideExact(context.Background(), detail.ID, detail.Revision, "changed", "approve_once"); !errors.Is(err, bridge.ErrStaleAgentRequest) {
		t.Fatalf("stale digest = %v", err)
	}
	if err := client.DecideExact(context.Background(), detail.ID, detail.Revision+1, detail.Digest, "approve_once"); !errors.Is(err, bridge.ErrStaleAgentRequest) {
		t.Fatalf("stale revision = %v", err)
	}
	params.Command = "python3 -c 'print(2)'"
	client.captureApprovalLocked(envelope{Method: env.Method, ID: env.ID, Params: mustJSON(params)}, params)
	if err := client.DecideExact(context.Background(), detail.ID, detail.Revision, detail.Digest, "approve_once"); !errors.Is(err, bridge.ErrStaleAgentRequest) {
		t.Fatalf("modified command = %v", err)
	}
}

func TestCancelledResponseWaitingForClientLockKeepsRequestPending(t *testing.T) {
	for _, approval := range []bool{false, true} {
		t.Run(map[bool]string{false: "question", true: "approval"}[approval], func(t *testing.T) {
			client := &ResponseClient{state: observerState{pending: &bridge.PendingRequest{ID: "pending"}}, questionID: "q", requestID: mustJSON(1), approval: approval}
			client.mu.Lock()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				if approval {
					done <- client.Decide(ctx, "pending", "accept")
				} else {
					done <- client.Respond(ctx, "pending", "Yes")
				}
			}()
			cancel()
			client.mu.Unlock()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("expired response = %v", err)
			}
			if client.submitted || client.remoteSubmitted || len(client.answered) != 0 {
				t.Fatal("expired response consumed pending provider request")
			}
		})
	}
}

func TestApprovalAllowsOneTimeAcceptWithSeparatePolicyHint(t *testing.T) {
	p := commandApprovalParams{ThreadID: "thread", TurnID: "turn", ItemID: "item", Command: "python3 -c 'print(1)'", Cwd: "/repo",
		ProposedAmendment: json.RawMessage(`["python3"]`), AvailableDecisions: []json.RawMessage{json.RawMessage(`"accept"`), json.RawMessage(`"decline"`), json.RawMessage(`"acceptForSession"`)}}
	env := envelope{Method: methodItemCommandExecApproval, ID: mustJSON(43), Params: mustJSON(p)}
	if !approvalSupported(env, p) {
		t.Fatal("one-time accept was suppressed by an optional persistent-policy hint")
	}
	client := &ResponseClient{sessionID: "s", state: observerState{threadID: "thread", pending: approvalPending(env, p)}, approval: true}
	client.captureApprovalLocked(env, p)
	if client.rejectDecision != "decline" {
		t.Fatalf("reject maps to %q", client.rejectDecision)
	}
	if detail := client.GetPendingRequest(); detail == nil || detail.PermissionScope == "" {
		t.Fatalf("missing exact scope: %+v", detail)
	}
}

func TestPendingQuestionKeepsHeaderAndOptionDescriptions(t *testing.T) {
	raw := json.RawMessage(`{"questions":[{"id":"q1","header":"Choose a color","question":"Which color?","options":[{"label":"Blue","description":"A cool color"},{"label":"Red","description":"A warm color"}]}]}`)
	var params toolRequestUserInputParams
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatal(err)
	}
	c := &ResponseClient{sessionID: "session", questionID: "q1", state: observerState{pending: &bridge.PendingRequest{ID: "request-1"}}}
	c.captureQuestionLocked(envelope{ID: mustJSON(1), Params: raw}, params)
	got := c.GetPendingRequest()
	var supplemental struct {
		Header       string   `json:"header"`
		Descriptions []string `json:"choiceDescriptions"`
	}
	if got == nil || json.Unmarshal([]byte(got.Justification), &supplemental) != nil ||
		supplemental.Header != "Choose a color" || len(supplemental.Descriptions) != 2 ||
		supplemental.Descriptions[1] != "A warm color" || len(got.Choices) != 2 || got.Choices[1] != "Red" {
		t.Fatalf("question display lost provider context: %+v", got)
	}
}
