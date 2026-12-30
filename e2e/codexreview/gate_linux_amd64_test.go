package codexreview

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	v1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/pkg/bridgeclient"
	"google.golang.org/grpc/status"
)

// Diagnostics must not contain provider text, raw RPC messages or command data.
func readFailure(err error) error {
	switch {
	case errors.Is(err, bridgeclient.ErrPermissionDenied), errors.Is(err, bridgeclient.ErrUnauthorized):
		return errors.New("access denied")
	case errors.Is(err, bridgeclient.ErrSessionNotFound):
		return errors.New("not found")
	case errors.Is(err, bridgeclient.ErrRateLimited):
		return errors.New("rate limited")
	default:
		return fmt.Errorf("RPC %s", status.Code(err))
	}
}

func waitEvidence(ctx context.Context, limit time.Duration, check func(), poll func(context.Context) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		check()
		attempt, stop := context.WithTimeout(ctx, 5*time.Second)
		ok, err := poll(attempt)
		stop()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

type reviewReads interface {
	GetAgentPendingRequest(context.Context, *v1.GetAgentPendingRequestRequest) (*v1.GetAgentPendingRequestResponse, error)
	GetAgentTurnResult(context.Context, *v1.GetAgentTurnResultRequest) (*v1.AgentTurnResult, error)
}

func correlatedResult(ctx context.Context, c reviewReads, p *v1.AgentPromptState) (*v1.AgentTurnResult, error) {
	r, err := c.GetAgentTurnResult(ctx, &v1.GetAgentTurnResultRequest{SessionId: p.SessionId, TurnId: p.TurnId})
	if err != nil {
		return nil, fmt.Errorf("GetAgentTurnResult: %w", readFailure(err))
	}
	if r == nil || r.Gap || r.SessionId != p.SessionId || r.PromptId != p.PromptId || r.TaskId != p.TaskId || r.TurnId != p.TurnId {
		return nil, errors.New("turn result missing, gapped or mismatched")
	}
	return r, nil
}

// Pending is a live projection. A completed turn cannot restore evidence
// that the remote gate was closed before the human made a decision.
func liveGate(ctx context.Context, c reviewReads, p *v1.AgentPromptState, marker string) (*v1.AgentPendingRequest, error) {
	resp, err := c.GetAgentPendingRequest(ctx, &v1.GetAgentPendingRequestRequest{SessionId: p.SessionId})
	if err != nil {
		return nil, fmt.Errorf("GetAgentPendingRequest: %w", readFailure(err))
	}
	if resp == nil {
		return nil, errors.New("missing pending response")
	}
	q := resp.Request
	if q != nil {
		if q.SessionId != p.SessionId || q.TaskId != p.TaskId || q.PromptId != p.PromptId || q.TurnId != p.TurnId || q.RequestId == "" || q.Revision != 1 || q.ReasonCode != "experimental_disabled" || len(q.AvailableDecisions) != 0 || !strings.Contains(q.Command, marker) {
			return nil, errors.New("wrong remote boundary or request")
		}
		return q, nil
	}
	r, err := correlatedResult(ctx, c, p)
	if err != nil {
		return nil, err
	}
	switch r.Status {
	case "completed", "failed", "interrupted":
		return nil, fmt.Errorf("turn %s before live gate observed; do not replay", r.Status)
	case "running", "unknown":
		return nil, nil
	default:
		return nil, errors.New("invalid turn status")
	}
}

type gateFixture struct {
	pending *v1.AgentPendingRequest
	result  *v1.AgentTurnResult
	failure error
}

func (f gateFixture) GetAgentPendingRequest(context.Context, *v1.GetAgentPendingRequestRequest) (*v1.GetAgentPendingRequestResponse, error) {
	return &v1.GetAgentPendingRequestResponse{Request: f.pending}, f.failure
}

func (f gateFixture) GetAgentTurnResult(context.Context, *v1.GetAgentTurnResultRequest) (*v1.AgentTurnResult, error) {
	return f.result, nil
}

func TestLiveGate(t *testing.T) {
	p := &v1.AgentPromptState{SessionId: "s", TaskId: "task", PromptId: "p", TurnId: "t"}
	r := &v1.AgentTurnResult{SessionId: "s", TaskId: "task", PromptId: "p", TurnId: "t", Status: "completed"}
	f := gateFixture{result: r}
	polls := 0
	err := waitEvidence(t.Context(), time.Second, func() {}, func(ctx context.Context) (bool, error) {
		polls++
		q, err := liveGate(ctx, f, p, "marker")
		return q != nil, err
	})
	if polls != 1 || err == nil || !strings.Contains(err.Error(), "completed before live gate observed") {
		t.Fatal("resolved approval must fail immediately, without replay")
	}
	r.Status = "running"
	if q, err := liveGate(t.Context(), f, p, "marker"); q != nil || err != nil {
		t.Fatal("running turn should wait")
	}
	r.PromptId = "other"
	if _, err := liveGate(t.Context(), f, p, "marker"); err == nil {
		t.Fatal("wrong prompt accepted")
	}
	r.PromptId = p.PromptId
	r.Gap = true
	if _, err := liveGate(t.Context(), f, p, "marker"); err == nil {
		t.Fatal("accepted gapped evidence")
	}
	f.failure = errors.New("private detail")
	if _, err := liveGate(t.Context(), f, p, "marker"); err == nil || strings.Contains(err.Error(), "private detail") {
		t.Fatal("missing or unsafe diagnostic")
	}
	f.failure = nil
	r.Gap = false
	f.pending = &v1.AgentPendingRequest{SessionId: "s", TaskId: "task", PromptId: "p", TurnId: "t", RequestId: "r", ReasonCode: "experimental_disabled", Revision: 1, Command: "marker"}
	if q, err := liveGate(t.Context(), f, p, "marker"); err != nil || q != f.pending {
		t.Fatal("valid live gate not observed")
	}
	f.pending.AvailableDecisions = []string{"approve_once"}
	if _, err := liveGate(t.Context(), f, p, "marker"); err == nil {
		t.Fatal("remote gate open")
	}
	f.pending.AvailableDecisions = nil
	f.pending.TurnId = "other"
	if _, err := liveGate(t.Context(), f, p, "marker"); err == nil {
		t.Fatal("wrong turn accepted")
	}
}
