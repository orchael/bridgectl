//go:build codexreview

// Manual isolated DEV only. This driver never submits a provider decision.
package codexreview

import (
	"context"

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
	wait := func(f func() bool) {
		t.Helper()
		for {
			check()
			if f() {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("missing evidence; leave pending and investigate")
			case <-time.After(time.Second):
			}
		}
	}
	prompt := func(content string) *v1.AgentPromptState {
		check()
		key := uuid.NewString()
		state, e := client.SendAgentPrompt(ctx, &v1.SendAgentPromptRequest{SessionId: id, PromptId: key, TaskId: key, IdempotencyKey: key, Content: content})
		if e != nil || state.SessionId != id || state.PromptId != key {
			t.Fatal("prompt not accepted")
		}
		wait(func() bool {
			state, e = client.GetAgentPrompt(ctx, &v1.GetAgentPromptRequest{SessionId: id, PromptId: key})
			return e == nil && state.SessionId == id && state.PromptId == key && state.TurnId != ""
		})
		return state
	}
	result := func(p *v1.AgentPromptState) *v1.AgentTurnResult {
		var r *v1.AgentTurnResult
		wait(func() bool {
			var e error
			r, e = client.GetAgentTurnResult(ctx, &v1.GetAgentTurnResultRequest{SessionId: id, TurnId: p.TurnId})
			return e == nil && !r.Gap && r.SessionId == id && r.PromptId == p.PromptId && r.TurnId == p.TurnId && (r.Status == "completed" || r.Status == "interrupted" || r.Status == "failed")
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
		p := prompt("Request native one-time permission using require_escalated for this single harmless command exactly. Do not retry or use other tools. If denied, stop. " + command)
		var pending *v1.AgentPendingRequest
		wait(func() bool {
			resp, e := client.GetAgentPendingRequest(ctx, &v1.GetAgentPendingRequestRequest{SessionId: id})
			if e != nil || resp.Request == nil {
				return false
			}
			pending = resp.Request
			return true
		})
		if pending.SessionId != id || pending.PromptId != p.PromptId || pending.TurnId != p.TurnId || pending.RequestId == "" || pending.ReasonCode != "experimental_disabled" || len(pending.AvailableDecisions) != 0 || !strings.Contains(pending.Command, marker) {
			t.Fatal("wrong remote boundary or request")
		}
		noEffect()
		t.Logf("daemon %s session %s turn %s request %s gate closed; human review required for %s case", initial, id, p.TurnId, pending.RequestId, choice)
		r := result(p)
		if r.Status != "completed" && !(choice == "rejected" && r.Status == "interrupted") {
			t.Fatal("unexpected outcome")
		}
		wait(func() bool {
			events := journalSnapshot(t, func(after uint64) (*v1.GetAgentEventsResponse, error) {
				return client.GetAgentEvents(ctx, &v1.GetAgentEventsRequest{SessionId: id, AfterSequence: after, Limit: 128})
			})
			ack, decision := 0, 0
			for _, event := range events {
				if event.Source != "provider" || event.Verification != "native_provider" || event.SessionId != id || event.TurnId != p.TurnId || event.RequestId != pending.RequestId || event.PromptId != p.PromptId {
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
			return ack == 1 && decision == 1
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
		next := result(prompt("Use no tools. Reply with exactly NEXT401."))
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
		if err != nil || page == nil || page.Gap || page.NextSequence <= after || page.LastSequence < tail {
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
