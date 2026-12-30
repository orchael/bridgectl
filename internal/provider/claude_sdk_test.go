package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestClaudeSDKHealthReconciliationRestoresPendingState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pending" {
			_, _ = w.Write([]byte(`{"request":{"id":"question-1","type":"input","question":"Which color?"}}`))
		}
	}))
	defer server.Close()
	s := &claudeSDKSession{endpoint: server.URL, token: "test", client: server.Client(), updates: make(chan bridge.Interaction, 2)}
	s.reconcileHealth(context.Background(), "turn-1")
	select {
	case update := <-s.updates:
		if update.State != bridge.InteractionWaitingForInput || update.Pending == nil || update.Pending.ID != "question-1" {
			t.Fatalf("recovered state = %+v", update)
		}
	default:
		t.Fatal("health recovery did not publish pending state")
	}
	s.reconcileHealth(context.Background(), "")
	if update := <-s.updates; update.State != bridge.InteractionIdle || update.Pending != nil {
		t.Fatalf("idle recovery = %+v", update)
	}
}

func TestClaudeSDKWatchWaitsForReadyBeforeControl(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/prompt" {
			_, _ = w.Write([]byte(`{"turnId":"first-turn","providerAcknowledged":false}`))
			return
		}
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"ready":false}`))
			return
		}
		_, _ = w.Write([]byte(`{"ready":true}`))
	}))
	defer server.Close()
	p := NewClaudeSDKProvider(StdioConfig{})
	p.sessions["s"] = &claudeSDKSession{endpoint: server.URL, client: server.Client(), updates: make(chan bridge.Interaction, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := p.WatchInteraction(ctx, "s", bridge.SessionConfig{}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() < 2 || !p.AgentControlCapabilities("s").StructuredPromptSupported {
		t.Fatalf("control returned before readiness: calls=%d", calls.Load())
	}
	turn, err := p.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: "s", PromptID: "first-prompt", TaskID: "task", Content: "hello"})
	if err != nil || turn.TurnID != "first-turn" {
		t.Fatalf("immediate prompt after startup = %+v, %v", turn, err)
	}
}

func TestClaudeSDKWatchRejectsFailedStartup(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ready":false,"failed":true}`))
	}))
	defer server.Close()
	p := NewClaudeSDKProvider(StdioConfig{})
	p.sessions["s"] = &claudeSDKSession{endpoint: server.URL, client: server.Client(), updates: make(chan bridge.Interaction, 1)}
	if _, err := p.WatchInteraction(context.Background(), "s", bridge.SessionConfig{}); err == nil {
		t.Fatal("failed SDK adapter was reported ready")
	}
}

func TestClaudeSDKBedrockCredentialsOnlyRestoreSelectedIdentity(t *testing.T) {
	child := []string{"CLAUDE_CODE_USE_BEDROCK=1", "AWS_REGION=us-east-1"}
	host := []string{"AWS_REGION=us-west-2", "AWS_ACCESS_KEY_ID=test-key", "AWS_SECRET_ACCESS_KEY=test-secret", "AWS_SESSION_TOKEN=test-token", "UNRELATED_SECRET=do-not-pass"}
	got := claudeBedrockCredentials(child, host)
	if envValue(got, "AWS_REGION") != "us-east-1" || envValue(got, "AWS_ACCESS_KEY_ID") != "test-key" || envValue(got, "AWS_SECRET_ACCESS_KEY") != "test-secret" || envValue(got, "AWS_SESSION_TOKEN") != "test-token" || envValue(got, "UNRELATED_SECRET") != "" {
		t.Fatalf("Bedrock environment lost selected identity or included unrelated secret: %v", got)
	}
}

