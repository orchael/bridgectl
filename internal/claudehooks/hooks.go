// Package claudehooks observes Claude Code's structured lifecycle hooks.
// It does not send telemetry or require enrollment or a remote control plane.
package claudehooks

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
)

var capabilities = bridge.InteractionCapabilities{InteractionStateSupported: true, ApprovalStateSupported: true}

func Capabilities() bridge.InteractionCapabilities { return capabilities }

// Event excludes prompts and tool arguments/results. The bounded final
// assistant message is forwarded only for Stop and redacted by the journal.
type Event struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path,omitempty"`
	Name           string `json:"hook_event_name"`
	Tool           string `json:"tool_name,omitempty"`
	ToolID         string `json:"tool_use_id,omitempty"`
	ToolKey        string `json:"tool_key,omitempty"`
	AgentID        string `json:"agent_id,omitempty"`
	// Claude's prompt_id is a provider correlation key, distinct from the
	// bridgectl prompt ID assigned to a remote submission.
	ProviderPromptID string `json:"prompt_id,omitempty"`
	PromptID         string `json:"-"`
	PromptMAC        string `json:"prompt_mac,omitempty"`
	PromptLength     int    `json:"prompt_length,omitempty"`
	PromptForm       string `json:"prompt_form,omitempty"`
	TrimTrailingMAC  string `json:"trim_trailing_mac,omitempty"`
	TrimLeadingMAC   string `json:"trim_leading_mac,omitempty"`
	PromptVerified   bool   `json:"-"`
	Source           string `json:"source,omitempty"`
	Reason           string `json:"reason,omitempty"`
	Via              string `json:"via,omitempty"`
	Notification     string `json:"notification_type,omitempty"`
	ElicitationID    string `json:"elicitation_id,omitempty"`
	Server           string `json:"mcp_server_name,omitempty"`
	FinalMessage     string `json:"last_assistant_message,omitempty"`
}

type clientConfig struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	// PermissionURL is set only with Options.RemoteApproval: the helper then
	// waits there for a remote decision on eligible Bash permission requests.
	PermissionURL  string `json:"permission_url,omitempty"`
	ExactApprovals bool   `json:"exact_approvals,omitempty"`
}

// Options configures optional observer behaviour.
type Options struct {
	TranscriptProject string
	// RemoteApproval lets Bridge answer Bash permission requests. The hook
	// helper waits for a remote decision while Claude Code shows its own
	// dialog; whichever answers first wins (Claude kills the hook when the
	// person answers locally). Off by default.
	RemoteApproval bool
	// ExactApprovals adds exact-only Bash review above the legacy summary
	// bound. It cannot enable remote review when RemoteApproval is disabled.
	ExactApprovals bool
	// DisableSuggestions keeps the remotely controlled composer visually
	// empty. User-supplied CLI settings can still override this preference.
	DisableSuggestions bool
	// EnableInterrupt registers Claude Code's v2.1.335+ Interrupt hook.
	EnableInterrupt bool
	// BlockPromptFailure requires Claude Code v2.1.295+. It prevents a
	// timeout or failed verifier process from executing a remote prompt.
	BlockPromptFailure bool
}

const (
	// remoteHookTimeoutSeconds is the PermissionRequest hook timeout in
	// remote-approval mode; the helper gives up a little earlier.
	remoteHookTimeoutSeconds = 300
	remoteWaitLimit          = 285 * time.Second
)

type Observer struct {
	SettingsPath string
	ConfigPath   string
	Updates      <-chan bridge.Interaction
	Done         <-chan struct{}
	// RemoteApprovalEnabled is fixed for this observer's lifetime.
	RemoteApprovalEnabled bool
	promptKey             []byte

	mu      *sync.Mutex
	state   *state
	publish func(bridge.Interaction)
}

type promptGuard struct {
	id     string
	mac    string
	length int
}

// ArmPrompt binds the next remote terminal submission to its exact content.
// Only a keyed digest is retained; local prompts outside an armed transaction
// continue through the same hook without a remote content policy.
func (o *Observer) ArmPrompt(promptID, content string) error {
	if promptID == "" || content == "" {
		return bridge.ErrInvalidArgument
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.state.guard != nil {
		return bridge.ErrPromptConflict
	}
	o.state.guard = &promptGuard{id: promptID, mac: promptMAC(o.promptKey, content), length: len(content)}
	return nil
}

func (o *Observer) CancelPrompt(promptID string) {
	o.mu.Lock()
	if o.state.guard != nil && o.state.guard.id == promptID {
		o.state.guard = nil
	}
	o.mu.Unlock()
}

// PromptGuardDiagnostic reports only metadata for troubleshooting an interactive
// prompt transaction. It never exposes the prompt or the guard key.
func (o *Observer) PromptGuardDiagnostic() (armed bool, promptID string, providerSession string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.state.guard != nil {
		armed, promptID = true, o.state.guard.id
	}
	return armed, promptID, o.state.session
}

// SessionStarted proves that this Claude process loaded and ran at least one
// session-local hook. It is required before bridgectl offers remote PTY input.
func (o *Observer) SessionStarted() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.state.session != ""
}

func promptMAC(key []byte, content string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(content))
	return hex.EncodeToString(mac.Sum(nil))
}

