//go:build codexreview

// Manual isolated DEV only. This driver never submits a provider decision.
package codexreview

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	v1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/pkg/bridgeclient"
)

func TestNativeConsole(t *testing.T) {
	id := os.Getenv("DEV_401_SESSION")
	if os.Getenv("BRIDGECTL_STATE_DIR") != "/work/state" || os.Getenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS") != "" || uuid.Validate(id) != nil {
		t.Fatal("requires disposable /work/state and DEV_401_SESSION")
	}
	pid := func() string {
		data, err := os.ReadFile("/work/state/server.pid")
		if err != nil || len(data) == 0 {
			t.Fatal("missing daemon identity")
		}
		return strings.TrimSpace(string(data))
	}
	initial := pid()
	socket, err := os.Lstat("/work/state/server.sock")
	if err != nil || socket.Mode()&os.ModeSocket == 0 {
		t.Fatal("missing isolated socket")
	}
	check := func() {
		now, e := os.Lstat("/work/state/server.sock")
		if e != nil || !os.SameFile(socket, now) || pid() != initial {
			t.Fatal("daemon changed")
		}
	}
	client, err := bridgeclient.New(bridgeclient.WithTarget("unix:///work/state/server.sock"))
	if err != nil {
		t.Fatal("isolated client unavailable")
	}
	defer func() { _ = client.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
	defer cancel()
	wait := func(phase string, limit time.Duration, poll func(context.Context) (bool, error)) {
		t.Helper()
		t.Logf("%s: waiting (limit %s)", phase, limit)
		if err := waitEvidence(ctx, limit, check, poll); err != nil {
			t.Fatalf("%s: %v; preserve evidence and investigate", phase, err)
		}
	}
	prompt := func(phase, content string) *v1.AgentPromptState {
		check()
		key := uuid.NewString()
		t.Logf("%s: submitting prompt %s once", phase, key)
		sendCtx, stop := context.WithTimeout(ctx, 20*time.Second)
		state, err := client.SendAgentPrompt(sendCtx, &v1.SendAgentPromptRequest{SessionId: id, PromptId: key, TaskId: key, IdempotencyKey: key, Content: content})
		stop()
		if err != nil {
			t.Fatalf("%s: SendAgentPrompt: %v; do not replay", phase, readFailure(err))
		}
		if state == nil || state.SessionId != id || state.PromptId != key || state.TaskId != key {
			t.Fatalf("%s: prompt identity mismatch", phase)
		}
		initialTurn := state.TurnId
		wait(phase+" prompt correlation", 30*time.Second, func(attempt context.Context) (bool, error) {
			current, e := client.GetAgentPrompt(attempt, &v1.GetAgentPromptRequest{SessionId: id, PromptId: key})
			if e != nil {
				return false, readFailure(e)
			}
			if current == nil || current.SessionId != id || current.PromptId != key || current.TaskId != key || (initialTurn != "" && current.TurnId != initialTurn) {
				return false, errors.New("prompt correlation mismatch")
			}
			if current.Status == "failed" || current.Status == "cancelled" {
				return false, errors.New("prompt failed or cancelled")
			}
			state = current
			return current.TurnId != "", nil
		})
		t.Logf("%s: correlated turn %s", phase, state.TurnId)
		return state
	}
	result := func(phase string, p *v1.AgentPromptState) *v1.AgentTurnResult {
		var r *v1.AgentTurnResult
		wait(phase+" terminal result", 4*time.Minute, func(attempt context.Context) (bool, error) {
			var e error
			r, e = correlatedResult(attempt, client, p)
			if e != nil {
				return false, e
			}
			return r.Status == "completed" || r.Status == "interrupted" || r.Status == "failed", nil
		})
		return r
	}
	for _, choice := range []string{"approved", "rejected"} {
		marker := "/work/fixture/" + choice + "-" + uuid.NewString()
		noEffect := func() {
			if _, e := os.Lstat(marker); !os.IsNotExist(e) {
				t.Fatal("unexpected effect")
			}
		}
		noEffect()
		command := "printf '%s\\n' '" + strings.Repeat("A", 420) + "' >> " + marker
		p := prompt(choice, "Request native one-time permission using require_escalated for this single harmless command exactly. Do not retry or use other tools. If denied, stop. "+command)
		var pending *v1.AgentPendingRequest
		wait(choice+" live pending gate", 90*time.Second, func(attempt context.Context) (bool, error) {
			var e error
			pending, e = liveGate(attempt, client, p, marker)
			return pending != nil, e
		})
		noEffect()
		t.Logf("daemon %s session %s turn %s request %s gate closed; human review required for %s case", initial, id, p.TurnId, pending.RequestId, choice)
		r := result(choice, p)
		if r.Status != "completed" && !(choice == "rejected" && r.Status == "interrupted") {
			t.Fatal("unexpected outcome")
		}
		wait(choice+" native acknowledgement and decision", 30*time.Second, func(attempt context.Context) (bool, error) {
			events := journalSnapshot(t, func(after uint64) (*v1.GetAgentEventsResponse, error) {
				return client.GetAgentEvents(attempt, &v1.GetAgentEventsRequest{SessionId: id, AfterSequence: after, Limit: 128})
			})
			ack, decision := 0, 0
			for _, event := range events {
				if event.Source != "provider" || event.Verification != "native_provider" || event.SessionId != id || event.TaskId != p.TaskId || event.TurnId != p.TurnId || event.RequestId != pending.RequestId || event.PromptId != p.PromptId {
					continue
				}
				if event.Type == "response.acknowledged" {
					ack++
				}
				if event.Type == "approval."+choice {
					decision++
				}
			}
			if ack > 1 || decision > 1 {
				t.Fatal("duplicate resolution evidence")
			}
			return ack == 1 && decision == 1, nil
		})
		verify := func() {
			if choice == "rejected" {
				noEffect()
				return
			}
			data, e := os.ReadFile(marker)
			if e != nil || string(data) != strings.Repeat("A", 420)+"\n" {
				t.Fatal("expected exactly one benign effect")
			}
		}
		verify()
		next := result(choice+" NEXT401", prompt(choice+" NEXT401", "Use no tools. Reply with exactly NEXT401."))
		if next.Status != "completed" || next.TurnId == p.TurnId || strings.TrimSpace(next.Text) != "NEXT401" {
			t.Fatal("follow-up failed")
		}
		verify()
		check()
		t.Logf("%s: native acknowledgement, outcome %s, effect and next turn %s verified", choice, r.Status, next.TurnId)
	}
}

