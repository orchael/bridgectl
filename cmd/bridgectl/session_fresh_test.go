package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

type recordingScopedClient struct {
	supportsScopedLaunch     bool
	supportsStructuredLaunch bool
	healthErr                error
	existingSessionID        string
	starts                   []*bridgev1.StartSessionRequest
}

func (c *recordingScopedClient) Health(context.Context) (*bridgev1.HealthResponse, error) {
	if c.healthErr != nil {
		return nil, c.healthErr
	}
	return &bridgev1.HealthResponse{SupportsScopedLaunch: c.supportsScopedLaunch, SupportsStructuredLaunch: c.supportsStructuredLaunch}, nil
}

func TestStartFreshSessionRejectsStructuredModeOnOlderDaemon(t *testing.T) {
	client := &recordingScopedClient{supportsScopedLaunch: true}
	request := &bridgev1.StartSessionRequest{ProjectId: "local", RepoPath: "/workspace", Provider: "codex", AgentOpts: map[string]string{"execution_mode": "structured"}}
	if _, err := startFreshSession(context.Background(), client, request); err == nil || !strings.Contains(err.Error(), "too old for structured launch") || len(client.starts) != 0 {
		t.Fatalf("older daemon was allowed to start structured session: err=%v starts=%d", err, len(client.starts))
	}
	client.supportsStructuredLaunch = true
	if _, err := startFreshSession(context.Background(), client, request); err != nil || len(client.starts) != 1 {
		t.Fatalf("current daemon rejected structured session: err=%v starts=%d", err, len(client.starts))
	}
}

func (c *recordingScopedClient) StartSession(_ context.Context, req *bridgev1.StartSessionRequest) (*bridgev1.StartSessionResponse, error) {
	c.starts = append(c.starts, req)
	if req.GetReuseExisting() {
		return &bridgev1.StartSessionResponse{SessionId: c.existingSessionID, Reused: true}, nil
	}
	return &bridgev1.StartSessionResponse{SessionId: fmt.Sprintf("new-%d", len(c.starts))}, nil
}

func TestStartFreshSessionRejectsUnsupportedDaemonBeforeStart(t *testing.T) {
	for _, tt := range []struct {
		name      string
		healthErr error
	}{
		{name: "old daemon"},
		{name: "health unavailable", healthErr: errors.New("unavailable")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := &recordingScopedClient{healthErr: tt.healthErr}
			_, err := startFreshSession(context.Background(), client, &bridgev1.StartSessionRequest{ProjectId: "local", RepoPath: "/workspace", Provider: "codex"})
			if err == nil || !strings.Contains(err.Error(), "agent not started") {
				t.Fatalf("unsupported launch error = %v", err)
			}
			if len(client.starts) != 0 {
				t.Fatalf("start RPC called on unsupported daemon: %d calls", len(client.starts))
			}
		})
	}
}

func TestStartFreshSessionCreatesDistinctSessionInSameDirectory(t *testing.T) {
	client := &recordingScopedClient{supportsScopedLaunch: true, existingSessionID: "existing"}
	for i := 0; i < 2; i++ {
		response, err := startFreshSession(context.Background(), client, &bridgev1.StartSessionRequest{ProjectId: "local", RepoPath: "/workspace", Provider: "codex"})
		if err != nil {
			t.Fatal(err)
		}
		if response.GetReused() || response.GetSessionId() != fmt.Sprintf("new-%d", i+1) {
			t.Fatalf("fresh launch %d response = %+v", i+1, response)
		}
	}
	if len(client.starts) != 2 {
		t.Fatalf("start RPC calls = %d, want 2", len(client.starts))
	}
	for _, req := range client.starts {
		if req.GetReuseExisting() {
			t.Fatal("fresh launch requested session reuse")
		}
	}
}

func TestStartFreshSessionRejectsReuseRequest(t *testing.T) {
	client := &recordingScopedClient{supportsScopedLaunch: true}
	_, err := startFreshSession(context.Background(), client, &bridgev1.StartSessionRequest{ReuseExisting: true})
	if err == nil || len(client.starts) != 0 {
		t.Fatalf("reuse request was accepted: %v, starts=%d", err, len(client.starts))
	}
}
