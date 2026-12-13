package provider

import (
	"context"
	"errors"
	"os/exec"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

type modeProbe struct {
	*CodexProvider
	builds      int
	lastConfig  bridge.SessionConfig
	sink        func(bridge.AgentEvent) error
	interruptID string
	answer      []string
	decision    string
	updates     chan bridge.Interaction
	healthErr   error
}

func newModeProbe() *modeProbe {
	return &modeProbe{CodexProvider: NewCodexProvider(StdioConfig{ProviderID: "codex"}), updates: make(chan bridge.Interaction, 1)}
}
func (p *modeProbe) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	p.builds++
	p.lastConfig = cfg
	return exec.CommandContext(ctx, "true"), nil
}
func (p *modeProbe) Health(context.Context) error                  { return p.healthErr }
func (p *modeProbe) HealthWithEnv(context.Context, []string) error { return p.healthErr }

func TestExecutionModeHealthUsesSelectedBackend(t *testing.T) {
	interactive, structured := newModeProbe(), newModeProbe()
	interactive.healthErr = errors.New("interactive unavailable")
	p := NewExecutionModeProvider(interactive, structured)
	if err := p.HealthForMode(context.Background(), "interactive", nil); err == nil {
		t.Fatal("structured backend masked unavailable interactive backend")
	}
	if err := p.HealthForMode(context.Background(), "structured", nil); err != nil {
		t.Fatalf("structured health = %v", err)
	}
	structured.healthErr = errors.New("structured unavailable")
	interactive.healthErr = nil
	if err := p.HealthForMode(context.Background(), "structured", nil); err == nil {
		t.Fatal("interactive backend masked unavailable structured backend")
	}
}
func (p *modeProbe) AgentControlCapabilities(string) bridge.AgentControlCapabilities {
	return bridge.AgentControlCapabilities{ControlLevel: "partial", StructuredPromptSupported: true}
}
func (p *modeProbe) SetAgentEventSink(_ string, sink func(bridge.AgentEvent) error) { p.sink = sink }
func (p *modeProbe) StartAgentTurn(context.Context, bridge.AgentPrompt) (bridge.AgentTurnStartResult, error) {
	return bridge.AgentTurnStartResult{TurnID: "turn-1", ProviderAcknowledged: true}, nil
}
func (p *modeProbe) GetAgentPendingRequest(string) (*bridge.AgentPendingRequest, error) {
	return &bridge.AgentPendingRequest{ID: "request-1"}, nil
}
func (p *modeProbe) DecideExactApproval(_ context.Context, _, _ string, _ uint64, _, decision string) error {
	p.decision = decision
	return nil
}
func (p *modeProbe) DecideApproval(_ context.Context, _, _, decision string) error {
	p.decision = decision
	return nil
}
func (p *modeProbe) RespondToInput(_ context.Context, _, _, text string) error {
	p.answer = []string{text}
	return nil
}
func (p *modeProbe) AnswerExactQuestion(_ context.Context, _, _ string, _ uint64, _ string, answers []string) error {
	p.answer = answers
	return nil
}
func (p *modeProbe) InterruptTurn(_ context.Context, _, turnID string) error {
	p.interruptID = turnID
	return nil
}
func (p *modeProbe) ActiveTurnID(string) string { return "turn-1" }
func (p *modeProbe) ObserveActivity(string, uint64, int, int) (bridge.ActivityWindow, error) {
	return bridge.ActivityWindow{}, nil
}
func (p *modeProbe) SendInstruction(context.Context, string, string) error { return nil }
func (p *modeProbe) WatchInteraction(context.Context, string, bridge.SessionConfig) (<-chan bridge.Interaction, error) {
	return p.updates, nil
}