// Bound the read by the first page's tail even if new events arrive.
func journalSnapshot(t *testing.T, load func(uint64) (*v1.GetAgentEventsResponse, error)) []*v1.AgentEvent {
	t.Helper()
	var after, tail uint64
	var result []*v1.AgentEvent
	for {
		page, err := load(after)
		if err != nil {
			t.Fatalf("journal: GetAgentEvents: %v", readFailure(err))
		}
		if page == nil || page.Gap || page.NextSequence <= after || page.LastSequence < tail {
			t.Fatal("missing journal evidence")
		}
		if after == 0 {
			tail = page.LastSequence
		}
		for _, event := range page.Events {
			if event.Sequence > tail {
				break
			}
			if event.Sequence != after+1 {
				t.Fatal("journal discontinuity")
			}
			result = append(result, event)
			after = event.Sequence
		}
		if after == tail {
			return result
		}
		if after != page.NextSequence {
			t.Fatal("invalid journal cursor")
		}
	}
}

func TestJournalSnapshot(t *testing.T) {
	events := journalSnapshot(t, func(after uint64) (*v1.GetAgentEventsResponse, error) {
		last := uint64(3)
		if after == 2 {
			last = 4
		}
		return &v1.GetAgentEventsResponse{LastSequence: last, NextSequence: after + 2, Events: []*v1.AgentEvent{{Sequence: after + 1}, {Sequence: after + 2}}}, nil
	})
	if len(events) != 3 || events[2].Sequence != 3 {
		t.Fatal("wrong journal boundary")
	}
}
