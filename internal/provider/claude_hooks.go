package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/claudehooks"
)

// ClaudeHooksProvider keeps the native terminal and observes session-local
// hooks. Observation works without a telemetry collector or remote service.
type ClaudeHooksProvider struct {
	*ClaudeProvider
	mu             sync.Mutex
	sessions       map[string]*claudehooks.Observer
	promptSafe     map[string]bool // blocking hook configured for this exact session
	promptCommand  map[string]string
	hookExecutable string // test override; production uses the running binary
}

// NewClaudeHooksProvider builds on ClaudeProvider so hooks mode accepts the
// same credential sources as the plain provider, mirroring how
// CodexAppServerProvider builds on CodexProvider.
func NewClaudeHooksProvider(cfg StdioConfig) *ClaudeHooksProvider {
	cfg.InteractionCapabilities = claudehooks.Capabilities()
	return &ClaudeHooksProvider{ClaudeProvider: NewClaudeProvider(cfg), sessions: make(map[string]*claudehooks.Observer), promptSafe: make(map[string]bool), promptCommand: make(map[string]string)}
}

func (p *ClaudeHooksProvider) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	cmd, err := p.StdioProvider.BuildCommand(ctx, cfg)
	if err != nil {
		return nil, err
	}
	executable := p.hookExecutable
	if executable == "" {
		executable, err = os.Executable()
		if err != nil {
			return nil, err
		}
	}
	observerCtx, cancel := context.WithCancel(ctx)
	blockOnFailure := claudeVersionAtLeast(ctx, cmd, 295)
	o, err := claudehooks.NewWithOptions(observerCtx, executable, claudehooks.Options{RemoteApproval: claudeRemoteApprovalEnabled(), DisableSuggestions: true, TranscriptProject: claudeTranscriptProject(cmd),
		EnableInterrupt: claudeSupportsInterrupt(ctx, cmd), BlockPromptFailure: blockOnFailure})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("claude session hooks: %w", err)
	}
	args, err := mergeClaudeSettings(cmd.Args, o.SettingsPath, cfg.RepoPath)
	if err != nil {
		cancel()
		return nil, err
	}
	cmd.Args = args
	promptCommand := claudePromptHookCommand(executable, o.ConfigPath)
	promptSafe := blockOnFailure && blockingPromptHookInstalled(o.SettingsPath, promptCommand)
	p.mu.Lock()
	if _, exists := p.sessions[cfg.SessionID]; exists {
		p.mu.Unlock()
		cancel()
		return nil, fmt.Errorf("claude observer already exists for session")
	}
	p.sessions[cfg.SessionID] = o
	p.promptSafe[cfg.SessionID] = promptSafe
	p.promptCommand[cfg.SessionID] = promptCommand
	p.mu.Unlock()
	go func() {
		<-observerCtx.Done()
		cancel()
		p.mu.Lock()
		delete(p.sessions, cfg.SessionID)
		delete(p.promptSafe, cfg.SessionID)
		delete(p.promptCommand, cfg.SessionID)
		p.mu.Unlock()
	}()
	return cmd, nil
}

// ClaudeRemoteApprovalEnv can disable the session-local exact Bash approval
// hook with "0". The hook keeps Claude's local dialog available; whichever
// controller answers first wins.
const ClaudeRemoteApprovalEnv = "BRIDGECTL_CLAUDE_REMOTE_APPROVAL"

func claudeRemoteApprovalEnabled() bool { return os.Getenv(ClaudeRemoteApprovalEnv) != "0" }

func claudeSupportsInterrupt(ctx context.Context, cmd *exec.Cmd) bool {
	return claudeVersionAtLeast(ctx, cmd, 335)
}