// Claude expands a collapsed paste before UserPromptSubmit. Some versions
// additionally frame the expanded text with documented pasted_content tags.
// Strip only a single complete, well-formed outer frame; any other change
// remains a digest mismatch and is blocked by the armed guard.
func normalizedSubmittedPrompt(prompt string) (string, string) {
	const prefix = `<pasted_content id="`
	for _, candidate := range []string{prompt, strings.Trim(prompt, "\r\n")} {
		if !strings.HasPrefix(candidate, prefix) {
			continue
		}
		end := strings.Index(candidate[len(prefix):], `">`+"\n")
		if end <= 0 || end > 128 {
			continue
		}
		id := candidate[len(prefix) : len(prefix)+end]
		validID := true
		for _, r := range id {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' {
				validID = false
				break
			}
		}
		if validID {
			contentStart := len(prefix) + end + len(`">`+"\n")
			for _, suffix := range []string{"\n</pasted_content>", "\n</pasted_content id=\"" + id + "\">"} {
				if strings.HasSuffix(candidate, suffix) && contentStart <= len(candidate)-len(suffix) {
					return candidate[contentStart : len(candidate)-len(suffix)], "pasted_content"
				}
			}
		}
	}
	if strings.Contains(prompt, "<pasted_content") || strings.Contains(prompt, "</pasted_content>") {
		open, close := strings.Index(prompt, "<pasted_content"), strings.Index(prompt, "</pasted_content")
		openLineEnd := -1
		if open >= 0 {
			if relative := strings.IndexByte(prompt[open:], '\n'); relative >= 0 {
				openLineEnd = open + relative
			}
		}
		closeTag := "none"
		if marker := strings.LastIndex(prompt, "</"); marker >= 0 {
			end := marker + 2
			for end < len(prompt) && end-marker < 34 && (prompt[end] >= 'a' && prompt[end] <= 'z' || prompt[end] == '_') {
				end++
			}
			closeTag = prompt[marker+2 : end]
		}
		return prompt, fmt.Sprintf("pasted_unrecognized:o%d:c%d:n%d:s%d:t%s", open, close, openLineEnd, len(prompt)-close, closeTag)
	}
	return prompt, "raw"
}

// Decide delivers a remote approval decision ("accept" or "cancel") to the
// hook helper waiting on pendingID. It fails with ErrPendingRequestMismatch
// when nothing is waiting: remote approval is off, the request was already
// answered (locally or remotely), or it timed out.
func (o *Observer) Decide(pendingID, decision string) error {
	return o.DecideContext(context.Background(), pendingID, decision)
}

// DecideContext does not consume a waiting hook after the caller's deadline.
func (o *Observer) DecideContext(ctx context.Context, pendingID, decision string) error {
	return o.decideContext(ctx, pendingID, decision, nil)
}

// DecideExactApproval rechecks the entire binding while taking the live
// waiter. The summary-only API cannot reach an exact-only helper.
func (o *Observer) DecideExactApproval(ctx context.Context, sessionID, requestID string, revision uint64, digest, decision string) error {
	switch decision {
	case "approve_once":
		decision = "accept"
	case "reject":
		decision = "cancel"
	default:
		return bridge.ErrInvalidResponse
	}
	return o.decideContext(ctx, requestID, decision, &bridge.AgentPendingRequest{SessionID: sessionID, Revision: revision, Digest: digest})
}

