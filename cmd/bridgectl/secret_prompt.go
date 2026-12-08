package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/bridge"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func startFreshSessionWithSecretPrompt(ctx context.Context, client scopedSessionClient, req *bridgev1.StartSessionRequest, in io.Reader, out io.Writer) (*bridgev1.StartSessionResponse, error) {
	started, err := startFreshSession(ctx, client, req)
	if err == nil || status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), bridge.SecretLoadFailureMarker) {
		return started, err
	}

	if _, writeErr := fmt.Fprintln(out, "WARNING: configured secrets could not be loaded. The agent has not started."); writeErr != nil {
		return nil, writeErr
	}
	if _, writeErr := fmt.Fprintf(out, "Execution host reported: %s\n", status.Convert(err).Message()); writeErr != nil {
		return nil, writeErr
	}
	if _, writeErr := fmt.Fprintln(out, "Check the configured AWS secret name, region, profile, and execution-host permissions."); writeErr != nil {
		return nil, writeErr
	}
	if _, writeErr := fmt.Fprint(out, "Continue once without configured secrets? [y/N] "); writeErr != nil {
		return nil, writeErr
	}
	answer, readErr := bufio.NewReader(in).ReadString('\n')
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, fmt.Errorf("read secret loading choice: %w", readErr)
	}
	if !strings.EqualFold(strings.TrimSpace(answer), "y") && !strings.EqualFold(strings.TrimSpace(answer), "yes") {
		return nil, fmt.Errorf("launch cancelled; agent not started: %w", err)
	}

	req.SkipSecrets = true
	_, _ = fmt.Fprintln(out, "Retrying once without configured secrets.")
	return startFreshSession(ctx, client, req)
}
