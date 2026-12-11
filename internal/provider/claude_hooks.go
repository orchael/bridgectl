package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	hookExecutable string // test override; production uses the running binary
}

// NewClaudeHooksProvider builds on ClaudeProvider so hooks mode accepts the
// same credential sources as the plain provider, mirroring how
// CodexAppServerProvider builds on CodexProvider.
func NewClaudeHooksProvider(cfg StdioConfig) *ClaudeHooksProvider {
	cfg.InteractionCapabilities = claudehooks.Capabilities()
	return &ClaudeHooksProvider{ClaudeProvider: NewClaudeProvider(cfg), sessions: make(map[string]*claudehooks.Observer)}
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
	o, err := claudehooks.NewWithOptions(observerCtx, executable, claudehooks.Options{RemoteApproval: claudeRemoteApprovalEnabled(), DisableSuggestions: true})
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
	p.mu.Lock()
	if _, exists := p.sessions[cfg.SessionID]; exists {
		p.mu.Unlock()
		cancel()
		return nil, fmt.Errorf("claude observer already exists for session")
	}
	p.sessions[cfg.SessionID] = o
	p.mu.Unlock()
	go func() {
		<-observerCtx.Done()
		cancel()
		p.mu.Lock()
		delete(p.sessions, cfg.SessionID)
		p.mu.Unlock()
	}()
	return cmd, nil
}

// ClaudeRemoteApprovalEnv can disable the session-local exact Bash approval
// hook with "0". The hook keeps Claude's local dialog available; whichever
// controller answers first wins.
const ClaudeRemoteApprovalEnv = "BRIDGECTL_CLAUDE_REMOTE_APPROVAL"

func claudeRemoteApprovalEnabled() bool { return os.Getenv(ClaudeRemoteApprovalEnv) != "0" }

// DecideApproval delivers a remote decision to the session's waiting hook
// helper. The observer refuses it unless a helper is waiting for exactly this
// request, so a request already answered in the terminal is never re-answered.
func (p *ClaudeHooksProvider) DecideApproval(_ context.Context, sessionID, pendingID, decision string) error {
	p.mu.Lock()
	o := p.sessions[sessionID]
	p.mu.Unlock()
	if o == nil {
		return bridge.ErrPendingRequestMismatch
	}
	return o.Decide(pendingID, decision)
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
	return bridge.AgentControlCapabilities{ControlLevel: "partial", StructuredPromptSupported: true,
		StructuredApprovalSupported: o.RemoteApprovalEnabled, RemoteResponseSupported: o.RemoteApprovalEnabled,
		StructuredQuestionsSupported: o.RemoteApprovalEnabled, PendingSummarySupported: o.RemoteApprovalEnabled, EventReplaySupported: true,
		StructuredMessagesSupported: true, StructuredResultsSupported: true, TurnInterruptionSupported: true}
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

func (p *ClaudeHooksProvider) AnswerExactQuestion(_ context.Context, sessionID, requestID string, revision uint64, digest string, answers []string) error {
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
	return o.AnswerQuestion(requestID, answers)
}

func (p *ClaudeHooksProvider) DecideExactApproval(_ context.Context, sessionID, requestID string, revision uint64, digest, decision string) error {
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
		return o.Decide(requestID, "accept")
	case "reject":
		return o.Decide(requestID, "cancel")
	default:
		return bridge.ErrInvalidResponse
	}
}

func (p *ClaudeHooksProvider) ObserveTerminal(snapshot bridge.TerminalSnapshot) bridge.TerminalObservation {
	return claudeTerminalInterpreter(snapshot)
}

// Esc is Claude Code's documented stop-turn key in interactive mode.
func (p *ClaudeHooksProvider) TerminalInterruptSequence(string) []byte { return []byte{0x1b} }

func (p *ClaudeHooksProvider) TerminalControlEnabled(sessionID string) bool {
	p.mu.Lock()
	o := p.sessions[sessionID]
	p.mu.Unlock()
	if o == nil {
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