func (o *Observer) decideContext(ctx context.Context, pendingID, decision string, exact *bridge.AgentPendingRequest) error {
	if decision != "accept" && decision != "cancel" {
		return bridge.ErrInvalidResponse
	}
	o.mu.Lock()
	if err := ctx.Err(); err != nil {
		o.mu.Unlock()
		return err
	}
	if exact != nil {
		p := o.pendingExactLocked(exact.SessionID)
		if p == nil || p.ID != pendingID || p.Revision != exact.Revision || p.Digest != exact.Digest || o.pendingQuestionLocked(exact.SessionID) != nil {
			o.mu.Unlock()
			return bridge.ErrStaleAgentRequest
		}
	} else if w := o.state.waiters[pendingID]; w != nil && w.exactOnly {
		o.mu.Unlock()
		return bridge.ErrRemoteResponseUnsupported
	}
	w := o.state.takeWaiter(pendingID)
	if w == nil {
		o.mu.Unlock()
		return bridge.ErrPendingRequestMismatch
	}
	w.decision <- remoteDecision{Decision: decision}
	o.mu.Unlock()
	// Success means the helper actually handed the decision to Claude, not
	// merely that it was queued: the hook may have been killed or timed out
	// in the meantime.
	select {
	case delivered := <-w.ack:
		if !delivered {
			return bridge.ErrPendingRequestMismatch
		}
		return nil
	case <-time.After(5 * time.Second):
		return errDecisionUnconfirmed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (o *Observer) AnswerQuestion(requestID string, answers []string) error {
	return o.AnswerQuestionContext(context.Background(), requestID, answers)
}

// AnswerQuestionContext keeps an expired response from consuming a waiter.
func (o *Observer) AnswerQuestionContext(ctx context.Context, requestID string, answers []string) error {
	o.mu.Lock()
	if err := ctx.Err(); err != nil {
		o.mu.Unlock()
		return err
	}
	pending := o.pendingQuestionLocked("")
	if pending == nil || pending.ID != requestID || len(answers) == 0 || (!pending.MultipleChoice && len(answers) != 1) {
		o.mu.Unlock()
		return bridge.ErrPendingRequestMismatch
	}
	for _, answer := range answers {
		valid := false
		for _, choice := range pending.Choices {
			if answer == choice {
				valid = true
				break
			}
		}
		if !valid && (!pending.FreeTextSupported || bridge.ValidateResponse(answer) != nil) {
			o.mu.Unlock()
			return bridge.ErrInvalidResponse
		}
	}
	if err := ctx.Err(); err != nil {
		o.mu.Unlock()
		return err
	}
	w := o.state.takeWaiter(requestID)
	if w == nil {
		o.mu.Unlock()
		return bridge.ErrPendingRequestMismatch
	}
	w.decision <- remoteDecision{Answers: append([]string(nil), answers...)}
	o.mu.Unlock()
	select {
	case delivered := <-w.ack:
		if !delivered {
			return bridge.ErrPendingRequestMismatch
		}
		return nil
	case <-time.After(5 * time.Second):
		return errDecisionUnconfirmed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// PendingExact returns the single actionable Bash permission request. The
// exact command and directory remain in process memory, never in the event
// journal. Multiple simultaneous requests are ambiguous and fail closed.
func (o *Observer) PendingExact(sessionID string) *bridge.AgentPendingRequest {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.pendingExactLocked(sessionID)
}

func (o *Observer) pendingExactLocked(sessionID string) *bridge.AgentPendingRequest {
	var selected *bridge.AgentPendingRequest
	for _, p := range o.state.pending {
		if !p.remoteOpen(time.Now()) || o.state.waiters[p.request.ID] == nil || p.request.Type != bridge.PendingRequestApproval {
			continue
		}
		if selected != nil || (o.state.waiters[p.request.ID].exactOnly && len(o.state.pending) != 1) {
			return nil
		}
		binding, _ := json.Marshal([]string{p.request.ID, p.command, p.cwd, p.description, "single_command"})
		sum := sha256.Sum256(binding)
		selected = &bridge.AgentPendingRequest{ID: p.request.ID, Revision: 1, Digest: hex.EncodeToString(sum[:]),
			Type: bridge.PendingRequestApproval, SessionID: sessionID, Command: p.command,
			WorkingDirectory: p.cwd, PermissionScope: "single_command", Justification: p.description,
			AvailableDecisions: []string{"approve_once", "reject"}, CreatedAt: p.createdAt,
			ExpiresAt: p.createdAt.Add(remoteWaitLimit)}
	}
	return selected
}

func (o *Observer) PendingQuestion(sessionID string) *bridge.AgentPendingRequest {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.pendingQuestionLocked(sessionID)
}

func (o *Observer) pendingQuestionLocked(sessionID string) *bridge.AgentPendingRequest {
	var selected *bridge.AgentPendingRequest
	for _, p := range o.state.pending {
		if !p.remoteOpen(time.Now()) || o.state.waiters[p.request.ID] == nil || p.request.Type != bridge.PendingRequestInput || !validHookQuestion(p.questions) {
			continue
		}
		if selected != nil {
			return nil
		}
		question := p.questions[0]
		binding, _ := json.Marshal([]any{p.request.ID, question})
		sum := sha256.Sum256(binding)
		choices := make([]string, 0, len(question.Options))
		descriptions := make([]string, 0, len(question.Options))
		for _, option := range question.Options {
			choices = append(choices, option.Label)
			descriptions = append(descriptions, option.Description)
		}
		selected = &bridge.AgentPendingRequest{ID: p.request.ID, Revision: 1, Digest: hex.EncodeToString(sum[:]),
			Type: bridge.PendingRequestInput, SessionID: sessionID, Question: question.Question, Choices: choices,
			Justification:  bridge.AgentQuestionContext(question.Header, descriptions),
			MultipleChoice: question.MultiSelect, FreeTextSupported: true, CreatedAt: p.createdAt,
			ExpiresAt: p.createdAt.Add(remoteWaitLimit)}
	}
	return selected
}

func validHookQuestion(questions []hookQuestion) bool {
	if len(questions) != 1 || bridge.ValidateResponse(questions[0].Question) != nil || len(questions[0].Question) > 1024 ||
		len(questions[0].Options) < 2 || len(questions[0].Options) > 8 {
		return false
	}
	seen := map[string]bool{}
	for _, option := range questions[0].Options {
		if bridge.ValidateResponse(option.Label) != nil || len(option.Label) > 256 || seen[option.Label] {
			return false
		}
		seen[option.Label] = true
	}
	return true
}

var errDecisionUnconfirmed = errors.New("remote decision delivery not confirmed")

// waiter is one hook helper waiting for a remote decision. ack reports
// whether a decision taken from decision was actually written to Claude.
type waiter struct {
	exactOnly bool
	decision  chan remoteDecision
	ack       chan bool
	// confirmed receives the helper's report, after the HTTP reply, of whether
	// it wrote the decision to stdout (where Claude reads it).
	confirmed chan bool
}

type remoteDecision struct {
	Decision string   `json:"decision,omitempty"`
	Answers  []string `json:"answers,omitempty"`
}

type hookQuestion struct {
	Question string `json:"question"`
	Header   string `json:"header,omitempty"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description,omitempty"`
	} `json:"options"`
	MultiSelect bool `json:"multiSelect,omitempty"`
}

// takeWaiter removes and returns the waiter for a still-pending request, or
// nil. Callers hold the observer mutex.
func (s *state) takeWaiter(id string) *waiter {
	w := s.waiters[id]
	if w == nil {
		return nil
	}
	for _, p := range s.pending {
		if p.request.ID == id && p.remoteOpen(time.Now()) {
			delete(s.waiters, id)
			return w
		}
	}
	return nil
}

// New creates an authenticated loopback receiver and private, session-local
// settings. Cancellation closes the receiver and removes both temporary files.
func New(ctx context.Context, executable string) (*Observer, error) {
	return NewWithOptions(ctx, executable, Options{})
}

// NewWithOptions is New with optional behaviour such as remote approval.
func NewWithOptions(ctx context.Context, executable string, opts Options) (*Observer, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "bridgectl-claude-hooks-")
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = listener.Close()
			_ = os.RemoveAll(dir)
		}
	}()
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, err
	}
	cfg := clientConfig{URL: "http://" + listener.Addr().String() + "/event", Token: hex.EncodeToString(secret[:])}
	if opts.RemoteApproval {
		cfg.PermissionURL = "http://" + listener.Addr().String() + "/permission"
		cfg.ExactApprovals = opts.ExactApprovals
	}
	configPath := filepath.Join(dir, "client.json")
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		return nil, err
	}
	// Command hooks support SessionStart as well as tool and notification events.
	// Quote paths for Claude's default POSIX/Git Bash hook shell.
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	command := quote(filepath.ToSlash(executable)) + " session report-claude-hook --config " + quote(filepath.ToSlash(configPath))
	hooks := make(map[string]any)
	hookNames := []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure", "PermissionRequest", "Notification", "Stop", "StopFailure", "SessionEnd", "Elicitation", "ElicitationResult", "SubagentStop"}
	if opts.EnableInterrupt {
		hookNames = append(hookNames, "Interrupt")
	}
	for _, name := range hookNames {
		timeout := 2
		hookCommand := command
		if name == "UserPromptSubmit" {
			// Claude Code before v2.1.295 does not support onFailure:block.
			// Exit 2 is documented to block a prompt on every supported
			// version when the local verifier cannot be reached.
			timeout = 10
			hookCommand += " || exit 2"
		}
		if name == "PermissionRequest" && opts.RemoteApproval {
			timeout = remoteHookTimeoutSeconds
		}
		hook := map[string]any{"type": "command", "command": hookCommand, "timeout": timeout}
		if name == "UserPromptSubmit" && opts.BlockPromptFailure {
			hook["onFailure"] = "block"
		}
		hooks[name] = []any{map[string]any{"hooks": []any{hook}}}
	}
	generatedSettings := map[string]any{"hooks": hooks}
	if opts.DisableSuggestions {
		generatedSettings["promptSuggestionEnabled"] = false
	}
	data, err = json.Marshal(generatedSettings)
	if err != nil {
		return nil, err
	}
	settingsPath := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settingsPath, data, 0o600); err != nil {
		return nil, err
	}
	updates := make(chan bridge.Interaction, 32)
	done := make(chan struct{})
	s := &state{pending: make(map[string]pending), tools: make(map[string]string), waiters: make(map[string]*waiter), confirms: make(map[string]*waiter)}
	var mu sync.Mutex
	// publish never stalls the CLI behind a slow consumer; it keeps the latest state.
	publish := func(next bridge.Interaction) {
		select {
		case updates <- next:
		default:
			select {
			case <-updates:
			default:
			}
			select {
			case updates <- next:
			default:
			}
		}
	}
	authorized := func(w http.ResponseWriter, r *http.Request) bool {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+cfg.Token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /event", func(w http.ResponseWriter, r *http.Request) {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Second))
		if !authorized(w, r) {
			return
		}
		var event Event
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&event); err != nil || event.SessionID == "" || event.Name == "" {
			http.Error(w, "invalid hook event", http.StatusBadRequest)
			return
		}
		mu.Lock()
		if event.Name == "SessionStart" || event.Name == "UserPromptSubmit" {
			s.transcript = transcriptBinding{}
		}
		if event.Name == "UserPromptSubmit" && s.guard != nil {
			guard := s.guard
			s.guard = nil
			event.PromptID = guard.id
			if s.session != "" && event.SessionID != s.session || event.PromptLength != guard.length || subtle.ConstantTimeCompare([]byte(event.PromptMAC), []byte(guard.mac)) != 1 {
				s.base = bridge.InteractionIdle
				next := s.current()
				next.Evidence.Signal = "PromptRejected"
				next.Evidence.PromptForm = event.PromptForm
				next.Evidence.PromptLength = event.PromptLength
				next.Evidence.PromptTrimLeadingMatch = event.TrimLeadingMAC != "" && subtle.ConstantTimeCompare([]byte(event.TrimLeadingMAC), []byte(guard.mac)) == 1
				next.Evidence.PromptTrimTrailingMatch = event.TrimTrailingMAC != "" && subtle.ConstantTimeCompare([]byte(event.TrimTrailingMAC), []byte(guard.mac)) == 1
				publish(next)
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"decision": "block", "reason": "Bridgectl blocked a remote prompt whose submitted content changed", "hookSpecificOutput": map[string]any{"hookEventName": "UserPromptSubmit", "suppressOriginalPrompt": true}})
				return
			}
			event.PromptVerified = true
			if s.session == event.SessionID && event.AgentID == "" {
				s.transcript = bindTranscript(opts.TranscriptProject, event, guard.mac)
			}
		}
		next, emit := s.apply(event)
		if emit {
			next.Evidence.PromptVerified = event.PromptVerified
			next.Evidence.PromptForm = event.PromptForm
			next.Evidence.PromptLength = event.PromptLength
			publish(next)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	if opts.RemoteApproval {
		const legacyPermissionBytes = 32 << 10
		permissionBytes := int64(legacyPermissionBytes)
		if cfg.ExactApprovals {
			permissionBytes = maxBashPermissionBytes
		}
		mux.HandleFunc("POST /permission", func(w http.ResponseWriter, r *http.Request) {
			if !authorized(w, r) {
				return
			}
			var req permissionRequest
			body, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, permissionBytes))
			if readErr != nil || !bridge.ValidReviewJSON(body) || json.Unmarshal(body, &req) != nil {
				http.Error(w, "invalid permission request", http.StatusBadRequest)
				return
			}
			validBash := req.Event.Tool == "Bash" && req.validBash(cfg.ExactApprovals)
			validQuestion := req.Event.Tool == "AskUserQuestion" && len(body) <= legacyPermissionBytes && validHookQuestion(req.Questions)
			if req.Event.SessionID == "" || req.Event.Name != "PermissionRequest" || !validBash && !validQuestion {
				http.Error(w, "invalid permission request", http.StatusBadRequest)
				return
			}
			// The request is read; wait for a decision without the short
			// server deadlines. Claude killing the hook closes the connection,
			// which cancels r.Context().
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Time{})
			_ = rc.SetWriteDeadline(time.Now().Add(remoteWaitLimit + 5*time.Second))
			wt := &waiter{decision: make(chan remoteDecision, 1), ack: make(chan bool, 1), confirmed: make(chan bool, 1)}
			wt.exactOnly = validBash && req.Summary == ""
			mu.Lock()
			next, emit := s.apply(req.Event)
			id := ""
			var expiresAt time.Time
			// Register only for an event apply accepted: a stale session or
			// prompt must never take over the current request's waiter.
			// Identical concurrent calls can correlate to the same request, and
			// a decided request stays pending until the tool finishes. Each
			// pending ID is therefore registered at most once; any later
			// helper falls back to the local dialog.
			if p, ok := s.pending[s.keyFor(req.Event)]; emit && ok && !p.registered &&
				(p.request.Type == bridge.PendingRequestApproval && req.Event.Tool == "Bash" || p.request.Type == bridge.PendingRequestInput && req.Event.Tool == "AskUserQuestion") {
				id = p.request.ID
				p.registered = true
				p.request.Summary = req.Summary
				p.command, p.cwd, p.description = req.Command, req.Cwd, req.Description
				p.questions = req.Questions
				p.createdAt = time.Now().UTC()
				expiresAt = p.createdAt.Add(remoteWaitLimit)
				s.pending[s.keyFor(req.Event)] = p
				s.waiters[id] = wt
				next, emit = s.current(), true
			}
			if emit {
				publish(next)
			}
			mu.Unlock()
			var result remoteDecision
			if id != "" {
				timer := time.NewTimer(time.Until(expiresAt))
				select {
				case result = <-wt.decision:
				case <-r.Context().Done():
				case <-timer.C:
				case <-ctx.Done():
				}
				timer.Stop()
				mu.Lock()
				if s.waiters[id] == wt {
					delete(s.waiters, id)
				} else if result.Decision == "" && len(result.Answers) == 0 {
					// Decide (or invalidation) took the waiter after we stopped
					// waiting: never let a decision we won't deliver be
					// reported as delivered.
					select {
					case late := <-wt.decision:
						if late.Decision != "" || len(late.Answers) != 0 {
							wt.ack <- false
						}
					default:
					}
				}
				publish(s.current())
				mu.Unlock()
			}
			if result.Decision == "" && len(result.Answers) == 0 {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]string{"decision": ""})
				return
			}
			token := make([]byte, 16)
			_, _ = rand.Read(token)
			confirmToken := hex.EncodeToString(token)
			mu.Lock()
			s.confirms[confirmToken] = wt
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			resultJSON := map[string]any{"decision": result.Decision, "answers": result.Answers, "confirm": confirmToken}
			err := json.NewEncoder(w).Encode(resultJSON)
			if err == nil {
				err = rc.Flush()
			}
			// Delivered only once the helper confirms it wrote the decision to
			// Claude's stdout; an HTTP flush alone proves nothing.
			delivered := false
			if err == nil {
				select {
				case delivered = <-wt.confirmed:
				case <-time.After(3 * time.Second):
				}
			}
			mu.Lock()
			delete(s.confirms, confirmToken)
			if delivered && result.Decision == "cancel" {
				if s.resolveRejected(id) {
					next := s.current()
					next.Evidence.Signal = "RemoteRejected"
					publish(next)
				}
			}
			mu.Unlock()
			wt.ack <- delivered
		})
	}
	if opts.RemoteApproval {
		mux.HandleFunc("POST /confirm", func(w http.ResponseWriter, r *http.Request) {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(2 * time.Second))
			if !authorized(w, r) {
				return
			}
			var c struct {
				Token     string `json:"token"`
				Delivered bool   `json:"delivered"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&c); err != nil || c.Token == "" {
				http.Error(w, "invalid confirmation", http.StatusBadRequest)
				return
			}
			mu.Lock()
			wt := s.confirms[c.Token]
			delete(s.confirms, c.Token)
			mu.Unlock()
			if wt == nil {
				http.NotFound(w, r)
				return
			}
			select {
			case wt.confirmed <- c.Delivered:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}
	handler := http.Handler(mux)
	// Write deadlines are per handler: events get 2s, permission waits longer.
	server := &http.Server{Handler: handler, ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second}
	go func() { _ = server.Serve(listener) }()
	go func() {
		<-ctx.Done()
		_ = server.Close()
		// Updates is intentionally not closed: in-flight handlers may still emit.
		// Consumers use the session context, as with the other provider watchers.
		_ = os.RemoveAll(dir)
		close(done)
	}()
	ok = true
	return &Observer{SettingsPath: settingsPath, ConfigPath: configPath, Updates: updates, Done: done, RemoteApprovalEnabled: opts.RemoteApproval, promptKey: []byte(cfg.Token), mu: &mu, state: s, publish: publish}, nil
}

// Report forwards only whitelisted hook metadata to the local session observer.
// It never returns a Claude permission decision or writes anything to stdout.
func Report(ctx context.Context, configPath string, input io.Reader) error {
	return ReportTo(ctx, configPath, input, io.Discard)
}

// ReportTo is Report with a destination for the hook's stdout. Only in
// remote-approval mode, and only for an eligible Bash permission request, does
// it wait for a remote decision and write Claude's PermissionRequest decision
// JSON to out. Otherwise it writes nothing, so Claude's own dialog decides.
func ReportTo(ctx context.Context, configPath string, input io.Reader, out io.Writer) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read hook configuration: %w", err)
	}
	var cfg clientConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return errors.New("invalid hook configuration")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Path != "/event" || u.User != nil || cfg.Token == "" {
		return errors.New("hook destination must be an authenticated loopback receiver")
	}
	data, err = io.ReadAll(io.LimitReader(input, (8<<20)+1))
	if err != nil || len(data) > 8<<20 {
		return errors.New("hook input exceeds limit or could not be read")
	}
	var event Event
	if err := json.Unmarshal(data, &event); err != nil {
		return errors.New("invalid hook input")
	}
	if event.Name != "UserPromptSubmit" || len(event.TranscriptPath) > 4096 {
		event.TranscriptPath = ""
	}
	if event.Name != "Stop" {
		event.FinalMessage = ""
	} else if len(event.FinalMessage) > 2048 || !utf8.ValidString(event.FinalMessage) {
		event.FinalMessage = "[final answer omitted: exceeds size limit]"
	}
	// PermissionRequest omits tool_use_id. A per-session keyed fingerprint
	// correlates concurrent calls of the same tool without sending arguments
	// or a dictionary-testable content hash to the observer.
	var inputFields struct {
		ToolInput json.RawMessage `json:"tool_input"`
		Cwd       string          `json:"cwd"`
		Prompt    *string         `json:"prompt"`
	}
	if err := json.Unmarshal(data, &inputFields); err != nil {
		return errors.New("invalid hook input")
	}
	event.ToolKey = ""
	if event.Name == "UserPromptSubmit" {
		if inputFields.Prompt == nil {
			return errors.New("prompt hook omitted submitted text")
		}
		content, form := normalizedSubmittedPrompt(*inputFields.Prompt)
		event.PromptMAC = promptMAC([]byte(cfg.Token), content)
		event.PromptLength = len(content)
		event.PromptForm = form
		if strings.HasSuffix(content, "\n") {
			event.TrimTrailingMAC = promptMAC([]byte(cfg.Token), strings.TrimSuffix(content, "\n"))
		}
		if strings.HasPrefix(content, "\n") {
			event.TrimLeadingMAC = promptMAC([]byte(cfg.Token), strings.TrimPrefix(content, "\n"))
		}
	}
	if len(inputFields.ToolInput) > 0 {
		var value any
		decoder := json.NewDecoder(bytes.NewReader(inputFields.ToolInput))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			return errors.New("invalid tool metadata")
		}
		canonical, err := json.Marshal(value)
		if err != nil {
			return err
		}
		mac := hmac.New(sha256.New, []byte(cfg.Token))
		_, _ = mac.Write(canonical)
		event.ToolKey = hex.EncodeToString(mac.Sum(nil))
	}
	if cfg.PermissionURL != "" && event.Name == "PermissionRequest" && event.Tool == "Bash" {
		if req, ok := bashReview(data, event, inputFields.Cwd, inputFields.ToolInput, cfg.ExactApprovals); ok {
			return waitForRemoteDecision(ctx, cfg, req, nil, out)
		}
	}
	if cfg.PermissionURL != "" && event.Name == "PermissionRequest" && event.Tool == "AskUserQuestion" {
		var questionInput struct {
			Questions []hookQuestion    `json:"questions"`
			Answers   map[string]string `json:"answers"`
		}
		if json.Unmarshal(inputFields.ToolInput, &questionInput) == nil && validHookQuestion(questionInput.Questions) && len(questionInput.Answers) == 0 {
			return waitForRemoteDecision(ctx, cfg, permissionRequest{Event: event, Questions: questionInput.Questions}, inputFields.ToolInput, out)
		}
	}
	data, err = json.Marshal(event)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid hook destination")
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	// No proxy or redirects: hook credentials and metadata stay on loopback.
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("local session observer unavailable")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK && event.Name == "UserPromptSubmit" {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 2049))
		var decision struct {
			Decision string `json:"decision"`
		}
		if readErr != nil || len(body) > 2048 || json.Unmarshal(body, &decision) != nil || decision.Decision != "block" {
			return errors.New("invalid prompt guard decision")
		}
		if _, err := out.Write(body); err != nil {
			return errors.New("could not deliver prompt block decision")
		}
		return nil
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("local session observer returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// waitForRemoteDecision registers the permission request with the observer
// and blocks until Bridge decides, the wait limit passes, or Claude kills this
// helper because the person answered locally. Only an explicit decision is
// written to out; anything else leaves Claude's own dialog in charge.
func waitForRemoteDecision(ctx context.Context, cfg clientConfig, req permissionRequest, originalInput json.RawMessage, out io.Writer) error {
	u, err := url.Parse(cfg.PermissionURL)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.Path != "/permission" || u.User != nil {
		return errors.New("permission destination must be an authenticated loopback receiver")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, remoteWaitLimit+10*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.PermissionURL, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid permission destination")
	}
	httpReq.Header.Set("Authorization", "Bearer "+cfg.Token)
	httpReq.Header.Set("Content-Type", "application/json")
	transport := &http.Transport{Proxy: nil}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil // killed by Claude (answered locally) or timed out: no decision
		}
		return errors.New("local session observer unavailable")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("local session observer returned HTTP %d", resp.StatusCode)
	}
	var reply struct {
		Decision string   `json:"decision"`
		Answers  []string `json:"answers"`
		Confirm  string   `json:"confirm"`
	}
	// A free-text answer may be 16 KiB, and JSON escaping can expand it.
	// The hook supports at most eight answers; retain a bounded allowance.
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply); err != nil {
		return errors.New("invalid observer reply")
	}
	var decision map[string]any
	switch {
	case req.Event.Tool == "AskUserQuestion" && len(reply.Answers) > 0 && reply.Decision == "":
		var updated map[string]json.RawMessage
		if json.Unmarshal(originalInput, &updated) != nil || updated == nil {
			return errors.New("invalid question input")
		}
		answerValue, err := json.Marshal(map[string]string{req.Questions[0].Question: strings.Join(reply.Answers, ", ")})
		if err != nil {
			return err
		}
		updated["answers"] = answerValue
		decision = map[string]any{"permissionDecision": "allow", "updatedInput": updated}
	case req.Event.Tool == "Bash" && reply.Decision == "accept":
		decision = map[string]any{"behavior": "allow"}
	case req.Event.Tool == "Bash" && reply.Decision == "cancel":
		decision = map[string]any{"behavior": "deny", "message": "Rejected from Bridge", "interrupt": true}
	default:
		return nil
	}
	if req.Event.Tool == "AskUserQuestion" {
		writeErr := json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PermissionRequest", "decision": map[string]any{"behavior": "allow", "updatedInput": decision["updatedInput"]}}})
		confirmRemoteDecision(cfg, client, reply.Confirm, writeErr == nil)
		return writeErr
	}
	writeErr := json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PermissionRequest", "decision": decision}})
	confirmRemoteDecision(cfg, client, reply.Confirm, writeErr == nil)
	return writeErr
}

// confirmRemoteDecision tells the observer whether the decision reached
// stdout, so Bridge reports a decision as delivered only when Claude can read it.
func confirmRemoteDecision(cfg clientConfig, client *http.Client, token string, delivered bool) {
	if token == "" {
		return
	}
	body, err := json.Marshal(map[string]any{"token": token, "delivered": delivered})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(cfg.PermissionURL, "/permission")+"/confirm", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	if resp, err := client.Do(req); err == nil {
		_ = resp.Body.Close()
	}
}

// pendingKindForTool classifies a permission request from the structured tool
// name Claude's hook reports — never from tool input or terminal text.
func pendingKindForTool(tool string) bridge.PendingRequestKind {
	switch tool {
	case "Bash":
		return bridge.PendingKindCommand
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		return bridge.PendingKindFileChange
	case "AskUserQuestion":
		return bridge.PendingKindQuestion
	case "":
		return bridge.PendingKindOther
	default:
		return bridge.PendingKindTool
	}
}

type pending struct {
	request     bridge.PendingRequest
	agent       string
	command     string
	cwd         string
	description string
	questions   []hookQuestion
	createdAt   time.Time
	// registered is set once any hook helper has waited on this request, so
	// its ID is single-use: a later correlated request can never reuse it.
	registered bool
}

func (p pending) remoteOpen(now time.Time) bool {
	return p.registered && now.Before(p.createdAt.Add(remoteWaitLimit))
}

type state struct {
	transcript     transcriptBinding
	session        string
	prompt         string
	providerPrompt string
	guard          *promptGuard
	base           bridge.InteractionStateValue
	pending        map[string]pending
	tools          map[string]string
	// waiters holds the hook helpers currently waiting for a remote decision,
	// by pending request ID (remote-approval mode only).
	waiters map[string]*waiter
	// confirms maps a one-time token, sent with a decision, to the waiter the
	// helper must confirm delivery for.
	confirms map[string]*waiter
}

// keyFor returns the pending-map key apply uses for a tool event.
func (s *state) keyFor(e Event) string {
	id := e.ToolID
	if id == "" {
		id = s.tools[e.AgentID+"/"+e.Tool+"/"+e.ToolKey]
	}
	if id == "" {
		id = e.Tool
	}
	return e.AgentID + "/tool/" + id
}

func (s *state) apply(e Event) (bridge.Interaction, bool) {
	if e.Name == "SessionStart" && e.AgentID == "" {
		if s.session != e.SessionID || e.Source != "compact" {
			s.session, s.prompt, s.providerPrompt, s.base = e.SessionID, "", "", bridge.InteractionIdle
			clear(s.pending)
			clear(s.tools)
		}
	} else {
		if s.session == "" {
			s.session = e.SessionID
		}
		if s.session != e.SessionID {
			return bridge.Interaction{}, false
		}
		if e.Name == "UserPromptSubmit" && e.AgentID == "" {
			s.prompt = e.PromptID
			s.providerPrompt = e.ProviderPromptID
		}
		if e.PromptID != "" && s.prompt != "" && e.PromptID != s.prompt {
			return bridge.Interaction{}, false
		}
		if e.ProviderPromptID != "" && s.providerPrompt != "" && e.ProviderPromptID != s.providerPrompt {
			return bridge.Interaction{}, false
		}
		toolKey := e.AgentID + "/" + e.Tool + "/" + e.ToolKey
		if e.ToolID != "" {
			s.tools[toolKey] = e.ToolID
		}
		id := e.ToolID
		if id == "" {
			id = s.tools[toolKey]
		}
		if id == "" {
			id = e.Tool
		}
		key := e.AgentID + "/tool/" + id
		add := func(key string, typ bridge.PendingRequestType, kind bridge.PendingRequestKind) {
			if old, ok := s.pending[key]; ok && old.request.Type == typ {
				return
			}
			s.pending[key] = pending{request: bridge.PendingRequest{ID: uuid.NewString(), Type: typ, Kind: kind}, agent: e.AgentID}
		}
		switch e.Name {
		case "UserPromptSubmit":
			if e.AgentID != "" {
				return bridge.Interaction{}, false
			}
			clear(s.pending)
			clear(s.tools)
			s.base = bridge.InteractionWorking
		case "Interrupt":
			if e.AgentID != "" {
				return bridge.Interaction{}, false
			}
			clear(s.pending)
			clear(s.tools)
			s.base = bridge.InteractionIdle
		case "PreToolUse":
			s.base = bridge.InteractionWorking
			if e.Tool == "AskUserQuestion" {
				add(key, bridge.PendingRequestInput, bridge.PendingKindQuestion)
			}
		case "PermissionRequest":
			typ := bridge.PendingRequestApproval
			if e.Tool == "AskUserQuestion" {
				typ = bridge.PendingRequestInput
			}
			add(key, typ, pendingKindForTool(e.Tool))
		case "PostToolUse", "PostToolUseFailure":
			delete(s.pending, key)
			delete(s.tools, toolKey)
			s.base = bridge.InteractionWorking
		case "Elicitation":
			add(e.AgentID+"/elicitation/"+e.Server+"/"+e.ElicitationID, bridge.PendingRequestInput, bridge.PendingKindQuestion)
		case "ElicitationResult":
			delete(s.pending, e.AgentID+"/elicitation/"+e.Server+"/"+e.ElicitationID)
			s.base = bridge.InteractionWorking
		case "Stop", "StopFailure", "SubagentStop":
			for key, p := range s.pending {
				if p.agent == e.AgentID {
					delete(s.pending, key)
				}
			}
			if e.AgentID == "" {
				s.base = bridge.InteractionIdle
				if e.Name == "StopFailure" {
					s.base = bridge.InteractionUnknown
				}
			}
		case "SessionEnd":
			if e.AgentID != "" {
				return bridge.Interaction{}, false
			}
			clear(s.pending)
			clear(s.tools)
			s.base = bridge.InteractionUnknown
		case "Notification":
			// An idle notification does not mean a specific question is pending.
			// Permission/input notifications lack resolution identity; use the
			// request hooks above instead of creating unresolvable requests.
			if e.Notification != "idle_prompt" || e.AgentID != "" {
				return bridge.Interaction{}, false
			}
			s.base = bridge.InteractionIdle
		default:
			return bridge.Interaction{}, false
		}
	}
	s.releaseStaleWaiters()
	next := s.current()
	next.Evidence.Signal = e.Name
	if e.Name == "Stop" && e.AgentID == "" {
		next.Evidence.FinalMessage = e.FinalMessage
	}
	return next, true
}

// resolveRejected clears a request we denied with interrupt: Claude fires no
// Stop or PostToolUse hook for an interrupted turn. It changes state only if
// the request is still pending, so a cleanup that runs after a newer prompt
// already cleared it never marks that newer turn idle.
func (s *state) resolveRejected(id string) bool {
	removed := false
	for key, p := range s.pending {
		if p.request.ID == id {
			delete(s.pending, key)
			removed = true
		}
	}
	if removed && len(s.pending) == 0 {
		s.base = bridge.InteractionIdle
	}
	return removed
}

func (s *state) hasPending(id string) bool {
	for _, p := range s.pending {
		if p.request.ID == id {
			return true
		}
	}
	return false
}

// releaseStaleWaiters wakes, with no decision, every helper whose request
// Claude has invalidated (completed, stopped, new prompt, session reset), so
// a late remote decision can never apply to it.
func (s *state) releaseStaleWaiters() {
	for id, w := range s.waiters {
		if !s.hasPending(id) {
			delete(s.waiters, id)
			w.decision <- remoteDecision{}
		}
	}
}

// current projects the state into an Interaction. Structured approval is
// advertised only while a hook helper is actually waiting for the selected
// request, so it disappears as soon as the request is answered anywhere.
func (s *state) current() bridge.Interaction {
	next := bridge.Interaction{State: s.base, Evidence: bridge.InteractionEvidence{Source: "claude-hooks", Capability: capabilities}}
	// Stable selection across map iterations; approvals take precedence.
	selected := ""
	for key, p := range s.pending {
		if next.Pending == nil || (p.request.Type == bridge.PendingRequestApproval && next.Pending.Type != bridge.PendingRequestApproval) || (p.request.Type == next.Pending.Type && key < selected) {
			request := p.request
			next.Pending = &request
			selected = key
		}
	}
	if next.Pending != nil {
		next.State = bridge.InteractionWaitingForInput
		if next.Pending.Type == bridge.PendingRequestApproval {
			next.State = bridge.InteractionWaitingForApproval
			if w := s.waiters[next.Pending.ID]; w != nil && !w.exactOnly {
				next.Evidence.Capability.StructuredApprovalSupported = true
				next.Evidence.Capability.PendingSummarySupported = next.Pending.Summary != ""
			}
		}
	}
	return next
}

type permissionRequest struct {
	Event       Event          `json:"event"`
	Summary     string         `json:"summary"`
	Command     string         `json:"command"`
	Cwd         string         `json:"cwd"`
	Description string         `json:"description,omitempty"`
	Questions   []hookQuestion `json:"questions,omitempty"`
}

// remoteSummary builds the approval summary for a Bash permission request,
// matching Codex's actionable wording. ok is false when the request must stay
// observe-only (no cwd or command, control characters, or over the cap).
func remoteSummary(cwd, command string) (string, bool) {
	if strings.TrimSpace(cwd) == "" || strings.TrimSpace(command) == "" {
		return "", false
	}
	summary := "Run once in " + cwd + ": " + command
	return summary, validRemoteSummary(summary)
}

// validRemoteSummary admits no control characters at all (not even the
// newline and tab bridge.ValidateResponse allows): a multi-line command could
// hide what is really being approved.
func validRemoteSummary(summary string) bool {
	if summary == "" || len(summary) > remoteSummaryCap || !utf8.ValidString(summary) {
		return false
	}
	for _, r := range summary {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// remoteSummaryCap matches Bridge's pending_request_summary column limit.
const remoteSummaryCap = 200