func TestExecutionModeDispatchesControlWithoutChangingProviderIdentity(t *testing.T) {
	interactive, structured := newModeProbe(), newModeProbe()
	provider := NewPresetExecutionModeProvider(interactive, structured, "review")
	if provider.ID() != "codex" || provider.InteractiveProvider() != interactive || !provider.SupportsExecutionMode("structured") || provider.SupportsExecutionMode("other") {
		t.Fatal("execution mode changed provider identity or accepted unknown mode")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := provider.BuildCommand(ctx, bridge.SessionConfig{SessionID: "interactive"}); err != nil || interactive.builds != 1 || structured.builds != 0 {
		t.Fatalf("interactive selection = %d/%d, %v", interactive.builds, structured.builds, err)
	}
	if _, err := provider.BuildCommand(ctx, bridge.SessionConfig{SessionID: "structured", Options: map[string]string{"execution_mode": "structured"}}); err != nil || structured.builds != 1 || structured.lastConfig.Options["permission_preset"] != "review" {
		t.Fatalf("structured selection/preset = %+v, %v", structured.lastConfig, err)
	}
	if _, err := provider.BuildCommand(ctx, bridge.SessionConfig{SessionID: "invalid", Options: map[string]string{"execution_mode": "unknown"}}); !errors.Is(err, bridge.ErrInvalidArgument) {
		t.Fatalf("invalid mode = %v", err)
	}
	if provider.AgentControlCapabilities("structured").ControlLevel != "partial" || provider.ActiveTurnID("structured") != "turn-1" {
		t.Fatal("structured capabilities or active turn were not delegated")
	}
	if provider.AgentControlCapabilities("missing").StructuredPromptSupported {
		t.Fatal("unknown session advertised control")
	}
	provider.SetAgentEventSink("structured", func(bridge.AgentEvent) error { return nil })
	if structured.sink == nil {
		t.Fatal("event sink was not delegated")
	}
	if turn, err := provider.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: "structured"}); err != nil || turn.TurnID != "turn-1" || !turn.ProviderAcknowledged {
		t.Fatalf("start turn = %+v, %v", turn, err)
	}
	if pending, err := provider.GetAgentPendingRequest("structured"); err != nil || pending.ID != "request-1" {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	if err := provider.DecideExactApproval(ctx, "structured", "request-1", 1, "digest", "approve_once"); err != nil || structured.decision != "approve_once" {
		t.Fatalf("exact decision = %q, %v", structured.decision, err)
	}
	if err := provider.DecideApproval(ctx, "structured", "request-1", "reject"); err != nil || structured.decision != "reject" {
		t.Fatalf("legacy decision = %q, %v", structured.decision, err)
	}
	if err := provider.AnswerExactQuestion(ctx, "structured", "request-1", 1, "digest", []string{"one", "two"}); err != nil || len(structured.answer) != 2 {
		t.Fatalf("typed answer = %v, %v", structured.answer, err)
	}
	if err := provider.RespondToInput(ctx, "structured", "request-1", "text"); err != nil || len(structured.answer) != 1 || structured.answer[0] != "text" {
		t.Fatalf("legacy answer = %v, %v", structured.answer, err)
	}
	if err := provider.InterruptTurn(ctx, "structured", "turn-1"); err != nil || structured.interruptID != "turn-1" {
		t.Fatalf("interruption = %q, %v", structured.interruptID, err)
	}
	if _, err := provider.ObserveActivity("structured", 0, 1, 100); err != nil {
		t.Fatal(err)
	}
	if err := provider.SendInstruction(ctx, "structured", "legacy"); err != nil {
		t.Fatal(err)
	}
	if updates, err := provider.WatchInteraction(ctx, "structured", bridge.SessionConfig{}); err != nil || updates != structured.updates {
		t.Fatalf("interaction watcher = %v, %v", updates, err)
	}
	if _, err := provider.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: "missing"}); !errors.Is(err, bridge.ErrRemoteResponseUnsupported) {
		t.Fatalf("unknown session control = %v", err)
	}
}

type guardedModeProbe struct {
	*modeProbe
	armed   string
	content string
	cancel  string
}

type requiredUnguardedModeProbe struct{ *modeProbe }

func (p *requiredUnguardedModeProbe) ObserveTerminal(bridge.TerminalSnapshot) bridge.TerminalObservation {
	return bridge.TerminalObservation{}
}
func (p *requiredUnguardedModeProbe) TerminalControlEnabled(string) bool      { return true }
func (p *requiredUnguardedModeProbe) TerminalPromptGuardRequired(string) bool { return true }

func (p *guardedModeProbe) ObserveTerminal(bridge.TerminalSnapshot) bridge.TerminalObservation {
	return bridge.TerminalObservation{}
}
func (p *guardedModeProbe) TerminalControlEnabled(string) bool      { return true }
func (p *guardedModeProbe) TerminalPromptGuardRequired(string) bool { return true }
func (p *guardedModeProbe) ArmTerminalPrompt(_ string, promptID, content string) error {
	p.armed, p.content = promptID, content
	return nil
}
func (p *guardedModeProbe) CancelTerminalPrompt(_ string, promptID string) { p.cancel = promptID }

func TestExecutionModeForwardsOnlySelectedTerminalPromptGuard(t *testing.T) {
	guarded := &guardedModeProbe{modeProbe: newModeProbe()}
	unguarded := newModeProbe()
	p := NewExecutionModeProvider(guarded, unguarded)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := p.BuildCommand(ctx, bridge.SessionConfig{SessionID: "interactive"}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.BuildCommand(ctx, bridge.SessionConfig{SessionID: "structured", Options: map[string]string{"execution_mode": "structured"}}); err != nil {
		t.Fatal(err)
	}
	if !p.TerminalPromptGuardAvailable("interactive") || !p.TerminalPromptGuardRequired("interactive") || !p.TerminalControlEnabled("interactive") {
		t.Fatal("interactive prompt guard or terminal control was lost through execution-mode wrapper")
	}
	if err := p.ArmTerminalPrompt("interactive", "prompt", "exact content"); err != nil {
		t.Fatal(err)
	}
	p.CancelTerminalPrompt("interactive", "prompt")
	if guarded.armed != "prompt" || guarded.content != "exact content" || guarded.cancel != "prompt" {
		t.Fatalf("guard was not forwarded: %+v", guarded)
	}
	if p.TerminalPromptGuardAvailable("structured") || p.TerminalPromptGuardRequired("structured") {
		t.Fatal("unguarded structured adapter was incorrectly marked guarded")
	}
	if err := p.ArmTerminalPrompt("structured", "prompt", "content"); !errors.Is(err, bridge.ErrTerminalStateUnknown) {
		t.Fatalf("missing guard did not fail closed: %v", err)
	}
	missing := NewExecutionModeProvider(&requiredUnguardedModeProbe{modeProbe: newModeProbe()}, unguarded)
	if _, err := missing.BuildCommand(ctx, bridge.SessionConfig{SessionID: "missing-guard"}); err != nil {
		t.Fatal(err)
	}
	if missing.TerminalControlEnabled("missing-guard") || missing.AgentControlCapabilities("missing-guard").StructuredPromptSupported {
		t.Fatal("required guard absent but remote prompt control remained advertised")
	}
}
