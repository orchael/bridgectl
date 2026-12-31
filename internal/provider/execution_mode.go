package provider

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"sync"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
)

// ExecutionModeProvider keeps one public provider identity while dispatching
// each session to its selected backend. Interactive remains the default.
type ExecutionModeProvider struct {
	interactive bridge.Provider
	structured  bridge.Provider
	preset      string
	mu          sync.RWMutex
	sessions    map[string]bridge.Provider
}

func NewExecutionModeProvider(interactive, structured bridge.Provider) *ExecutionModeProvider {
	return &ExecutionModeProvider{interactive: interactive, structured: structured, sessions: map[string]bridge.Provider{}}
}

func NewPresetExecutionModeProvider(interactive, structured bridge.Provider, preset string) *ExecutionModeProvider {
	p := NewExecutionModeProvider(interactive, structured)
	p.preset = preset
	return p
}

// InteractiveProvider exposes the unchanged default launcher for diagnostics
// and compatibility tests. Sessions still dispatch through this wrapper.
func (p *ExecutionModeProvider) InteractiveProvider() bridge.Provider { return p.interactive }

func (p *ExecutionModeProvider) SupportsExecutionMode(mode string) bool {
	return mode == "interactive" || mode == "structured"
}

func (p *ExecutionModeProvider) ID() string                    { return p.interactive.ID() }
func (p *ExecutionModeProvider) Binary() string                { return p.interactive.Binary() }
func (p *ExecutionModeProvider) PromptPattern() *regexp.Regexp { return p.interactive.PromptPattern() }
func (p *ExecutionModeProvider) IsStripANSI() bool {
	stripper, ok := p.interactive.(bridge.StripANSIProvider)
	return ok && stripper.IsStripANSI()
}
func (p *ExecutionModeProvider) StartupTimeout() time.Duration { return p.interactive.StartupTimeout() }
func (p *ExecutionModeProvider) StopGrace() time.Duration      { return p.interactive.StopGrace() }
func (p *ExecutionModeProvider) Version(ctx context.Context) (string, error) {
	return p.interactive.Version(ctx)
}
func (p *ExecutionModeProvider) Health(ctx context.Context) error {
	return p.HealthWithEnv(ctx, os.Environ())
}
func (p *ExecutionModeProvider) HealthWithEnv(ctx context.Context, env []string) error {
	return p.HealthForMode(ctx, "interactive", env)
}
func (p *ExecutionModeProvider) HealthForMode(ctx context.Context, mode string, env []string) error {
	selected := p.interactive
	if mode == "structured" {
		selected = p.structured
	} else if mode != "" && mode != "interactive" {
		return bridge.ErrInvalidArgument
	}
	check := func(provider bridge.Provider) error {
		if withEnv, ok := provider.(bridge.EnvHealthProvider); ok && env != nil {
			return withEnv.HealthWithEnv(ctx, env)
		}
		return provider.Health(ctx)
	}
	return check(selected)
}
func (p *ExecutionModeProvider) ValidateStartup(ctx context.Context) error {
	return p.interactive.ValidateStartup(ctx)
}
func (p *ExecutionModeProvider) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	selected := p.interactive
	switch cfg.Options["execution_mode"] {
	case "", "interactive":
	case "structured":
		selected = p.structured
		if p.preset != "" {
			options := make(map[string]string, len(cfg.Options)+1)
			for key, value := range cfg.Options {
				options[key] = value
			}
			options["permission_preset"] = p.preset
			cfg.Options = options
		}
	default:
		return nil, bridge.ErrInvalidArgument
	}
	cmd, err := selected.BuildCommand(ctx, cfg)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.sessions[cfg.SessionID] = selected
	p.mu.Unlock()
	go func() { <-ctx.Done(); p.mu.Lock(); delete(p.sessions, cfg.SessionID); p.mu.Unlock() }()
	return cmd, nil
}
func (p *ExecutionModeProvider) selected(id string) bridge.Provider {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.sessions[id]
}
func (p *ExecutionModeProvider) InteractionCapabilities() bridge.InteractionCapabilities {
	if c, ok := p.interactive.(bridge.InteractionCapableProvider); ok {
		return c.InteractionCapabilities()
	}
	return bridge.InteractionCapabilities{}
}
func (p *ExecutionModeProvider) WatchInteraction(ctx context.Context, id string, cfg bridge.SessionConfig) (<-chan bridge.Interaction, error) {
	if watcher, ok := p.selected(id).(bridge.InteractionWatcher); ok {
		return watcher.WatchInteraction(ctx, id, cfg)
	}
	return nil, bridge.ErrRemoteResponseUnsupported
}
func (p *ExecutionModeProvider) AgentControlCapabilities(id string) bridge.AgentControlCapabilities {
	if c, ok := p.selected(id).(bridge.AgentControlCapabilityProvider); ok {
		caps := c.AgentControlCapabilities(id)
		if p.TerminalPromptGuardRequired(id) && !p.TerminalPromptGuardAvailable(id) {
			caps.StructuredPromptSupported = false
			caps.TurnInterruptionSupported = false
			if caps.StructuredQuestionsSupported || caps.StructuredApprovalSupported {
				caps.ControlLevel = "partial"
			} else {
				caps.ControlLevel = "observation_only"
			}
		}
		return caps
	}
	return bridge.AgentControlCapabilities{}
}
func (p *ExecutionModeProvider) ObserveTerminal(snapshot bridge.TerminalSnapshot) bridge.TerminalObservation {
	// This method is only used for PTY sessions. Structured modes have no PTY;
	// a session ID is unnecessary because the selected interactive adapter is
	// fixed for this provider instance.
	if observer, ok := p.interactive.(bridge.TerminalInteractionProvider); ok {
		return observer.ObserveTerminal(snapshot)
	}
	return bridge.TerminalObservation{}
}
func (p *ExecutionModeProvider) TerminalControlEnabled(id string) bool {
	selected := p.selected(id)
	observer, ok := selected.(bridge.TerminalInteractionProvider)
	if requirement, required := selected.(bridge.TerminalPromptGuardRequirement); required &&
		requirement.TerminalPromptGuardRequired(id) && !p.TerminalPromptGuardAvailable(id) {
		return false
	}
	return ok && observer.TerminalControlEnabled(id)
}
func (p *ExecutionModeProvider) TerminalPromptGuardAvailable(id string) bool {
	_, ok := p.selected(id).(bridge.TerminalPromptGuard)
	return ok
}
func (p *ExecutionModeProvider) TerminalPromptGuardRequired(id string) bool {
	requirement, ok := p.selected(id).(bridge.TerminalPromptGuardRequirement)
	return ok && requirement.TerminalPromptGuardRequired(id)
}
func (p *ExecutionModeProvider) ArmTerminalPrompt(id, promptID, content string) error {
	guard, ok := p.selected(id).(bridge.TerminalPromptGuard)
	if !ok {
		return bridge.ErrTerminalStateUnknown
	}
	return guard.ArmTerminalPrompt(id, promptID, content)
}
func (p *ExecutionModeProvider) CancelTerminalPrompt(id, promptID string) {
	if guard, ok := p.selected(id).(bridge.TerminalPromptGuard); ok {
		guard.CancelTerminalPrompt(id, promptID)
	}
}
func (p *ExecutionModeProvider) TerminalInterruptConfirmed(id, prompt string, after time.Time, title string) bool {
	evidence, ok := p.selected(id).(bridge.TerminalInterruptEvidence)
	return ok && evidence.TerminalInterruptConfirmed(id, prompt, after, title)
}
func (p *ExecutionModeProvider) TerminalInterruptSequence(id string) []byte {
	interrupter, ok := p.selected(id).(bridge.TerminalTurnInterrupter)
	if !ok {
		return nil
	}
	return interrupter.TerminalInterruptSequence(id)
}
func (p *ExecutionModeProvider) SetAgentEventSink(id string, sink func(bridge.AgentEvent) error) {
	if provider, ok := p.selected(id).(bridge.AgentEventSinkProvider); ok {
		provider.SetAgentEventSink(id, sink)
	}
}
func (p *ExecutionModeProvider) StartAgentTurn(ctx context.Context, prompt bridge.AgentPrompt) (bridge.AgentTurnStartResult, error) {
	if starter, ok := p.selected(prompt.SessionID).(bridge.AgentTurnStarter); ok {
		return starter.StartAgentTurn(ctx, prompt)
	}
	return bridge.AgentTurnStartResult{}, bridge.ErrRemoteResponseUnsupported
}
func (p *ExecutionModeProvider) GetAgentPendingRequest(id string) (*bridge.AgentPendingRequest, error) {
	if getter, ok := p.selected(id).(bridge.AgentPendingRequestProvider); ok {
		return getter.GetAgentPendingRequest(id)
	}
	return nil, bridge.ErrRemoteResponseUnsupported
}
func (p *ExecutionModeProvider) DecideExactApproval(ctx context.Context, id, requestID string, revision uint64, digest, decision string) error {
	if decider, ok := p.selected(id).(bridge.ExactApprovalDecider); ok {
		return decider.DecideExactApproval(ctx, id, requestID, revision, digest, decision)
	}
	return bridge.ErrRemoteResponseUnsupported
}
func (p *ExecutionModeProvider) DecideApproval(ctx context.Context, id, requestID, decision string) error {
	if decider, ok := p.selected(id).(bridge.PendingApprovalResponder); ok {
		return decider.DecideApproval(ctx, id, requestID, decision)
	}
	return bridge.ErrRemoteResponseUnsupported
}
func (p *ExecutionModeProvider) RespondToInput(ctx context.Context, id, requestID, text string) error {
	if responder, ok := p.selected(id).(bridge.PendingInputResponder); ok {
		return responder.RespondToInput(ctx, id, requestID, text)
	}
	return bridge.ErrRemoteResponseUnsupported
}
func (p *ExecutionModeProvider) AnswerExactQuestion(ctx context.Context, id, requestID string, revision uint64, digest string, answers []string) error {
	if answerer, ok := p.selected(id).(bridge.ExactQuestionAnswerer); ok {
		return answerer.AnswerExactQuestion(ctx, id, requestID, revision, digest, answers)
	}
	return bridge.ErrRemoteResponseUnsupported
}
func (p *ExecutionModeProvider) InterruptTurn(ctx context.Context, id, turnID string) error {
	if interrupter, ok := p.selected(id).(bridge.TurnInterrupter); ok {
		return interrupter.InterruptTurn(ctx, id, turnID)
	}
	return bridge.ErrRemoteResponseUnsupported
}
func (p *ExecutionModeProvider) ActiveTurnID(id string) string {
	if getter, ok := p.selected(id).(interface{ ActiveTurnID(string) string }); ok {
		return getter.ActiveTurnID(id)
	}
	return ""
}
func (p *ExecutionModeProvider) ObserveActivity(id string, after uint64, events, bytes int) (bridge.ActivityWindow, error) {
	if observer, ok := p.selected(id).(bridge.ActivityProvider); ok {
		return observer.ObserveActivity(id, after, events, bytes)
	}
	return bridge.ActivityWindow{}, bridge.ErrRemoteResponseUnsupported
}
func (p *ExecutionModeProvider) SendInstruction(ctx context.Context, id, text string) error {
	if sender, ok := p.selected(id).(bridge.InstructionProvider); ok {
		return sender.SendInstruction(ctx, id, text)
	}
	return bridge.ErrRemoteResponseUnsupported
}

