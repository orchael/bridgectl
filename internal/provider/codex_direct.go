package provider

import (
	"context"
	"fmt"
	"os/exec"
	"sync"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/codexapp"
)

// CodexDirectProvider runs the app-server as the session process and owns its
// thread directly. No terminal client or keystroke is required for control.
type CodexDirectProvider struct {
	*CodexProvider
	launcher *CodexAppServerProvider
	mu       sync.Mutex
	sessions map[string]*codexDirectSession
}

type codexDirectSession struct {
	endpoint string
	observer *codexapp.ResponseClient
	sink     func(bridge.AgentEvent) error
}

func NewCodexDirectProvider(cfg StdioConfig) *CodexDirectProvider {
	return &CodexDirectProvider{CodexProvider: NewCodexProvider(cfg), launcher: NewCodexAppServerProvider(cfg), sessions: map[string]*codexDirectSession{}}
}

func (p *CodexDirectProvider) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	port, err := freeLocalPort()
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("ws://127.0.0.1:%d", port)
	app, _, err := p.launcher.launchCommands(ctx, cfg, endpoint)
	if err != nil {
		return nil, err
	}
	// This app-server is the PTY child, not a companion. The companion's
	// process-group flags conflict with pty.StartWithSize's controlling TTY.
	app.SysProcAttr = nil
	p.mu.Lock()
	p.sessions[cfg.SessionID] = &codexDirectSession{endpoint: endpoint}
	p.mu.Unlock()
	go func() { <-ctx.Done(); p.mu.Lock(); delete(p.sessions, cfg.SessionID); p.mu.Unlock() }()
	return app, nil
}

func (p *CodexDirectProvider) session(id string) (*codexDirectSession, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sessions[id]
	if s == nil {
		return nil, bridge.ErrSessionNotFound
	}
	return s, nil
}

func (p *CodexDirectProvider) WatchInteraction(ctx context.Context, id string, cfg bridge.SessionConfig) (<-chan bridge.Interaction, error) {
	s, err := p.session(id)
	if err != nil {
		return nil, err
	}
	client, err := codexapp.DirectStart(ctx, s.endpoint, id, cfg.RepoPath)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	s.observer = client
	sink := s.sink
	p.mu.Unlock()
	if sink != nil {
		client.SetEventSink(sink)
	}
	return client.Updates, nil
}

func (p *CodexDirectProvider) SetAgentEventSink(id string, sink func(bridge.AgentEvent) error) {
	s, err := p.session(id)
	if err != nil {
		return
	}
	p.mu.Lock()
	s.sink = sink
	observer := s.observer
	p.mu.Unlock()
	if observer != nil {
		observer.SetEventSink(sink)
	}
}

func (p *CodexDirectProvider) observer(id string) (*codexapp.ResponseClient, error) {
	s, err := p.session(id)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	observer := s.observer
	p.mu.Unlock()
	if observer == nil {
		return nil, bridge.ErrRemoteResponseUnsupported
	}
	return observer, nil
}

func (p *CodexDirectProvider) AgentControlCapabilities(id string) bridge.AgentControlCapabilities {
	observer, err := p.observer(id)
	if err != nil {
		return bridge.AgentControlCapabilities{}
	}
	caps := observer.AgentControlCapabilities()
	caps.StructuredMessagesSupported = caps.EventReplaySupported
	return caps
}
func (p *CodexDirectProvider) ActiveTurnID(id string) string {
	observer, err := p.observer(id)
	if err != nil {
		return ""
	}
	return observer.ActiveTurnID()
}
func (p *CodexDirectProvider) StartAgentTurn(ctx context.Context, prompt bridge.AgentPrompt) (bridge.AgentTurnStartResult, error) {
	observer, err := p.observer(prompt.SessionID)
	if err != nil {
		return bridge.AgentTurnStartResult{}, err
	}
	if observer.ControlUnavailable() {
		return bridge.AgentTurnStartResult{}, bridge.ErrRemoteResponseUnsupported
	}
	turnID, err := observer.StartCorrelatedTurn(ctx, prompt)
	return bridge.AgentTurnStartResult{TurnID: turnID, ProviderAcknowledged: err == nil && turnID != ""}, err
}
func (p *CodexDirectProvider) GetAgentPendingRequest(id string) (*bridge.AgentPendingRequest, error) {
	observer, err := p.observer(id)
	if err != nil {
		return nil, err
	}
	return observer.GetPendingRequest(), nil
}
func (p *CodexDirectProvider) DecideExactApproval(ctx context.Context, id, requestID string, revision uint64, digest, decision string) error {
	observer, err := p.observer(id)
	if err != nil {
		return err
	}
	if observer.ControlUnavailable() {
		return bridge.ErrRemoteResponseUnsupported
	}
	return observer.DecideExact(ctx, requestID, revision, digest, decision)
}
func (p *CodexDirectProvider) DecideApproval(ctx context.Context, id, requestID, decision string) error {
	observer, err := p.observer(id)
	if err != nil {
		return err
	}
	return observer.Decide(ctx, requestID, decision)
}
func (p *CodexDirectProvider) RespondToInput(ctx context.Context, id, requestID, text string) error {
	observer, err := p.observer(id)
	if err != nil {
		return err
	}
	return observer.Respond(ctx, requestID, text)
}
func (p *CodexDirectProvider) AnswerExactQuestion(ctx context.Context, id, requestID string, revision uint64, digest string, answers []string) error {
	observer, err := p.observer(id)
	if err != nil {
		return err
	}
	if observer.ControlUnavailable() {
		return bridge.ErrRemoteResponseUnsupported
	}
	return observer.AnswerExact(ctx, requestID, revision, digest, answers)
}
func (p *CodexDirectProvider) InterruptTurn(ctx context.Context, id, turnID string) error {
	observer, err := p.observer(id)
	if err != nil {
		return err
	}
	if observer.ControlUnavailable() {
		return bridge.ErrRemoteResponseUnsupported
	}
	return observer.Interrupt(ctx, turnID)
}
func (p *CodexDirectProvider) ObserveActivity(id string, after uint64, events, bytes int) (bridge.ActivityWindow, error) {
	observer, err := p.observer(id)
	if err != nil {
		return bridge.ActivityWindow{}, err
	}
	return observer.Observe(after, events, bytes), nil
}
func (p *CodexDirectProvider) SendInstruction(ctx context.Context, id, text string) error {
	observer, err := p.observer(id)
	if err != nil {
		return err
	}
	return observer.Instruct(ctx, text)
}

var _ bridge.Provider = (*CodexDirectProvider)(nil)
var _ bridge.AgentTurnStarter = (*CodexDirectProvider)(nil)
var _ bridge.AgentEventSinkProvider = (*CodexDirectProvider)(nil)