func TestClaudeSDKBedrockCredentialsDoNotMixChildAndHostIdentities(t *testing.T) {
	host := []string{"AWS_ACCESS_KEY_ID=host-key", "AWS_SECRET_ACCESS_KEY=host-secret", "AWS_SESSION_TOKEN=host-token", "AWS_REGION=us-west-2"}
	for _, child := range [][]string{
		{"AWS_ACCESS_KEY_ID=child-key", "AWS_SECRET_ACCESS_KEY=child-secret"},
		{"AWS_PROFILE=child-profile"},
		{"AWS_ACCESS_KEY_ID=partial-child-key"},
	} {
		got := claudeBedrockCredentials(child, host)
		if envValue(got, "AWS_SESSION_TOKEN") != "" || envValue(got, "AWS_ACCESS_KEY_ID") == "host-key" || envValue(got, "AWS_SECRET_ACCESS_KEY") == "host-secret" || envValue(got, "AWS_REGION") != "us-west-2" {
			t.Fatalf("mixed credentials for child %v: %v", child, got)
		}
	}
}

func TestClaudeSDKRestoresFilteredInheritedBedrockKey(t *testing.T) {
	host := []string{"CLAUDE_CODE_USE_BEDROCK=1", "AWS_ACCESS_KEY_ID=host-key", "AWS_SECRET_ACCESS_KEY=host-secret", "AWS_SESSION_TOKEN=host-token", "AWS_REGION=us-east-1"}
	child := FilterEnv(host)
	if envValue(child, "AWS_ACCESS_KEY_ID") == "" || envValue(child, "AWS_SECRET_ACCESS_KEY") != "" {
		t.Fatal("fixture does not reproduce the filtered inherited key")
	}
	got := claudeBedrockCredentials(child, host)
	if envValue(got, "AWS_ACCESS_KEY_ID") != "host-key" || envValue(got, "AWS_SECRET_ACCESS_KEY") != "host-secret" || envValue(got, "AWS_SESSION_TOKEN") != "host-token" {
		t.Fatal("matching inherited Bedrock identity was not restored atomically")
	}
}

