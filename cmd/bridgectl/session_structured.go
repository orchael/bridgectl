package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/pkg/bridgeclient"
)

// A structured session starts detached. Its prompts, questions and approvals
// use authenticated control RPCs; attaching a terminal is optional inspection.
func startStructuredSession(dir, providerName, project, projectAlias string, timeout time.Duration,
	remote, cert, key, jwtKey, serverName string, requireBridge bool, expectedBridgeURL string) error {
	var client *bridgeclient.Client
	var err error
	if remote == "" {
		if err = ensureServer(); err != nil {
			return err
		}
		client, err = connectClient("", timeout)
	} else {
		client, err = connectRemoteClient(remote, timeout, cert, key, jwtKey, serverName)
	}
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	client.SetProject(project)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	request := &bridgev1.StartSessionRequest{ProjectId: project, SessionId: uuid.NewString(), RepoPath: dir,
		Provider: providerName, InitialCols: 120, InitialRows: 40, ProjectAlias: projectAlias,
		RequireBridgeControl: requireBridge, ExpectedBridgeUrl: expectedBridgeURL,
		AgentOpts: map[string]string{"execution_mode": "structured"}}
	started, err := startFreshSessionWithSecretPrompt(ctx, client, request, os.Stdin, os.Stderr)
	if err != nil {
		return formatStartSessionError(err)
	}
	_, _ = fmt.Fprintf(os.Stdout, "Session %s started in structured mode.\n", started.SessionId)
	return nil
}
