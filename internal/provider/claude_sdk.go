package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
)

//go:embed claude_sdk_adapter.mjs
var claudeSDKAsset embed.FS

type ClaudeSDKProvider struct {
	*StdioProvider
	mu       sync.Mutex
	sessions map[string]*claudeSDKSession
}

type claudeSDKSession struct {
	mu            sync.Mutex
	endpoint      string
	token         string
	client        *http.Client
	sink          func(bridge.AgentEvent) error
	connected     bool
	disconnected  bool
	journalFailed bool
	activeTurnID  string
	cursor        uint64
	updates       chan bridge.Interaction
}

func (s *claudeSDKSession) controlUnavailable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.connected || s.journalFailed
}

func NewClaudeSDKProvider(cfg StdioConfig) *ClaudeSDKProvider {
	return &ClaudeSDKProvider{StdioProvider: NewStdioProvider(cfg), sessions: map[string]*claudeSDKSession{}}
}

func (p *ClaudeSDKProvider) Binary() string { return "node" }

func claudeSDKModuleRoot() (string, error) {
	if explicit := os.Getenv("BRIDGECTL_CLAUDE_SDK_MODULE_ROOT"); explicit != "" {
		if !filepath.IsAbs(explicit) {
			return "", errors.New("BRIDGECTL_CLAUDE_SDK_MODULE_ROOT must be absolute")
		}
		if _, err := os.Stat(filepath.Join(explicit, "node_modules", "@anthropic-ai", "claude-agent-sdk", "package.json")); err != nil {
			return "", fmt.Errorf("claude agent SDK is not installed in %s: %w", explicit, err)
		}
		return explicit, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	for _, candidate := range []string{filepath.Dir(executable), filepath.Dir(filepath.Dir(executable)), "/app"} {
		if _, err := os.Stat(filepath.Join(candidate, "node_modules", "@anthropic-ai", "claude-agent-sdk", "package.json")); err == nil {
			return candidate, nil
		}
	}
	return "", errors.New("claude agent SDK is not installed beside bridgectl; set BRIDGECTL_CLAUDE_SDK_MODULE_ROOT to its trusted package directory")
}

func (p *ClaudeSDKProvider) Health(ctx context.Context) error {
	return p.HealthWithEnv(ctx, os.Environ())
}
func (p *ClaudeSDKProvider) HealthWithEnv(_ context.Context, env []string) error {
	if _, err := exec.LookPath("node"); err != nil {
		return fmt.Errorf("node is required for Claude SDK: %w", err)
	}
	if _, err := claudeSDKModuleRoot(); err != nil {
		return err
	}
	if env == nil {
		env = os.Environ()
	}
	if envValue(env, "ANTHROPIC_API_KEY") == "" && envValue(env, "CLAUDE_CODE_USE_BEDROCK") == "" && envValue(env, "CLAUDE_CODE_USE_VERTEX") == "" {
		return errors.New("claude SDK structured mode requires API-billed Anthropic, Bedrock or Vertex credentials")
	}
	return nil
}
func (p *ClaudeSDKProvider) ValidateStartup(ctx context.Context) error { return p.Health(ctx) }
func (p *ClaudeSDKProvider) Version(context.Context) (string, error) {
	return "claude-agent-sdk@0.3.337", nil
}

func (p *ClaudeSDKProvider) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	sdkOptions, err := p.claudeSDKLaunchOptions(cfg)
	if err != nil {
		return nil, err
	}
	encodedOptions, err := json.Marshal(sdkOptions)
	if err != nil {
		return nil, err
	}
	root, err := claudeSDKModuleRoot()
	if err != nil {
		return nil, err
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return nil, err
	}
	port, err := freeLocalPort()
	if err != nil {
		return nil, err
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(random)
	asset, err := claudeSDKAsset.ReadFile("claude_sdk_adapter.mjs")
	if err != nil {
		return nil, err
	}
	script, err := os.CreateTemp("", "bridgectl-claude-sdk-*.mjs")
	if err != nil {
		return nil, err
	}
	if err := script.Chmod(0600); err != nil {
		_ = script.Close()
		_ = os.Remove(script.Name())
		return nil, err
	}
	if _, err := script.Write(asset); err != nil {
		_ = script.Close()
		_ = os.Remove(script.Name())
		return nil, err
	}
	if err := script.Close(); err != nil {
		_ = os.Remove(script.Name())
		return nil, err
	}
	go func() { <-ctx.Done(); _ = os.Remove(script.Name()) }()
	env := cfg.Env
	if env == nil {
		env = FilterEnv(os.Environ())
	}
	// The SDK must use API-billed credentials, never a subscription login.
	filtered := make([]string, 0, len(env)+6)
	for _, entry := range env {
		if !strings.HasPrefix(entry, "CLAUDE_CODE_OAUTH_TOKEN=") && !strings.HasPrefix(entry, "CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=") {
			filtered = append(filtered, entry)
		}
	}
	if envValue(filtered, "CLAUDE_CODE_USE_BEDROCK") != "" {
		filtered = claudeBedrockCredentials(filtered, os.Environ())
	}
	if !cfg.SecretWrapped && envValue(filtered, "ANTHROPIC_API_KEY") == "" && envValue(filtered, "CLAUDE_CODE_USE_BEDROCK") == "" && envValue(filtered, "CLAUDE_CODE_USE_VERTEX") == "" {
		_ = os.Remove(script.Name())
		return nil, errors.New("claude SDK structured mode requires API-billed Anthropic, Bedrock or Vertex credentials")
	}
	filtered = append(filtered, "BRIDGECTL_CLAUDE_SDK_MODULE_ROOT="+root, "BRIDGECTL_CLAUDE_SDK_TOKEN="+token,
		fmt.Sprintf("BRIDGECTL_CLAUDE_SDK_PORT=%d", port), "BRIDGECTL_CLAUDE_SDK_CWD="+cfg.RepoPath,
		"CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=1")
	filtered = append(filtered, "BRIDGECTL_CLAUDE_SDK_OPTIONS="+string(encodedOptions))
	if model := cfg.Options["model"]; model != "" && len(model) <= 256 {
		filtered = append(filtered, "BRIDGECTL_CLAUDE_SDK_MODEL="+model)
	}
	permissionMode := "default"
	if cfg.Options["permission_preset"] == "review" {
		permissionMode = "plan"
	}
	if cfg.Options["permission_preset"] == "edit" || cfg.Options["permission_preset"] == "balanced" {
		permissionMode = "acceptEdits"
	}
	filtered = append(filtered, "BRIDGECTL_CLAUDE_PERMISSION_MODE="+permissionMode)
	cmd := exec.CommandContext(ctx, node, script.Name())
	cmd.Dir, cmd.Env = cfg.RepoPath, filtered
	session := &claudeSDKSession{endpoint: fmt.Sprintf("http://127.0.0.1:%d", port), token: token, client: &http.Client{Timeout: 5 * time.Second}, updates: make(chan bridge.Interaction, 32)}
	p.mu.Lock()
	p.sessions[cfg.SessionID] = session
	p.mu.Unlock()
	go func() { <-ctx.Done(); p.mu.Lock(); delete(p.sessions, cfg.SessionID); p.mu.Unlock() }()
	return cmd, nil
}

// Repository setup removes ambient AWS secrets before executing setup scripts.
// The SDK child needs the selected Bedrock identity, so restore only AWS SDK
// credential inputs after setup has completed. Explicit child values win.
func claudeBedrockCredentials(child, host []string) []string {
	// Credential variables are one identity. Never fill a partially specified
	// child identity with unrelated host keys or a host session token.
	identity := map[string]bool{
		"AWS_ACCESS_KEY_ID": true, "AWS_SECRET_ACCESS_KEY": true,
		"AWS_SESSION_TOKEN": true, "AWS_SECURITY_TOKEN": true,
		"AWS_PROFILE": true, "AWS_WEB_IDENTITY_TOKEN_FILE": true,
		"AWS_ROLE_ARN":                           true,
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": true,
		"AWS_CONTAINER_CREDENTIALS_FULL_URI":     true,
		"AWS_CONTAINER_AUTHORIZATION_TOKEN":      true,
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": true,
	}
	childIdentity := false
	// FilterEnv intentionally removes the secret and token before setup, but
	// leaves an inherited access-key ID. Matching the host ID by itself is
	// evidence of that filtered identity, not an explicit child override.
	filteredInheritedKey := envValue(child, "AWS_ACCESS_KEY_ID") != "" &&
		envValue(child, "AWS_ACCESS_KEY_ID") == envValue(host, "AWS_ACCESS_KEY_ID")
	for key := range identity {
		if envValue(child, key) != "" && (key != "AWS_ACCESS_KEY_ID" || !filteredInheritedKey) {
			childIdentity = true
			break
		}
	}
	allowed := map[string]bool{
		"AWS_ACCESS_KEY_ID": true, "AWS_SECRET_ACCESS_KEY": true, "AWS_SESSION_TOKEN": true,
		"AWS_SECURITY_TOKEN": true, "AWS_PROFILE": true, "AWS_REGION": true,
		"AWS_DEFAULT_REGION": true, "AWS_SHARED_CREDENTIALS_FILE": true,
		"AWS_CONFIG_FILE": true, "AWS_WEB_IDENTITY_TOKEN_FILE": true,
		"AWS_ROLE_ARN": true, "AWS_ROLE_SESSION_NAME": true,
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": true, "AWS_CONTAINER_CREDENTIALS_FULL_URI": true,
		"AWS_CONTAINER_AUTHORIZATION_TOKEN": true, "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": true,
		"AWS_EC2_METADATA_DISABLED": true,
	}
	for _, entry := range host {
		key, value, ok := strings.Cut(entry, "=")
		if ok && allowed[key] && value != "" && envValue(child, key) == "" && (!childIdentity || !identity[key]) {
			child = append(child, entry)
		}
	}
	return child
}

func (p *ClaudeSDKProvider) session(id string) (*claudeSDKSession, error) {
	p.mu.Lock()
	session := p.sessions[id]
	p.mu.Unlock()
	if session == nil {
		return nil, bridge.ErrSessionNotFound
	}
	return session, nil
}

func (s *claudeSDKSession) request(ctx context.Context, method, path string, input any, out any) (int, error) {
	var data []byte
	if input != nil {
		var err error
		data, err = json.Marshal(input)
		if err != nil {
			return 0, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, s.endpoint+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if out != nil && resp.StatusCode == 200 {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (p *ClaudeSDKProvider) SetAgentEventSink(id string, sink func(bridge.AgentEvent) error) {
	session, err := p.session(id)
	if err != nil {
		return
	}
	session.mu.Lock()
	session.sink = sink
	session.mu.Unlock()
}

func (p *ClaudeSDKProvider) WatchInteraction(ctx context.Context, id string, _ bridge.SessionConfig) (<-chan bridge.Interaction, error) {
	session, err := p.session(id)
	if err != nil {
		return nil, err
	}
	if err := session.waitReady(ctx); err != nil {
		return nil, err
	}
	go session.watch(ctx, id)
	return session.updates, nil
}

func (s *claudeSDKSession) waitReady(ctx context.Context) error {
	readyCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		var health struct {
			Ready  bool `json:"ready"`
			Failed bool `json:"failed"`
		}
		code, err := s.request(readyCtx, http.MethodGet, "/health", nil, &health)
		if err == nil && code == http.StatusOK {
			if health.Failed {
				return errors.New("claude SDK adapter failed during startup")
			}
			if health.Ready {
				s.mu.Lock()
				s.connected = true
				s.mu.Unlock()
				return nil
			}
		}
		select {
		case <-readyCtx.Done():
			return fmt.Errorf("claude SDK adapter did not become ready: %w", readyCtx.Err())
		case <-ticker.C:
		}
	}
}

type claudeSDKEvent struct {
	Sequence  uint64            `json:"sequence"`
	Type      string            `json:"type"`
	Source    string            `json:"source"`
	TaskID    string            `json:"taskId"`
	PromptID  string            `json:"promptId"`
	TurnID    string            `json:"turnId"`
	RequestID string            `json:"requestId"`
	Payload   map[string]string `json:"payload"`
}

func (s *claudeSDKSession) watch(ctx context.Context, id string) {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	defer close(s.updates)
	sdkErrorObserved := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		var health struct {
			Ready        bool   `json:"ready"`
			Failed       bool   `json:"failed"`
			ActiveTurnID string `json:"activeTurnId"`
		}
		code, err := s.request(ctx, http.MethodGet, "/health", nil, &health)
		if err != nil || code != 200 {
			if !s.noteTransportLoss(ctx, id) {
				return
			}
			continue
		}
		s.mu.Lock()
		wasConnected := s.connected
		previousTurnID := s.activeTurnID
		after := s.cursor
		if health.Failed {
			s.connected = false
			s.activeTurnID = ""
		}
		s.mu.Unlock()
		var page struct {
			Events []claudeSDKEvent `json:"events"`
			Gap    bool             `json:"gap"`
			Last   uint64           `json:"last"`
		}
		code, err = s.request(ctx, http.MethodGet, fmt.Sprintf("/events?after=%d", after), nil, &page)
		if err != nil || code != 200 {
			if health.Failed {
				s.publish(ctx, bridge.InteractionUnknown, nil)
				return
			}
			if !s.noteTransportLoss(ctx, id) {
				return
			}
			continue
		}
		if page.Gap {
			s.mu.Lock()
			alreadyFailed := s.journalFailed
			s.journalFailed = true
			sink := s.sink
			s.mu.Unlock()
			if sink != nil && !alreadyFailed {
				_ = sink(bridge.AgentEvent{SessionID: id, Provider: "claude", Source: "observation", Type: "agent.error", Payload: map[string]string{"code": "upstream_event_gap"}})
			}
			s.publish(ctx, bridge.InteractionUnknown, nil)
			if health.Failed {
				return
			}
			continue
		}
		if !health.Failed && !s.noteTransportRecovery(ctx, id) {
			return
		}
		s.mu.Lock()
		s.connected = !health.Failed
		s.activeTurnID = health.ActiveTurnID
		s.mu.Unlock()
		for _, event := range page.Events {
			if event.Sequence <= after {
				continue
			}
			idempotentID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(id+"/claude/"+fmt.Sprint(event.Sequence))).String()
			normalized := bridge.AgentEvent{EventID: idempotentID, SessionID: id, Provider: "claude", TaskID: event.TaskID, PromptID: event.PromptID,
				TurnID: event.TurnID, RequestID: event.RequestID, Source: event.Source, Type: event.Type, Payload: event.Payload}
			s.mu.Lock()
			sink := s.sink
			s.mu.Unlock()
			if sink != nil {
				if err := sink(normalized); err != nil {
					s.mu.Lock()
					s.journalFailed = true
					s.mu.Unlock()
					s.publish(ctx, bridge.InteractionUnknown, nil)
					return
				}
			}
			s.mu.Lock()
			s.cursor = event.Sequence
			s.mu.Unlock()
			if event.Type == "agent.error" {
				sdkErrorObserved = true
			}
			s.interactionFor(ctx, id, event)
		}
		if !health.Failed && len(page.Events) == 0 && (!wasConnected || previousTurnID != health.ActiveTurnID) {
			s.reconcileHealth(ctx, health.ActiveTurnID)
		}
		if health.Failed {
			s.mu.Lock()
			fullyDrained := s.cursor >= page.Last
			s.mu.Unlock()
			if fullyDrained {
				if !sdkErrorObserved {
					s.mu.Lock()
					sink := s.sink
					s.mu.Unlock()
					if sink != nil {
						_ = sink(bridge.AgentEvent{SessionID: id, Provider: "claude", Source: "observation", Type: "agent.error", Payload: map[string]string{"code": "sdk_stream_failed"}})
					}
				}
				s.publish(ctx, bridge.InteractionUnknown, nil)
				return
			}
		}
	}
}

func (s *claudeSDKSession) noteTransportLoss(ctx context.Context, id string) bool {
	s.mu.Lock()
	emit := s.connected && !s.disconnected
	s.disconnected = s.disconnected || s.connected
	s.connected = false
	s.activeTurnID = ""
	sink := s.sink
	s.mu.Unlock()
	if emit && sink != nil {
		if err := sink(bridge.AgentEvent{SessionID: id, Provider: "claude", Source: "observation",
			Verification: "observed_transition", Type: "session.disconnected", Payload: map[string]string{"code": "sdk_transport_unavailable"}}); err != nil {
			s.mu.Lock()
			s.journalFailed = true
			s.mu.Unlock()
			s.publish(ctx, bridge.InteractionUnknown, nil)
			return false
		}
	}
	if emit {
		s.publish(ctx, bridge.InteractionUnknown, nil)
	}
	return true
}

func (s *claudeSDKSession) noteTransportRecovery(ctx context.Context, id string) bool {
	s.mu.Lock()
	recovering := s.disconnected
	sink := s.sink
	s.mu.Unlock()
	if !recovering {
		return true
	}
	if sink != nil {
		if err := sink(bridge.AgentEvent{SessionID: id, Provider: "claude", Source: "observation",
			Verification: "observed_transition", Type: "session.reconnected"}); err != nil {
			s.mu.Lock()
			s.journalFailed = true
			s.mu.Unlock()
			s.publish(ctx, bridge.InteractionUnknown, nil)
			return false
		}
	}
	s.mu.Lock()
	s.disconnected = false
	s.mu.Unlock()
	return true
}

func (s *claudeSDKSession) reconcileHealth(ctx context.Context, activeTurnID string) {
	if activeTurnID == "" {
		s.publish(ctx, bridge.InteractionIdle, nil)
		return
	}
	var response struct {
		Request *struct {
			ID       string `json:"id"`
			Type     string `json:"type"`
			Question string `json:"question"`
			Command  string `json:"command"`
		} `json:"request"`
	}
	code, err := s.request(ctx, http.MethodGet, "/pending", nil, &response)
	if err != nil || code != 200 {
		s.publish(ctx, bridge.InteractionUnknown, nil)
		return
	}
	if response.Request == nil {
		s.publish(ctx, bridge.InteractionWorking, nil)
		return
	}
	switch response.Request.Type {
	case "input":
		s.publish(ctx, bridge.InteractionWaitingForInput, &bridge.PendingRequest{ID: response.Request.ID, Type: bridge.PendingRequestInput, Summary: response.Request.Question})
	case "approval":
		s.publish(ctx, bridge.InteractionWaitingForApproval, &bridge.PendingRequest{ID: response.Request.ID, Type: bridge.PendingRequestApproval, Summary: response.Request.Command})
	default:
		s.publish(ctx, bridge.InteractionUnknown, nil)
	}
}

func (s *claudeSDKSession) publish(ctx context.Context, state bridge.InteractionStateValue, pending *bridge.PendingRequest) {
	interaction := bridge.Interaction{State: state, Pending: pending, Evidence: bridge.InteractionEvidence{Source: "claude-agent-sdk", Capability: bridge.InteractionCapabilities{InteractionStateSupported: true, ApprovalStateSupported: true, PendingSummarySupported: true, RemoteResponseSupported: true, StructuredApprovalSupported: true}}}
	select {
	case s.updates <- interaction:
	case <-ctx.Done():
	}
}

func (s *claudeSDKSession) interactionFor(ctx context.Context, id string, event claudeSDKEvent) {
	switch event.Type {
	case "session.ready", "turn.completed", "turn.failed", "turn.interrupted":
		if event.Type != "session.ready" {
			s.mu.Lock()
			if s.activeTurnID == event.TurnID {
				s.activeTurnID = ""
			}
			s.mu.Unlock()
		}
		s.publish(ctx, bridge.InteractionIdle, nil)
	case "turn.started", "question.answered", "question.expired", "approval.approved", "approval.rejected", "approval.expired":
		s.publish(ctx, bridge.InteractionWorking, nil)
	case "question.requested", "approval.requested":
		var response struct {
			Request *struct {
				ID       string `json:"id"`
				Question string `json:"question"`
				Command  string `json:"command"`
			} `json:"request"`
		}
		if code, err := s.request(ctx, http.MethodGet, "/pending", nil, &response); err != nil || code != 200 || response.Request == nil {
			return
		}
		kind, state, summary := bridge.PendingRequestInput, bridge.InteractionWaitingForInput, response.Request.Question
		if event.Type == "approval.requested" {
			kind, state, summary = bridge.PendingRequestApproval, bridge.InteractionWaitingForApproval, response.Request.Command
		}
		s.publish(ctx, state, &bridge.PendingRequest{ID: response.Request.ID, Type: kind, Summary: summary})
	case "session.disconnected", "agent.error":
		s.publish(ctx, bridge.InteractionUnknown, nil)
	}
}

func (p *ClaudeSDKProvider) InteractionCapabilities() bridge.InteractionCapabilities {
	return bridge.InteractionCapabilities{InteractionStateSupported: true, ApprovalStateSupported: true, PendingSummarySupported: true, RemoteResponseSupported: true, StructuredApprovalSupported: true}
}

func (p *ClaudeSDKProvider) AgentControlCapabilities(id string) bridge.AgentControlCapabilities {
	s, err := p.session(id)
	if err != nil {
		return bridge.AgentControlCapabilities{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.connected {
		return bridge.AgentControlCapabilities{}
	}
	if s.journalFailed {
		return bridge.AgentControlCapabilities{ControlLevel: "observation_only"}
	}
	return bridge.AgentControlCapabilities{ControlLevel: "partial", StructuredMessagesSupported: true, StructuredPromptSupported: true,
		PromptAcknowledgementSupported: true, StructuredQuestionsSupported: true, StructuredApprovalSupported: true,
		PendingSummarySupported: true, RemoteResponseSupported: true, TurnInterruptionSupported: true,
		EventReplaySupported: s.sink != nil && !s.journalFailed, StructuredResultsSupported: true}
}

func (p *ClaudeSDKProvider) ActiveTurnID(id string) string {
	s, err := p.session(id)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeTurnID
}

func (p *ClaudeSDKProvider) StartAgentTurn(ctx context.Context, prompt bridge.AgentPrompt) (bridge.AgentTurnStartResult, error) {
	s, err := p.session(prompt.SessionID)
	if err != nil {
		return bridge.AgentTurnStartResult{}, err
	}
	if s.controlUnavailable() {
		return bridge.AgentTurnStartResult{}, bridge.ErrRemoteResponseUnsupported
	}
	var response struct {
		TurnID               string `json:"turnId"`
		ProviderAcknowledged bool   `json:"providerAcknowledged"`
	}
	code, err := s.request(ctx, http.MethodPost, "/prompt", map[string]string{"content": prompt.Content, "promptId": prompt.PromptID, "taskId": prompt.TaskID}, &response)
	if err != nil {
		return bridge.AgentTurnStartResult{}, bridge.ErrProviderDeliveryUnknown
	}
	if code == 409 {
		return bridge.AgentTurnStartResult{}, bridge.ErrPendingRequestMismatch
	}
	if code == 400 {
		return bridge.AgentTurnStartResult{}, bridge.ErrInvalidArgument
	}
	if code != 200 || response.TurnID == "" {
		return bridge.AgentTurnStartResult{}, bridge.ErrProviderDeliveryUnknown
	}
	return bridge.AgentTurnStartResult{TurnID: response.TurnID, ProviderAcknowledged: response.ProviderAcknowledged}, nil
}

func (p *ClaudeSDKProvider) GetAgentPendingRequest(id string) (*bridge.AgentPendingRequest, error) {
	s, err := p.session(id)
	if err != nil {
		return nil, err
	}
	var response struct {
		Request *struct {
			ID                 string    `json:"id"`
			Revision           uint64    `json:"revision"`
			Digest             string    `json:"digest"`
			Type               string    `json:"type"`
			SessionID          string    `json:"sessionId"`
			TaskID             string    `json:"taskId"`
			PromptID           string    `json:"promptId"`
			TurnID             string    `json:"turnId"`
			Question           string    `json:"question"`
			Choices            []string  `json:"choices"`
			MultipleChoice     bool      `json:"multipleChoice"`
			FreeTextSupported  bool      `json:"freeTextSupported"`
			Command            string    `json:"command"`
			WorkingDirectory   string    `json:"workingDirectory"`
			PermissionScope    string    `json:"permissionScope"`
			Justification      string    `json:"justification"`
			AvailableDecisions []string  `json:"availableDecisions"`
			CreatedAt          time.Time `json:"createdAt"`
		} `json:"request"`
	}
	code, err := s.request(context.Background(), http.MethodGet, "/pending", nil, &response)
	if err != nil || code != 200 {
		return nil, bridge.ErrProviderDeliveryUnknown
	}
	if response.Request == nil {
		return nil, nil
	}
	r := response.Request
	return &bridge.AgentPendingRequest{ID: r.ID, Revision: r.Revision, Digest: r.Digest, Type: bridge.PendingRequestType(r.Type), SessionID: id,
		TaskID: r.TaskID, PromptID: r.PromptID, TurnID: r.TurnID, Question: r.Question, Choices: r.Choices, MultipleChoice: r.MultipleChoice,
		FreeTextSupported: r.FreeTextSupported, Command: r.Command, WorkingDirectory: r.WorkingDirectory, PermissionScope: r.PermissionScope,
		Justification: r.Justification, AvailableDecisions: r.AvailableDecisions, CreatedAt: r.CreatedAt}, nil
}

func (p *ClaudeSDKProvider) DecideExactApproval(ctx context.Context, id, requestID string, revision uint64, digest, decision string) error {
	s, err := p.session(id)
	if err != nil {
		return err
	}
	if s.controlUnavailable() {
		return bridge.ErrRemoteResponseUnsupported
	}
	code, err := s.request(ctx, http.MethodPost, "/decision", map[string]any{"requestId": requestID, "revision": revision, "digest": digest, "decision": decision}, nil)
	if err != nil {
		return bridge.ErrProviderDeliveryUnknown
	}
	if code == 409 {
		return bridge.ErrStaleAgentRequest
	}
	if code != 200 {
		return bridge.ErrRemoteResponseUnsupported
	}
	return nil
}

func (p *ClaudeSDKProvider) DecideApproval(ctx context.Context, id, requestID, decision string) error {
	pending, err := p.GetAgentPendingRequest(id)
	if err != nil {
		return err
	}
	if pending == nil || pending.ID != requestID {
		return bridge.ErrStaleAgentRequest
	}
	switch decision {
	case "accept":
		decision = "approve_once"
	case "cancel":
		decision = "reject"
	default:
		return bridge.ErrInvalidResponse
	}
	return p.DecideExactApproval(ctx, id, requestID, pending.Revision, pending.Digest, decision)
}

func (p *ClaudeSDKProvider) RespondToInput(ctx context.Context, id, requestID, text string) error {
	pending, err := p.GetAgentPendingRequest(id)
	if err != nil {
		return err
	}
	if pending == nil || pending.ID != requestID || pending.Type != bridge.PendingRequestInput {
		return bridge.ErrStaleAgentRequest
	}
	s, err := p.session(id)
	if err != nil {
		return err
	}
	code, err := s.request(ctx, http.MethodPost, "/answer", map[string]any{"requestId": requestID, "revision": pending.Revision, "digest": pending.Digest, "answers": []string{text}}, nil)
	if err != nil {
		return bridge.ErrProviderDeliveryUnknown
	}
	if code == 409 {
		return bridge.ErrStaleAgentRequest
	}
	if code != 200 {
		return bridge.ErrInvalidResponse
	}
	return nil
}

func (p *ClaudeSDKProvider) AnswerExactQuestion(ctx context.Context, id, requestID string, revision uint64, digest string, answers []string) error {
	s, err := p.session(id)
	if err != nil {
		return err
	}
	if s.controlUnavailable() {
		return bridge.ErrRemoteResponseUnsupported
	}
	code, err := s.request(ctx, http.MethodPost, "/answer", map[string]any{"requestId": requestID, "revision": revision, "digest": digest, "answers": answers}, nil)
	if err != nil {
		return bridge.ErrProviderDeliveryUnknown
	}
	if code == 409 {
		return bridge.ErrStaleAgentRequest
	}
	if code != 200 {
		return bridge.ErrInvalidResponse
	}
	return nil
}

func (p *ClaudeSDKProvider) InterruptTurn(ctx context.Context, id, turnID string) error {
	s, err := p.session(id)
	if err != nil {
		return err
	}
	if s.controlUnavailable() {
		return bridge.ErrRemoteResponseUnsupported
	}
	code, err := s.request(ctx, http.MethodPost, "/interrupt", map[string]string{"turnId": turnID}, nil)
	if err != nil {
		return bridge.ErrProviderDeliveryUnknown
	}
	if code == 409 {
		return bridge.ErrPendingRequestMismatch
	}
	if code != 200 {
		return bridge.ErrProviderDeliveryUnknown
	}
	return nil
}

var _ bridge.Provider = (*ClaudeSDKProvider)(nil)
var _ bridge.AgentTurnStarter = (*ClaudeSDKProvider)(nil)
var _ bridge.AgentPendingRequestProvider = (*ClaudeSDKProvider)(nil)
var _ bridge.ExactApprovalDecider = (*ClaudeSDKProvider)(nil)
var _ bridge.TurnInterrupter = (*ClaudeSDKProvider)(nil)
var _ bridge.AgentEventSinkProvider = (*ClaudeSDKProvider)(nil)