func TestClaudeSDKControlTransport(t *testing.T) {
	var mu sync.Mutex
	status := 200
	missingContext := false
	calls := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		calls[r.URL.Path]++
		code := status
		missing := missingContext
		mu.Unlock()
		if code != 200 {
			w.WriteHeader(code)
			return
		}
		switch r.URL.Path {
		case "/prompt":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["content"] != "Review this code" || body["promptId"] != "p" || body["taskId"] != "task" {
				t.Errorf("prompt body = %v", body)
			}
			_, _ = w.Write([]byte(`{"turnId":"turn-1","providerAcknowledged":false}`))
		case "/pending":
			if missing {
				_, _ = w.Write([]byte(`{"request":{"type":"input","question":"Choose a color","choices":["Blue","Red"]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"request":{"id":"req-1","revision":2,"digest":"` + strings.Repeat("a", 64) + `","type":"input","taskId":"task","promptId":"p","turnId":"turn-1","question":"Choose a color","choices":["Blue","Red"],"justification":"{\"header\":\"Palette\",\"choiceDescriptions\":[\"Ocean\",\"Rose\"]}"}}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer server.Close()
	provider := NewClaudeSDKProvider(StdioConfig{})
	session := &claudeSDKSession{endpoint: server.URL, token: "test-token", client: server.Client(), connected: true, activeTurnID: "turn-1", updates: make(chan bridge.Interaction, 4), sink: func(bridge.AgentEvent) error { return nil }}
	provider.sessions["s"] = session
	ctx := context.Background()
	caps := provider.AgentControlCapabilities("s")
	if caps.ControlLevel != "partial" || !caps.StructuredPromptSupported || !caps.EventReplaySupported || caps.SessionResumeSupported || caps.StructuredApprovalSupported || provider.ActiveTurnID("s") != "turn-1" {
		t.Fatalf("unexpected capability/turn state: %+v", caps)
	}
	turn, err := provider.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: "s", PromptID: "p", TaskID: "task", Content: "Review this code"})
	if err != nil || turn.TurnID != "turn-1" || turn.ProviderAcknowledged {
		t.Fatalf("turn = %+v, %v", turn, err)
	}
	pending, err := provider.GetAgentPendingRequest("s")
	if err != nil || pending.ID != "req-1" || pending.Revision != 2 || pending.Type != bridge.PendingRequestInput || pending.Question != "Choose a color" || pending.Justification != `{"header":"Palette","choiceDescriptions":["Ocean","Rose"]}` {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	mu.Lock()
	missingContext = true
	mu.Unlock()
	if _, err := provider.GetAgentPendingRequest("s"); !errors.Is(err, bridge.ErrRemoteResponseUnsupported) {
		t.Fatalf("missing SDK question context accepted: %v", err)
	}
	mu.Lock()
	missingContext = false
	mu.Unlock()
	if err := provider.DecideExactApproval(ctx, "s", pending.ID, pending.Revision, pending.Digest, "approve_once"); !errors.Is(err, bridge.ErrRemoteResponseUnsupported) {
		t.Fatalf("SDK exact approval must fail closed: %v", err)
	}
	if err := provider.DecideApproval(ctx, "s", pending.ID, "cancel"); !errors.Is(err, bridge.ErrRemoteResponseUnsupported) {
		t.Fatalf("SDK legacy approval must fail closed: %v", err)
	}
	if err := provider.AnswerExactQuestion(ctx, "s", pending.ID, pending.Revision, pending.Digest, []string{"yes"}); err != nil {
		t.Fatal(err)
	}
	if err := provider.RespondToInput(ctx, "s", pending.ID, "yes"); err != nil {
		t.Fatalf("answering question = %v", err)
	}
	if err := provider.InterruptTurn(ctx, "s", "turn-1"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if calls["/prompt"] != 1 || calls["/decision"] != 0 || calls["/answer"] != 2 || calls["/interrupt"] != 1 {
		t.Errorf("calls = %v", calls)
	}
	status = http.StatusConflict
	mu.Unlock()
	if _, err := provider.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: "s"}); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
		t.Fatalf("busy prompt = %v", err)
	}
	mu.Lock()
	status = http.StatusBadRequest
	mu.Unlock()
	if _, err := provider.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: "s"}); !errors.Is(err, bridge.ErrInvalidArgument) {
		t.Fatalf("deterministic bad prompt = %v", err)
	}
	mu.Lock()
	status = http.StatusConflict
	mu.Unlock()
	if err := provider.DecideExactApproval(ctx, "s", pending.ID, pending.Revision, pending.Digest, "reject"); !errors.Is(err, bridge.ErrRemoteResponseUnsupported) {
		t.Fatalf("unsupported decision = %v", err)
	}
	if err := provider.AnswerExactQuestion(ctx, "s", pending.ID, pending.Revision, pending.Digest, []string{"yes"}); !errors.Is(err, bridge.ErrStaleAgentRequest) {
		t.Fatalf("stale answer = %v", err)
	}
	if err := provider.InterruptTurn(ctx, "s", "wrong"); !errors.Is(err, bridge.ErrPendingRequestMismatch) {
		t.Fatalf("wrong turn = %v", err)
	}
	mu.Lock()
	status = http.StatusServiceUnavailable
	mu.Unlock()
	if _, err := provider.GetAgentPendingRequest("s"); !errors.Is(err, bridge.ErrProviderDeliveryUnknown) {
		t.Fatalf("pending transport failure = %v", err)
	}
	if _, err := provider.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: "s"}); !errors.Is(err, bridge.ErrProviderDeliveryUnknown) {
		t.Fatalf("prompt transport failure = %v", err)
	}
	session.mu.Lock()
	session.journalFailed = true
	session.mu.Unlock()
	if provider.AgentControlCapabilities("s").ControlLevel != "observation_only" {
		t.Fatal("journal failure must disable control")
	}
	if _, err := provider.StartAgentTurn(ctx, bridge.AgentPrompt{SessionID: "s"}); !errors.Is(err, bridge.ErrRemoteResponseUnsupported) {
		t.Fatalf("control after journal failure = %v", err)
	}
}

func TestClaudeSDKLaunchRequiresBillingAndPreservesPreset(t *testing.T) {
	root := t.TempDir()
	module := filepath.Join(root, "node_modules", "@anthropic-ai", "claude-agent-sdk")
	if err := os.MkdirAll(module, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(module, "package.json"), []byte(`{"version":"0.3.337"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGECTL_CLAUDE_SDK_MODULE_ROOT", root)
	provider := NewClaudeSDKProvider(StdioConfig{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	base := bridge.SessionConfig{SessionID: "s", RepoPath: root, Env: []string{"PATH=" + os.Getenv("PATH"), "CLAUDE_CODE_OAUTH_TOKEN=subscription"}, Options: map[string]string{"permission_preset": "review", "model": "test-model"}}
	if _, err := provider.BuildCommand(ctx, base); err == nil || !strings.Contains(err.Error(), "API-billed") {
		t.Fatalf("subscription-only launch = %v", err)
	}
	base.Env = append(base.Env, "ANTHROPIC_API_KEY=example-test-key", "CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR=0", "DISABLE_AUTOUPDATER=0")
	command, err := provider.BuildCommand(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if envValue(command.Env, "DISABLE_AUTOUPDATER") != "1" {
		t.Fatal("SDK child can still self-update")
	}
	joined := strings.Join(command.Env, "\n")
	if strings.Contains(joined, "CLAUDE_CODE_OAUTH_TOKEN") || !strings.Contains(joined, "BRIDGECTL_CLAUDE_PERMISSION_MODE=plan") || !strings.Contains(joined, "BRIDGECTL_CLAUDE_SDK_MODEL=test-model") ||
		envValue(command.Env, "CLAUDE_BASH_MAINTAIN_PROJECT_WORKING_DIR") != "1" {
		t.Fatal("launch lost auth or preset isolation")
	}
	if provider.Binary() != "node" {
		t.Fatal("structured Claude must use Node")
	}
	if version, err := provider.Version(ctx); err != nil || version != "claude-agent-sdk@0.3.337" {
		t.Fatalf("version = %q, %v", version, err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "test-bedrock-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-bedrock-secret")
	bedrock := base
	bedrock.SessionID = "bedrock"
	bedrock.Env = []string{"PATH=" + os.Getenv("PATH"), "CLAUDE_CODE_USE_BEDROCK=1", "AWS_REGION=us-east-1"}
	bedrockCommand, err := provider.BuildCommand(ctx, bedrock)
	if err != nil || envValue(bedrockCommand.Env, "AWS_ACCESS_KEY_ID") != "test-bedrock-key" || envValue(bedrockCommand.Env, "AWS_SECRET_ACCESS_KEY") != "test-bedrock-secret" || envValue(bedrockCommand.Env, "AWS_REGION") != "us-east-1" {
		t.Fatalf("Bedrock launch credentials missing: %v", err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "example-test-key")
	if err := provider.Health(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := provider.session("missing"); !errors.Is(err, bridge.ErrSessionNotFound) {
		t.Fatalf("missing session = %v", err)
	}
	cancel()
	deadline := time.After(time.Second)
	for {
		if _, err := os.Stat(command.Args[1]); os.IsNotExist(err) {
			break
		}
		select {
		case <-deadline:
			t.Fatal("managed sidecar script was not cleaned up")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestClaudeSDKLaunchOptionsPreserveRestrictions(t *testing.T) {
	p := NewClaudeSDKProvider(StdioConfig{DefaultArgs: []string{"--disallowedTools", "Bash(git *) Edit", "--settings", "/tmp/restrictive.json", "--tools", "Read,Glob", "--permission-mode", "plan"}})
	got, err := p.claudeSDKLaunchOptions(bridge.SessionConfig{Options: map[string]string{"permission_preset": "review", "arg:extra": "--setting-sources=user,project"}})
	if err != nil {
		t.Fatal(err)
	}
	if got["permissionMode"] != "plan" || got["settings"] != "/tmp/restrictive.json" {
		t.Fatalf("lost restrictive SDK options: %+v", got)
	}
	if tools, ok := got["disallowedTools"].([]string); !ok || len(tools) != 2 || tools[0] != "Bash(git *)" || tools[1] != "Edit" {
		t.Fatalf("disallowed tools = %#v", got["disallowedTools"])
	}
	for _, args := range [][]string{{"--dangerously-skip-permissions"}, {"--permission-mode", "bypassPermissions"}, {"--allowedTools", "Bash"}, {"--permission-mode", "acceptEdits"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			p := NewClaudeSDKProvider(StdioConfig{DefaultArgs: args})
			if _, err := p.claudeSDKLaunchOptions(bridge.SessionConfig{Options: map[string]string{"permission_preset": "review"}}); err == nil {
				t.Fatal("unsafe or conflicting flag was silently accepted")
			}
		})
	}
}

func TestClaudeSDKInteractionResumesAfterAnswer(t *testing.T) {
	ctx := context.Background()
	s := &claudeSDKSession{updates: make(chan bridge.Interaction, 3)}
	s.publish(ctx, bridge.InteractionWaitingForInput, &bridge.PendingRequest{ID: "q"})
	s.interactionFor(ctx, "s", claudeSDKEvent{Type: "question.answered"})
	<-s.updates
	resumed := <-s.updates
	if resumed.State != bridge.InteractionWorking || resumed.Pending != nil {
		t.Fatalf("resumed interaction = %+v", resumed)
	}
}

func TestClaudeSDKEventPollerReplaysAndFailsClosedOnGap(t *testing.T) {
	var mu sync.Mutex
	gap := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ready":true,"activeTurnId":"turn-1"}`))
		case "/pending":
			_, _ = w.Write([]byte(`{"request":{"id":"question-1","question":"Which file?"}}`))
		case "/events":
			mu.Lock()
			currentGap := gap
			mu.Unlock()
			if currentGap {
				_, _ = w.Write([]byte(`{"gap":true,"last":8}`))
			} else if r.URL.Query().Get("after") == "0" {
				_, _ = w.Write([]byte(`{"events":[{"sequence":1,"source":"provider","type":"session.ready"},{"sequence":2,"source":"provider","type":"turn.started","turnId":"turn-1"},{"sequence":3,"source":"provider","type":"question.requested","turnId":"turn-1","requestId":"question-1"},{"sequence":4,"source":"provider","type":"turn.completed","turnId":"turn-1"}],"last":4}`))
			} else {
				_, _ = w.Write([]byte(`{"events":[],"last":4}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	var eventsMu sync.Mutex
	var recorded []bridge.AgentEvent
	session := &claudeSDKSession{endpoint: server.URL, token: "test-token", client: server.Client(), updates: make(chan bridge.Interaction, 16), sink: func(event bridge.AgentEvent) error {
		eventsMu.Lock()
		recorded = append(recorded, event)
		eventsMu.Unlock()
		return nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go session.watch(ctx, "s")
	var states []bridge.InteractionStateValue
	for len(states) < 4 {
		select {
		case update, ok := <-session.updates:
			if !ok {
				t.Fatal("SDK event poller stopped before replay")
			}
			states = append(states, update.State)
			if update.State == bridge.InteractionWaitingForInput && (update.Pending == nil || update.Pending.ID != "question-1") {
				t.Fatalf("question update = %+v", update)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for SDK events: %v", states)
		}
	}
	if states[0] != bridge.InteractionIdle || states[1] != bridge.InteractionWorking || states[2] != bridge.InteractionWaitingForInput || states[3] != bridge.InteractionIdle {
		t.Fatalf("interaction sequence = %v", states)
	}
	eventsMu.Lock()
	if len(recorded) != 4 || recorded[0].EventID == "" || recorded[0].Source != "provider" || recorded[2].RequestID != "question-1" {
		t.Errorf("recorded events = %+v", recorded)
	}
	eventsMu.Unlock()
	session.mu.Lock()
	cursor, activeTurnID := session.cursor, session.activeTurnID
	session.mu.Unlock()
	if cursor != 4 || activeTurnID != "" {
		t.Fatalf("replay cursor/turn = %d, %s", cursor, activeTurnID)
	}
	mu.Lock()
	gap = true
	mu.Unlock()
	select {
	case update := <-session.updates:
		if update.State != bridge.InteractionUnknown {
			t.Fatalf("gap update = %+v", update)
		}
	case <-ctx.Done():
		t.Fatal("gap did not fail closed")
	}
	if !session.controlUnavailable() {
		t.Fatal("sidecar event gap must disable control")
	}
	eventsMu.Lock()
	if len(recorded) != 5 || recorded[4].Type != "agent.error" || recorded[4].Payload["code"] != "upstream_event_gap" {
		t.Errorf("gap record = %+v", recorded)
	}
	eventsMu.Unlock()
}

func TestClaudeSDKPollerDrainsProviderErrorBeforeFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ready":false,"failed":true}`))
		case "/events":
			_, _ = w.Write([]byte(`{"events":[{"sequence":1,"type":"agent.error","source":"provider","payload":{"code":"sdk_error"}}],"last":1}`))
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	seen := make(chan bridge.AgentEvent, 2)
	s := &claudeSDKSession{endpoint: server.URL, client: server.Client(), connected: true, updates: make(chan bridge.Interaction, 4), sink: func(event bridge.AgentEvent) error {
		seen <- event
		return nil
	}}
	s.watch(ctx, "s")
	select {
	case event := <-seen:
		if event.Type != "agent.error" || event.Payload["code"] != "sdk_error" {
			t.Fatalf("provider failure event = %+v", event)
		}
	default:
		t.Fatal("provider failure event lost when health reported failed")
	}
	if s.cursor != 1 || !s.controlUnavailable() {
		t.Fatalf("failure cursor=%d controlUnavailable=%v", s.cursor, s.controlUnavailable())
	}
}

func TestClaudeSDKTransportLossAndRecoveryAreDurableObservations(t *testing.T) {
	var unavailable atomic.Bool
	unavailable.Store(true)
	eventsRequested := make(chan struct{}, 1)
	releaseEvents := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch r.URL.Path {
		case "/health":
			_, _ = w.Write([]byte(`{"ready":true,"activeTurnId":"turn"}`))
		case "/events":
			select {
			case eventsRequested <- struct{}{}:
			default:
			}
			select {
			case <-releaseEvents:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(`{"events":[],"last":0}`))
		case "/pending":
			_, _ = w.Write([]byte(`{"request":null}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	recorded := make(chan bridge.AgentEvent, 4)
	s := &claudeSDKSession{endpoint: server.URL, client: server.Client(), connected: true, activeTurnID: "turn",
		updates: make(chan bridge.Interaction, 8), sink: func(event bridge.AgentEvent) error {
			recorded <- event
			return nil
		}}
	go s.watch(ctx, "s")
	select {
	case event := <-recorded:
		if event.Type != "session.disconnected" || event.Verification != "observed_transition" || event.Source != "observation" {
			t.Fatalf("loss event = %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("transport loss was not journaled")
	}
	if !s.controlUnavailable() {
		t.Fatal("transport loss left SDK control available")
	}
	unavailable.Store(false)
	select {
	case <-eventsRequested:
		if !s.controlUnavailable() {
			t.Fatal("SDK control returned before the event endpoint recovered")
		}
	case <-ctx.Done():
		t.Fatal("SDK event endpoint was not checked on recovery")
	}
	close(releaseEvents)
	select {
	case event := <-recorded:
		if event.Type != "session.reconnected" || event.Verification != "observed_transition" {
			t.Fatalf("recovery event = %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("transport recovery was not journaled")
	}
	for s.controlUnavailable() {
		select {
		case <-ctx.Done():
			t.Fatal("recovered SDK control remained unavailable")
		case <-time.After(10 * time.Millisecond):
		}
	}
}