func claudeVersionAtLeast(ctx context.Context, launcher *exec.Cmd, minimumPatch int) bool {
	if launcher == nil || launcher.Path == "" || len(launcher.Args) == 0 {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	// A configured Node launcher has a script before the provider arguments.
	// Probing node alone would return Node's version and incorrectly enable
	// Claude hooks that older Claude releases do not support.
	prefix := codexLauncherPrefix(launcher)
	if prefix > len(launcher.Args) {
		return false
	}
	probeArgs := append(append([]string(nil), launcher.Args[1:prefix]...), "--version")
	probe := exec.CommandContext(probeCtx, launcher.Path, probeArgs...)
	probe.Env = launcher.Env
	probe.Dir = launcher.Dir
	output, err := probe.Output()
	if err != nil {
		return false
	}
	fields := strings.Fields(string(output))
	if len(fields) != 3 || fields[1] != "(Claude" || fields[2] != "Code)" {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(fields[0], "v"), ".")
	if len(parts) < 3 {
		return false
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	patch, patchErr := strconv.Atoi(parts[2])
	return majorErr == nil && minorErr == nil && patchErr == nil && (major > 2 || major == 2 && (minor > 1 || minor == 1 && patch >= minimumPatch))
}

// The generated settings are inspected after user settings are merged. This
// checks the actual launch manifest, not just the provider's version string.
// It is also rechecked before every remote PTY action so a removed or modified
// settings file cannot leave a previously advertised capability enabled.
func claudePromptHookCommand(executable, configPath string) string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	return quote(filepath.ToSlash(executable)) + " session report-claude-hook --config " + quote(filepath.ToSlash(configPath)) + " || exit 2"
}

func blockingPromptHookInstalled(path, expectedCommand string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Type      string `json:"type"`
				Command   string `json:"command"`
				OnFailure string `json:"onFailure"`
				Timeout   int    `json:"timeout"`
				Async     bool   `json:"async"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if json.Unmarshal(data, &settings) != nil {
		return false
	}
	for _, entry := range settings.Hooks["UserPromptSubmit"] {
		for _, hook := range entry.Hooks {
			if hook.Type == "command" && hook.OnFailure == "block" && hook.Timeout > 0 && !hook.Async && hook.Command == expectedCommand {
				return true
			}
		}
	}
	return false
}

func (p *ClaudeHooksProvider) ArmTerminalPrompt(sessionID, promptID, content string) error {
	p.mu.Lock()
	o := p.sessions[sessionID]
	p.mu.Unlock()
	if o == nil {
		return bridge.ErrTerminalStateUnknown
	}
	return o.ArmPrompt(promptID, content)
}

func (p *ClaudeHooksProvider) TerminalPromptGuardRequired(string) bool { return true }

func (p *ClaudeHooksProvider) CancelTerminalPrompt(sessionID, promptID string) {
	p.mu.Lock()
	o := p.sessions[sessionID]
	p.mu.Unlock()
	if o != nil {
		o.CancelPrompt(promptID)
	}
}

// DecideApproval delivers a remote decision to the session's waiting hook
// helper. The observer refuses it unless a helper is waiting for exactly this
// request, so a request already answered in the terminal is never re-answered.
func (p *ClaudeHooksProvider) DecideApproval(ctx context.Context, sessionID, pendingID, decision string) error {
	p.mu.Lock()
	o := p.sessions[sessionID]
	p.mu.Unlock()
	if o == nil {
		return bridge.ErrPendingRequestMismatch
	}
	return o.DecideContext(ctx, pendingID, decision)
}

// Legacy hook approvals remain available through the interactive API, but the
// hook cannot bind a decision to a typed exact request in agent control v1.
func (p *ClaudeHooksProvider) AgentControlCapabilities(sessionID string) bridge.AgentControlCapabilities {
	p.mu.Lock()
	o := p.sessions[sessionID]
	p.mu.Unlock()
	if o == nil {
		return bridge.AgentControlCapabilities{}
	}
	select {
	case <-o.Done:
		return bridge.AgentControlCapabilities{}
	default:
	}
	remotePrompt := p.TerminalControlEnabled(sessionID)
	return bridge.AgentControlCapabilities{ControlLevel: "partial", StructuredPromptSupported: remotePrompt,
		StructuredApprovalSupported: o.RemoteApprovalEnabled, RemoteResponseSupported: o.RemoteApprovalEnabled,
		StructuredQuestionsSupported: o.RemoteApprovalEnabled, PendingSummarySupported: o.RemoteApprovalEnabled, EventReplaySupported: true,
		StructuredMessagesSupported: true, StructuredResultsSupported: true, TurnInterruptionSupported: remotePrompt}
}

func (p *ClaudeHooksProvider) GetAgentPendingRequest(sessionID string) (*bridge.AgentPendingRequest, error) {
	p.mu.Lock()
	o := p.sessions[sessionID]
	p.mu.Unlock()
	if o == nil || !o.RemoteApprovalEnabled {
		return nil, bridge.ErrRemoteResponseUnsupported
	}
	approval, question := o.PendingExact(sessionID), o.PendingQuestion(sessionID)
	if approval != nil && question != nil {
		return nil, bridge.ErrRemoteResponseUnsupported
	}
	if approval != nil {
		return approval, nil
	}
	return question, nil
}

func (p *ClaudeHooksProvider) AnswerExactQuestion(ctx context.Context, sessionID, requestID string, revision uint64, digest string, answers []string) error {
	p.mu.Lock()
	o := p.sessions[sessionID]
	p.mu.Unlock()
	if o == nil || !o.RemoteApprovalEnabled {
		return bridge.ErrRemoteResponseUnsupported
	}
	pending := o.PendingQuestion(sessionID)
	if pending == nil || pending.ID != requestID || pending.Revision != revision || pending.Digest != digest ||
		(!pending.ExpiresAt.IsZero() && !pending.ExpiresAt.After(time.Now())) {
		return bridge.ErrStaleAgentRequest
	}
	return o.AnswerQuestionContext(ctx, requestID, answers)
}

func (p *ClaudeHooksProvider) DecideExactApproval(ctx context.Context, sessionID, requestID string, revision uint64, digest, decision string) error {
	p.mu.Lock()
	o := p.sessions[sessionID]
	p.mu.Unlock()
	if o == nil || !o.RemoteApprovalEnabled {
		return bridge.ErrRemoteResponseUnsupported
	}
	pending := o.PendingExact(sessionID)
	if pending == nil || pending.ID != requestID || pending.Revision != revision || pending.Digest != digest ||
		(!pending.ExpiresAt.IsZero() && !pending.ExpiresAt.After(time.Now())) {
		return bridge.ErrStaleAgentRequest
	}
	switch decision {
	case "approve_once":
		return o.DecideContext(ctx, requestID, "accept")
	case "reject":
		return o.DecideContext(ctx, requestID, "cancel")
	default:
		return bridge.ErrInvalidResponse
	}
}

func (p *ClaudeHooksProvider) ObserveTerminal(snapshot bridge.TerminalSnapshot) bridge.TerminalObservation {
	return claudeTerminalInterpreter(snapshot)
}

// Ctrl+C is handled as a stop-turn request by Claude Code's interactive
// terminal. A lone Esc can be consumed as the start of a terminal key
// sequence while Claude streams output, leaving the turn running.
func (p *ClaudeHooksProvider) TerminalInterruptSequence(string) []byte { return []byte{0x03} }

func (p *ClaudeHooksProvider) TerminalControlEnabled(sessionID string) bool {
	p.mu.Lock()
	o := p.sessions[sessionID]
	safe := p.promptSafe[sessionID]
	command := p.promptCommand[sessionID]
	p.mu.Unlock()
	if o == nil || !safe || !o.SessionStarted() || !blockingPromptHookInstalled(o.SettingsPath, command) {
		return false
	}
	select {
	case <-o.Done:
		return false
	default:
		return true
	}
}

func (p *ClaudeHooksProvider) WatchInteraction(_ context.Context, id string, _ bridge.SessionConfig) (<-chan bridge.Interaction, error) {
	p.mu.Lock()
	o := p.sessions[id]
	p.mu.Unlock()
	if o == nil {
		return nil, fmt.Errorf("claude: no hook observer for session %q", id)
	}
	return o.Updates, nil
}

// Preserve user CLI settings and hooks without modifying their source files.
func mergeClaudeSettings(args []string, generated, repo string) ([]string, error) {
	data, err := os.ReadFile(generated)
	if err != nil {
		return nil, err
	}
	var base map[string]json.RawMessage
	if err := json.Unmarshal(data, &base); err != nil {
		return nil, err
	}
	var hooks map[string][]json.RawMessage
	if err := json.Unmarshal(base["hooks"], &hooks); err != nil {
		return nil, err
	}
	merged := map[string]json.RawMessage{}
	for key, value := range base {
		if key != "hooks" {
			merged[key] = value
		}
	}
	var out []string
	var positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = args[i:]
			break
		}
		value := ""
		if arg == "--settings" {
			i++
			if i >= len(args) {
				return nil, fmt.Errorf("claude --settings requires a value")
			}
			value = args[i]
		} else if strings.HasPrefix(arg, "--settings=") {
			value = strings.TrimPrefix(arg, "--settings=")
		} else {
			out = append(out, arg)
			continue
		}
		data := []byte(value)
		if !strings.HasPrefix(strings.TrimSpace(value), "{") {
			path := value
			if !filepath.IsAbs(path) {
				path = filepath.Join(repo, path)
			}
			data, err = os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("read Claude settings: %w", err)
			}
		}
		var user map[string]json.RawMessage
		if err := json.Unmarshal(data, &user); err != nil || user == nil {
			return nil, fmt.Errorf("invalid Claude settings object")
		}
		for key, val := range user {
			if key == "hooks" {
				var additional map[string][]json.RawMessage
				if err := json.Unmarshal(val, &additional); err != nil {
					return nil, fmt.Errorf("invalid Claude hooks")
				}
				for event, entries := range additional {
					hooks[event] = append(entries, hooks[event]...)
				}
			} else {
				merged[key] = val
			}
		}
	}
	merged["hooks"], err = json.Marshal(hooks)
	if err != nil {
		return nil, err
	}
	data, err = json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(generated, data, 0o600); err != nil {
		return nil, err
	}
	return append(append(out, "--settings", generated), positional...), nil
}

func claudeTranscriptProject(cmd *exec.Cmd) string {
	var home, config string
	for _, variable := range cmd.Environ() {
		name, value, _ := strings.Cut(variable, "=")
		switch name {
		case "HOME":
			home = value
		case "CLAUDE_CONFIG_DIR":
			config = value
		}
	}
	if config == "" && filepath.IsAbs(home) {
		config = filepath.Join(home, ".claude")
	}
	if !filepath.IsAbs(config) || !filepath.IsAbs(cmd.Dir) {
		return ""
	}
	project := strings.Map(func(r rune) rune {
		if 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' {
			return r
		}
		return '-'
	}, filepath.Clean(cmd.Dir))
	return filepath.Join(config, "projects", project)
}

func (p *ClaudeHooksProvider) TerminalInterruptConfirmed(sessionID, promptID string, after time.Time, title string) bool {
	p.mu.Lock()
	observer := p.sessions[sessionID]
	p.mu.Unlock()
	return observer != nil && observer.InterruptConfirmed(promptID, after, title)
}

// Ctrl+L asks Claude to redraw without modifying draft or conversation.
func (p *ClaudeHooksProvider) TerminalComposerRedrawSequence(string) []byte {
	return []byte{0x0c}
}

// Ctrl+K is Claude's delete-to-end-of-current-line editing shortcut. It is
// used only after the supervisor has attributed the single occupied title
// and confirmed its cursor is at the start after a fresh redraw.
func (p *ClaudeHooksProvider) TerminalComposerClearTitleSequence(string) []byte {
	return []byte{0x0b}
}
