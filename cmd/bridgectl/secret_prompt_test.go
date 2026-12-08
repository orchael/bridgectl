package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/bridge"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type secretFailureClient struct {
	starts []*bridgev1.StartSessionRequest
	result error
}

func (c *secretFailureClient) Health(context.Context) (*bridgev1.HealthResponse, error) {
	return &bridgev1.HealthResponse{SupportsScopedLaunch: true}, nil
}

func (c *secretFailureClient) StartSession(_ context.Context, req *bridgev1.StartSessionRequest) (*bridgev1.StartSessionResponse, error) {
	c.starts = append(c.starts, req)
	if len(c.starts) == 1 {
		return nil, c.result
	}
	return &bridgev1.StartSessionResponse{SessionId: "started"}, nil
}

func TestStartFreshSessionPromptsAndRetriesWithoutSecretsOnAcceptance(t *testing.T) {
	client := &secretFailureClient{result: status.Error(codes.FailedPrecondition, bridge.SecretLoadFailureMarker+": inaccessible secret")}
	var out strings.Builder
	started, err := startFreshSessionWithSecretPrompt(context.Background(), client, &bridgev1.StartSessionRequest{}, strings.NewReader("yes\n"), &out)
	if err != nil {
		t.Fatal(err)
	}
	if started.GetSessionId() != "started" || len(client.starts) != 2 || !client.starts[1].GetSkipSecrets() {
		t.Fatalf("retry result = %+v, requests = %+v", started, client.starts)
	}
	if !strings.Contains(out.String(), "Continue once without configured secrets?") {
		t.Fatalf("missing confirmation prompt: %q", out.String())
	}
}

func TestStartFreshSessionStopsWhenSecretBypassDeclined(t *testing.T) {
	client := &secretFailureClient{result: status.Error(codes.FailedPrecondition, bridge.SecretLoadFailureMarker+": env-secrets is unavailable; install it with npm install -g env-secrets")}
	var out strings.Builder
	_, err := startFreshSessionWithSecretPrompt(context.Background(), client, &bridgev1.StartSessionRequest{}, strings.NewReader("no\n"), &out)
	if err == nil || !strings.Contains(err.Error(), "launch cancelled") || !strings.Contains(err.Error(), "env-secrets is unavailable") || len(client.starts) != 1 {
		t.Fatalf("decline result = %v, requests = %d", err, len(client.starts))
	}
	if !strings.Contains(out.String(), "install it with npm install -g env-secrets") {
		t.Fatalf("missing actionable server diagnosis: %q", out.String())
	}
}

func TestStartFreshSessionDoesNotPromptForOtherErrors(t *testing.T) {
	client := &secretFailureClient{result: status.Error(codes.FailedPrecondition, "Bridge is unavailable")}
	_, err := startFreshSessionWithSecretPrompt(context.Background(), client, &bridgev1.StartSessionRequest{}, strings.NewReader("yes\n"), &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "Bridge is unavailable") || len(client.starts) != 1 {
		t.Fatalf("unrelated failure result = %v, requests = %d", err, len(client.starts))
	}
}

func TestStartFreshSessionPromptReturnsWriteErrors(t *testing.T) {
	client := &secretFailureClient{result: status.Error(codes.FailedPrecondition, bridge.SecretLoadFailureMarker)}
	_, err := startFreshSessionWithSecretPrompt(context.Background(), client, &bridgev1.StartSessionRequest{}, strings.NewReader("y\n"), errorWriter{})
	if !errors.Is(err, errWrite) {
		t.Fatalf("write error = %v", err)
	}
}

var errWrite = errors.New("write failed")

type errorWriter struct{}

func (errorWriter) Write([]byte) (int, error) { return 0, errWrite }
