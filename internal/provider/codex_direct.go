package provider

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/codexapp"
)

// CodexDirectProvider runs the app-server as the session process and owns its
// thread directly. No terminal client or keystroke is required for control.
type CodexDirectProvider struct {
	*CodexProvider
	verifyConsole bool
	launcher      *CodexAppServerProvider
	mu            sync.Mutex
	sessions      map[string]*codexDirectSession
}

type codexDirectSession struct {
	endpoint         string
	observer         *codexapp.ResponseClient
	sink             func(bridge.AgentEvent) error
	questionsEnabled bool
}

func NewCodexDirectProvider(cfg StdioConfig) *CodexDirectProvider {
	return &CodexDirectProvider{CodexProvider: NewCodexProvider(cfg), launcher: NewCodexAppServerProvider(cfg), sessions: map[string]*codexDirectSession{}}
}

func (p *CodexDirectProvider) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	dir, err := os.MkdirTemp("", "bridgectl-codex-")
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(dir)
		}
	}()
	endpoint := "unix://" + filepath.Join(dir, "app.sock")
	app, tui, err := p.launcher.launchCommands(ctx, cfg, endpoint)
	if err != nil {
		return nil, err
	}
	if err := applyStructuredCodexOptions(app, tui, cfg.Options["permission_preset"]); err != nil {
		return nil, err
	}
	// This app-server is the PTY child, not a companion. The companion's
	// process-group flags conflict with pty.StartWithSize's controlling TTY.
	app.SysProcAttr = nil
	p.mu.Lock()
	p.sessions[cfg.SessionID] = &codexDirectSession{endpoint: endpoint, questionsEnabled: codexQuestionFeatureEnabled(app.Args)}
	p.mu.Unlock()
	go func() {
		<-ctx.Done()
		p.mu.Lock()
		delete(p.sessions, cfg.SessionID)
		p.mu.Unlock()
		_ = os.RemoveAll(dir)
	}()
	keep = true
	return app, nil
}

func codexQuestionFeatureEnabled(args []string) bool {
	enabled := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--enable" && i+1 < len(args) {
			i++
			if args[i] == "default_mode_request_user_input" {
				enabled = true
			}
		} else if args[i] == "--disable" && i+1 < len(args) {
			i++
			if args[i] == "default_mode_request_user_input" {
				enabled = false
			}
		} else if strings.HasPrefix(args[i], "--enable=") && strings.TrimPrefix(args[i], "--enable=") == "default_mode_request_user_input" {
			enabled = true
		} else if strings.HasPrefix(args[i], "--disable=") && strings.TrimPrefix(args[i], "--disable=") == "default_mode_request_user_input" {
			enabled = false
		}
	}
	return enabled
}

// The direct app-server has no TUI to receive launch flags. Translate only
// settings supported by app-server's -c configuration and reject everything
// else so a configured sandbox or approval policy cannot silently disappear.
func applyStructuredCodexOptions(app, tui *exec.Cmd, preset string) error {
	args := tui.Args[codexLauncherPrefix(tui):]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-c" || arg == "--config" || arg == "--enable" || arg == "--disable" {
			if i+1 >= len(args) {
				return fmt.Errorf("codex %s requires a value", arg)
			}
			if (arg == "-c" || arg == "--config") && !codexPresetConfigAllowed(args[i+1], preset) {
				return fmt.Errorf("codex structured mode rejects config override conflicting with %s permission preset", preset)
			}
			i++ // launchCommands already forwarded these.
			continue
		}
		if strings.HasPrefix(arg, "--config=") && !codexPresetConfigAllowed(strings.TrimPrefix(arg, "--config="), preset) {
			return fmt.Errorf("codex structured mode rejects config override conflicting with %s permission preset", preset)
		}
		if arg == "--strict-config" || strings.HasPrefix(arg, "--config=") || strings.HasPrefix(arg, "--enable=") || strings.HasPrefix(arg, "--disable=") {
			continue
		}
		key, value, found := "", "", false
		for _, option := range []struct{ flag, config string }{{"-m", "model"}, {"--model", "model"}, {"-s", "sandbox_mode"}, {"--sandbox", "sandbox_mode"}, {"-a", "approval_policy"}, {"--ask-for-approval", "approval_policy"}} {
			if arg == option.flag {
				if i+1 >= len(args) {
					return fmt.Errorf("codex %s requires a value", arg)
				}
				i++
				key, value, found = option.config, args[i], true
				break
			}
			if strings.HasPrefix(arg, option.flag+"=") && len(option.flag) > 2 {
				key, value, found = option.config, strings.TrimPrefix(arg, option.flag+"="), true
				break
			}
		}
		if !found {
			return fmt.Errorf("codex structured mode cannot preserve launch argument %q", arg)
		}
		if value == "" || strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("codex structured mode rejects invalid %s", key)
		}
		if key == "sandbox_mode" && value != "read-only" && value != "workspace-write" {
			return fmt.Errorf("codex structured mode rejects sandbox mode %q", value)
		}
		if key == "approval_policy" && value != "on-request" && value != "untrusted" {
			return fmt.Errorf("codex structured mode rejects approval policy %q", value)
		}
		if !codexPresetSettingAllowed(key, value, preset) {
			return fmt.Errorf("codex structured mode rejects %s=%q conflicting with %s permission preset", key, value, preset)
		}
		app.Args = append(app.Args, "-c", key+"="+strconv.Quote(value))
	}
	return nil
}

func codexPresetConfigAllowed(raw, preset string) bool {
	key, value, ok := strings.Cut(raw, "=")
	if !ok {
		return true // The app-server validates malformed configuration.
	}
	value = strings.Trim(strings.TrimSpace(value), "\"'")
	return codexPresetSettingAllowed(strings.TrimSpace(key), value, preset)
}

func codexPresetSettingAllowed(key, value, preset string) bool {
	if preset == "" || preset == "inherit" || key != "sandbox_mode" && key != "approval_policy" {
		return true
	}
	sandbox, approval := "workspace-write", "on-request"
	if preset == "review" {
		sandbox, approval = "read-only", "never"
	} else if preset != "edit" && preset != "balanced" {
		return false
	}
	if key == "sandbox_mode" {
		return value == sandbox
	}
	return value == approval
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
	p.mu.Lock()
	sink := s.sink
	p.mu.Unlock()
	client, err := codexapp.DirectStart(ctx, s.endpoint, id, cfg.RepoPath, sink, p.verifyConsole)
	if err != nil {
		return nil, err
	}
	client.SetQuestionSupport(s.questionsEnabled)
	p.mu.Lock()
	s.observer = client
	sink = s.sink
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

func (p *CodexDirectProvider) LocalReview(id string) (bridge.LocalReview, error) {
	c, err := p.observer(id)
	if err != nil {
		return bridge.LocalReview{}, err
	}
	return c.LocalReview(id)
}
func (p *CodexDirectProvider) ResolveLocal(ctx context.Context, r bridge.LocalReview, choice string) error {
	c, err := p.observer(r.SessionID)
	if err != nil {
		return err
	}
	return c.ResolveLocal(ctx, r, choice)
}
