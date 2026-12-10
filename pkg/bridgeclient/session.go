package bridgeclient

import (
	"context"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

func (c *Client) StartSession(ctx context.Context, req *bridgev1.StartSessionRequest) (*bridgev1.StartSessionResponse, error) {
	c.SetProject(req.ProjectId)
	var resp *bridgev1.StartSessionResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.StartSession(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) StopSession(ctx context.Context, req *bridgev1.StopSessionRequest) (*bridgev1.StopSessionResponse, error) {
	var resp *bridgev1.StopSessionResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.StopSession(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) GetSession(ctx context.Context, req *bridgev1.GetSessionRequest) (*bridgev1.GetSessionResponse, error) {
	var resp *bridgev1.GetSessionResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.GetSession(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) GetAgentCapabilities(ctx context.Context, req *bridgev1.GetAgentCapabilitiesRequest) (*bridgev1.GetAgentCapabilitiesResponse, error) {
	var resp *bridgev1.GetAgentCapabilitiesResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.GetAgentCapabilities(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) GetAgentEvents(ctx context.Context, req *bridgev1.GetAgentEventsRequest) (*bridgev1.GetAgentEventsResponse, error) {
	var resp *bridgev1.GetAgentEventsResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.GetAgentEvents(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) GetAgentTurnResult(ctx context.Context, req *bridgev1.GetAgentTurnResultRequest) (*bridgev1.AgentTurnResult, error) {
	var resp *bridgev1.AgentTurnResult
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.GetAgentTurnResult(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) SendAgentPrompt(ctx context.Context, req *bridgev1.SendAgentPromptRequest) (*bridgev1.AgentPromptState, error) {
	callCtx, cancel := c.ctx(ctx)
	defer cancel()
	resp, err := c.rpc.SendAgentPrompt(callCtx, req)
	return resp, mapError(err)
}

func (c *Client) GetAgentPrompt(ctx context.Context, req *bridgev1.GetAgentPromptRequest) (*bridgev1.AgentPromptState, error) {
	var resp *bridgev1.AgentPromptState
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.GetAgentPrompt(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) GetAgentPendingRequest(ctx context.Context, req *bridgev1.GetAgentPendingRequestRequest) (*bridgev1.GetAgentPendingRequestResponse, error) {
	var resp *bridgev1.GetAgentPendingRequestResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.GetAgentPendingRequest(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) DecideAgentApproval(ctx context.Context, req *bridgev1.DecideAgentApprovalRequest) (*bridgev1.DecideAgentApprovalResponse, error) {
	callCtx, cancel := c.ctx(ctx)
	defer cancel()
	resp, err := c.rpc.DecideAgentApproval(callCtx, req)
	return resp, mapError(err)
}

func (c *Client) AnswerAgentQuestion(ctx context.Context, req *bridgev1.AnswerAgentQuestionRequest) (*bridgev1.AnswerAgentQuestionResponse, error) {
	callCtx, cancel := c.ctx(ctx)
	defer cancel()
	resp, err := c.rpc.AnswerAgentQuestion(callCtx, req)
	return resp, mapError(err)
}

// InterruptTurn is intentionally a single RPC attempt: on transport failure
// the provider might already have accepted cancellation. The caller observes
// the turn state before deciding what to do next.
func (c *Client) InterruptTurn(ctx context.Context, req *bridgev1.InterruptTurnRequest) (*bridgev1.InterruptTurnResponse, error) {
	callCtx, cancel := c.ctx(ctx)
	defer cancel()
	resp, err := c.rpc.InterruptTurn(callCtx, req)
	return resp, mapError(err)
}

// DiagnoseSession returns the daemon-built, schema-versioned diagnostic
// snapshot of a session as a single JSON document.
func (c *Client) DiagnoseSession(ctx context.Context, req *bridgev1.DiagnoseSessionRequest) (*bridgev1.DiagnoseSessionResponse, error) {
	var resp *bridgev1.DiagnoseSessionResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.DiagnoseSession(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) ListSessions(ctx context.Context, req *bridgev1.ListSessionsRequest) (*bridgev1.ListSessionsResponse, error) {
	var resp *bridgev1.ListSessionsResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.ListSessions(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) WriteInput(ctx context.Context, req *bridgev1.WriteInputRequest) (*bridgev1.WriteInputResponse, error) {
	var resp *bridgev1.WriteInputResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.WriteInput(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) ResizeSession(ctx context.Context, req *bridgev1.ResizeSessionRequest) (*bridgev1.ResizeSessionResponse, error) {
	var resp *bridgev1.ResizeSessionResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.ResizeSession(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) Health(ctx context.Context) (*bridgev1.HealthResponse, error) {
	var resp *bridgev1.HealthResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.Health(callCtx, &bridgev1.HealthRequest{})
		return callErr
	})
	return resp, err
}

func (c *Client) ListProviders(ctx context.Context) (*bridgev1.ListProvidersResponse, error) {
	return c.listProviders(ctx, &bridgev1.ListProvidersRequest{})
}

// ListProviderNames returns registered provider names without health or version probes.
func (c *Client) ListProviderNames(ctx context.Context) (*bridgev1.ListProvidersResponse, error) {
	return c.listProviders(ctx, &bridgev1.ListProvidersRequest{NamesOnly: true})
}

func (c *Client) listProviders(ctx context.Context, req *bridgev1.ListProvidersRequest) (*bridgev1.ListProvidersResponse, error) {
	var resp *bridgev1.ListProvidersResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.ListProviders(callCtx, req)
		return callErr
	})
	return resp, err
}

// RegisterJWTKey enrolls a client's Ed25519 public key for JWT authentication.
// Requires mTLS; JWT auth is not needed for this call.
func (c *Client) RegisterJWTKey(ctx context.Context, req *bridgev1.RegisterJWTKeyRequest) (*bridgev1.RegisterJWTKeyResponse, error) {
	var resp *bridgev1.RegisterJWTKeyResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.RegisterJWTKey(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) ClaimWriter(ctx context.Context, req *bridgev1.ClaimWriterRequest) (*bridgev1.ClaimWriterResponse, error) {
	var resp *bridgev1.ClaimWriterResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.ClaimWriter(callCtx, req)
		return callErr
	})
	return resp, err
}

func (c *Client) ReleaseWriter(ctx context.Context, req *bridgev1.ReleaseWriterRequest) (*bridgev1.ReleaseWriterResponse, error) {
	var resp *bridgev1.ReleaseWriterResponse
	err := c.invoke(ctx, func(callCtx context.Context) error {
		var callErr error
		resp, callErr = c.rpc.ReleaseWriter(callCtx, req)
		return callErr
	})
	return resp, err
}