var _ bridge.Provider = (*ExecutionModeProvider)(nil)

func (p *ExecutionModeProvider) TerminalComposerRedrawSequence(id string) []byte {
	if redrawer, ok := p.selected(id).(bridge.TerminalComposerRedrawer); ok {
		return redrawer.TerminalComposerRedrawSequence(id)
	}
	return nil
}

func (p *ExecutionModeProvider) TerminalComposerClearTitleSequence(id string) []byte {
	if redrawer, ok := p.selected(id).(bridge.TerminalComposerRedrawer); ok {
		return redrawer.TerminalComposerClearTitleSequence(id)
	}
	return nil
}

// EnableConsoleVerification configures only direct owners before the registry is published.
func (p *ExecutionModeProvider) EnableConsoleVerification() {
	if direct, ok := p.structured.(*CodexDirectProvider); ok {
		direct.verifyConsole = true
	}
}

func (p *ExecutionModeProvider) LocalReview(id string) (bridge.LocalReview, error) {
	direct, ok := p.selected(id).(*CodexDirectProvider)
	if !ok || direct != p.structured {
		return bridge.LocalReview{}, bridge.ErrRemoteResponseUnsupported
	}
	return direct.LocalReview(id)
}
func (p *ExecutionModeProvider) ResolveLocal(ctx context.Context, r bridge.LocalReview, choice string) error {
	direct, ok := p.selected(r.SessionID).(*CodexDirectProvider)
	if !ok || direct != p.structured {
		return bridge.ErrRemoteResponseUnsupported
	}
	return direct.ResolveLocal(ctx, r, choice)
}

func (p *ExecutionModeProvider) ManualOrigin(id, request, digest string) *bridge.ManualOrigin {
	if source, ok := p.selected(id).(bridge.ManualOriginProvider); ok {
		return source.ManualOrigin(id, request, digest)
	}
	return nil
}
