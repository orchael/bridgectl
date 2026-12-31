package codexapp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/orchael/bridgectl/internal/bridge"
)

// Capabilities is what this client can authoritatively report for a Codex
// session observed through app-server: full interaction state, approval
// state, and a privacy-safe pending-request summary derived from the
// approval/input request's own structured fields (never raw PTY output).
var Capabilities = bridge.InteractionCapabilities{
	InteractionStateSupported: true,
	ApprovalStateSupported:    true,
	PendingSummarySupported:   true,
}

const evidenceSource = "codex-app-server"

const dialTimeout = 10 * time.Second

// ResponseClient shares request identity with the observer's single reader.
// Pending responses are JSON-RPC answers to an outstanding request. Instruct is
// a separate explicit operation; no remote operation writes terminal bytes.
type ResponseClient struct {
	manual              manualState
	localReview         *localFrame
	receipts            map[receiptKey]directReceipt
	deferred            *deferredReview
	peer                peerProof
	acknowledged        *ownerTurn
	binding             *reviewBinding
	sessionID           string
	eventSink           func(bridge.AgentEvent) error
	journalFailed       bool
	rejectDecision      string
	everConnected       bool
	pendingTaskID       string
	pendingPromptID     string
	activeTaskID        string
	activePromptID      string
	lastActivityState   bridge.InteractionStateValue
	activity            bridge.ActivityBuffer
	turnID              string
	turnGeneration      uint64
	lastCompletedTurnID string
	messageThreadID     string
	messageTurnID       string
	completedMessages   map[string]struct{}
	completedTurns      []string
	// promptInFlight fences another turn/start until Codex has reported a
	// turn boundary. Ambiguous delivery must never be retried blindly.
	promptInFlight     bool
	interruptInFlight  bool
	promptRequestID    string
	interruptRequestID string
	instructionResults map[string]rpcResult
	questionSupport    bool
	mu                 sync.Mutex
	conn               *websocket.Conn
	state              observerState
	requestID          json.RawMessage
	questionID         string
	pendingDetail      *bridge.AgentPendingRequest
	approval           bool
	exactApproval      bool
	approvalReason     string
	submitted          bool
	remoteSubmitted    bool
	remoteDecision     string
	// answered records, per live relay connection, the RPC ids Bridge (not
	// the attached TUI) answered, so a delayed TUI answer to any of them is
	// dropped instead of reaching Codex as a second response, even after the
	// request was resolved or replaced, or ownership moved to another relay.
	// An entry is removed only when that relay connection closes.
	answered map[*websocket.Conn]map[string]struct{}
	closed   bool
	Updates  <-chan bridge.Interaction
}

type rpcResult struct {
	method     string
	owner      *websocket.Conn
	threadID   string
	taskID     string
	promptID   string
	generation uint64
	ch         chan rpcOutcome
}

type rpcOutcome struct {
	turnID string
	err    error
}

// AgentControlCapabilities describes the subset this TUI relay can support
// while its owning structured connection is live. Durable replay and process
// restart recovery require a direct app-server owner and remain false here.
func (c *ResponseClient) AgentControlCapabilities() bridge.AgentControlCapabilities {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil || c.state.threadID == "" {
		return bridge.AgentControlCapabilities{}
	}
	if c.journalFailed {
		return bridge.AgentControlCapabilities{ControlLevel: "observation_only"}
	}
	interruptSupported := c.state.status.Type != threadStatusActive || c.turnID != ""
	return bridge.AgentControlCapabilities{
		ControlLevel:                   "partial",
		StructuredPromptSupported:      true,
		PromptAcknowledgementSupported: true,
		StructuredQuestionsSupported:   c.questionSupport,
		StructuredApprovalSupported:    true,
		PendingSummarySupported:        true,
		RemoteResponseSupported:        true,
		TurnInterruptionSupported:      interruptSupported,
		StructuredResultsSupported:     true,
		EventReplaySupported:           c.eventSink != nil && !c.journalFailed,
	}
}

// SetQuestionSupport records an explicitly enabled app-server feature. A
// question observed from the provider also enables this session capability.
func (c *ResponseClient) SetQuestionSupport(enabled bool) {
	c.mu.Lock()
	c.questionSupport = c.questionSupport || enabled
	c.mu.Unlock()
}

func (c *ResponseClient) ControlUnavailable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed || c.conn == nil || c.journalFailed
}

func (c *ResponseClient) SetEventSink(sink func(bridge.AgentEvent) error) {
	c.mu.Lock()
	c.eventSink = sink
	c.mu.Unlock()
}

// emitEventLocked is called only with c.mu held, after provider frames have
// been allowlisted. A failed durable append disables replay capability.
func (c *ResponseClient) emitEventLocked(event bridge.AgentEvent) {
	if c.eventSink == nil || c.journalFailed {
		return
	}
	event.SessionID, event.Provider = c.sessionID, "codex"
	if event.TaskID == "" {
		event.TaskID = c.activeTaskID
	}
	if event.PromptID == "" {
		event.PromptID = c.activePromptID
	}
	if err := c.eventSink(event); err != nil {
		c.journalFailed = true
	}
}

func (c *ResponseClient) ActiveTurnID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.conn == nil {
		return ""
	}
	return c.turnID
}

// abandonRPCsLocked invalidates requests when the owning channel or turn
// disappears. A late reply is swallowed but cannot change the new owner.
func (c *ResponseClient) abandonRPCsLocked() {
	for id, pending := range c.instructionResults {
		select {
		case pending.ch <- rpcOutcome{err: bridge.ErrProviderDeliveryUnknown}:
		default:
		}
		delete(c.instructionResults, id)
	}
}

// retireTurnRPCsLocked bounds unresolved requests after the provider has
// authoritatively ended their turn. Late replies remain hidden from the TUI.
func (c *ResponseClient) retireTurnRPCsLocked(generation uint64) {
	for id, pending := range c.instructionResults {
		if pending.generation > generation || pending.ch != nil {
			continue
		}
		delete(c.instructionResults, id)
	}
}

// markRPCUnobservedLocked retains in-flight state until a provider response
// or turn boundary, while allowing completed generations to be reclaimed.
func (c *ResponseClient) markRPCUnobservedLocked(id string) {
	pending, ok := c.instructionResults[id]
	if !ok {
		return
	}
	if pending.generation < c.turnGeneration {
		delete(c.instructionResults, id)
		return
	}
	pending.ch = nil
	c.instructionResults[id] = pending
}

func (c *ResponseClient) Respond(ctx context.Context, pendingID, text string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.respondLocked(ctx, pendingID, text)
}

func (c *ResponseClient) respondLocked(ctx context.Context, pendingID, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed || c.journalFailed || c.state.pending == nil || c.state.pending.ID != pendingID || c.questionID == "" || len(c.requestID) == 0 || c.submitted {
		return bridge.ErrPendingRequestMismatch
	}
	// Burn the request before I/O: an ambiguous network failure is not safe
	// to retry. Provider evidence, never this write, clears attention.
	if !c.markRemoteAnswered() {
		return bridge.ErrPendingRequestMismatch
	}
	c.submitted = true
	c.remoteSubmitted = true
	c.rememberReceiptLocked("question.answered", false)
	b := mustJSON(envelope{JSONRPC: "2.0", ID: c.requestID, Result: mustJSON(map[string]any{"answers": map[string]any{c.questionID: map[string]any{"answers": []string{text}}}})})
	return c.conn.Write(ctx, websocket.MessageText, b)
}

// remoteAnswerCap bounds remembered answers per relay connection. At the cap
// further remote decisions are refused rather than forgetting history.
const remoteAnswerCap = 1024

// markRemoteAnswered records the current request as answered remotely. It must
// be called with c.mu held, before the answer is written; false means the
// connection's history is full and the remote answer must not be sent.
func (c *ResponseClient) markRemoteAnswered() bool {
	if c.answered == nil {
		c.answered = map[*websocket.Conn]map[string]struct{}{}
	}
	set := c.answered[c.conn]
	if set == nil {
		set = map[string]struct{}{}
		c.answered[c.conn] = set
	}
	if len(set) >= remoteAnswerCap {
		return false
	}
	set[string(c.requestID)] = struct{}{}
	return true
}

// Decide answers only an explicitly supported command approval, once.
func (c *ResponseClient) Decide(ctx context.Context, pendingID, decision string) error {
	if decision != "accept" && decision != "cancel" && decision != "decline" {
		return bridge.ErrInvalidResponse
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.decideLocked(ctx, pendingID, decision, false)
}

func (c *ResponseClient) decideLocked(ctx context.Context, pendingID, decision string, exact bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed || c.journalFailed || (exact && !c.exactApproval) || (!exact && !c.approval) || c.state.pending == nil || c.state.pending.ID != pendingID || c.submitted || len(c.requestID) == 0 {
		return bridge.ErrPendingRequestMismatch
	}
	return c.sendDecisionLocked(ctx, decision, false)
}

func (c *ResponseClient) sendDecisionLocked(ctx context.Context, decision string, local bool) error {
	if !c.markRemoteAnswered() {
		return bridge.ErrPendingRequestMismatch
	}
	c.submitted = true
	c.remoteSubmitted = true
	c.remoteDecision = decision
	kind := "approval.rejected"
	if decision == "accept" {
		kind = "approval.approved"
	}
	c.rememberReceiptLocked(kind, local)
	return c.conn.Write(ctx, websocket.MessageText, mustJSON(envelope{JSONRPC: "2.0", ID: c.requestID, Result: mustJSON(map[string]string{"decision": decision})}))
}

// Watch provides a read-only secondary status subscription. The provider uses
// Proxy instead so pending requests are observed on the owning connection.
func Watch(ctx context.Context, wsURL string, logger *slog.Logger) (<-chan bridge.Interaction, error) {
	if logger == nil {
		logger = slog.Default()
	}
	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("codexapp: dial %s: %w", wsURL, err)
	}

	if err := sendInitialize(ctx, conn); err != nil {
		_ = conn.Close(websocket.StatusInternalError, "initialize failed")
		return nil, err
	}

	out := make(chan bridge.Interaction, 8)
	go runObserver(ctx, conn, out, logger)
	return out, nil
}

func sendInitialize(ctx context.Context, conn *websocket.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	req := envelope{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`1`),
		Method:  methodInitialize,
		Params: mustJSON(initializeParams{ClientInfo: clientInfo{
			Name: "bridgectl-observer", Version: "1",
		}, Capabilities: map[string]bool{"experimentalApi": true}}),
	}
	b, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		return fmt.Errorf("codexapp: send initialize: %w", err)
	}
	// Read until we see the response to id=1 (a notification, e.g.
	// remoteControl/status/changed, may legitimately arrive first — see the
	// real app-server capture in docs/codex-app-server-observer.md).
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return fmt.Errorf("codexapp: read initialize response: %w", err)
		}
		var env envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		if len(env.ID) > 0 && env.Method == "" {
			if env.Error != nil {
				return fmt.Errorf("codexapp: initialize rejected: %s", env.Error.Message)
			}
			return nil
		}
	}
}

// observerState tracks just enough to translate the wire protocol into
// Interaction values: which thread we've adopted (the first one seen — a
// single interactive TUI session creates exactly one), and the most
// recently seen pending approval/input request (for identity/summary only;
// authoritative clearing still comes solely from a later ThreadStatus that
// no longer carries the corresponding activeFlag).
type observerState struct {
	threadID string
	pending  *bridge.PendingRequest
	status   threadStatusPayload
}

func runObserver(ctx context.Context, conn *websocket.Conn, out chan<- bridge.Interaction, logger *slog.Logger) {
	defer close(out)
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	st := &observerState{}
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() == nil {
				logger.Debug("codexapp: observer connection ended", "error", err)
			}
			return
		}
		var env envelope
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		if env.Method == "" {
			continue // a response to a request we never sent (shouldn't happen)
		}
		interaction, ok := handleMessage(st, env, logger)
		if !ok {
			continue
		}
		select {
		case out <- interaction:
		case <-ctx.Done():
			return
		}
	}
}

// handleMessage updates st from one incoming notification/request and
// returns the Interaction to emit, if this message is authoritative
// evidence of a state that should be reported.
func handleMessage(st *observerState, env envelope, logger *slog.Logger) (bridge.Interaction, bool) {
	switch env.Method {
	case methodThreadStarted:
		var p threadStartedParams
		if err := json.Unmarshal(env.Params, &p); err != nil || p.Thread.ID == "" {
			return bridge.Interaction{}, false
		}
		if st.threadID == "" {
			st.threadID = p.Thread.ID
		}
		if p.Thread.ID != st.threadID {
			return bridge.Interaction{}, false
		}
		return statusToInteraction(st, p.Thread.Status), true

	case methodThreadStatusChanged:
		var p threadStatusChangedParams
		if err := json.Unmarshal(env.Params, &p); err != nil {
			return bridge.Interaction{}, false
		}
		if st.threadID == "" {
			st.threadID = p.ThreadID // observer connected after thread/started already fired
		}
		if p.ThreadID != st.threadID {
			return bridge.Interaction{}, false
		}
		return statusToInteraction(st, p.Status), true

	case methodItemCommandExecApproval, methodItemFileChangeApproval, methodItemPermissionsApproval:
		var p commandApprovalParams
		if json.Unmarshal(env.Params, &p) != nil || p.ThreadID != st.threadID {
			return bridge.Interaction{}, false
		}
		st.pending = approvalPending(env, p)
		if hasFlag(st.status.ActiveFlags, activeFlagWaitingOnApproval) {
			return statusToInteraction(st, st.status), true
		}
		return bridge.Interaction{}, false
	case methodExecCommandApproval:
		st.pending = pendingFromExecApproval(env)
		return bridge.Interaction{}, false // wait for the ThreadStatus that follows

	case methodApplyPatchApproval:
		st.pending = pendingFromApplyPatch(env)
		return bridge.Interaction{}, false

	case methodItemToolRequestUserInput:
		var p toolRequestUserInputParams
		if json.Unmarshal(env.Params, &p) != nil || p.ThreadID != st.threadID {
			return bridge.Interaction{}, false
		}
		st.pending = pendingFromUserInput(env)
		if hasFlag(st.status.ActiveFlags, activeFlagWaitingOnUserInput) {
			return statusToInteraction(st, st.status), true
		}
		return bridge.Interaction{}, false

	default:
		return bridge.Interaction{}, false
	}
}

// statusToInteraction is the sole place authoritative Codex ThreadStatus
// values become bridge.InteractionStateValue — grounded directly in the
// real ThreadStatus/ThreadActiveFlag enum (see protocol.go's doc comment):
// idle -> Idle, active with waitingOnApproval/waitingOnUserInput -> the
// matching waiting state (with the last-seen pending request attached),
// plain active -> Working, anything else -> Unknown. A transition away from
// a waiting flag (to plain active, or to idle) is itself the authoritative
// evidence that clears Pending — never inferred from anything bridgectl did
// locally.
func statusToInteraction(st *observerState, status threadStatusPayload) bridge.Interaction {
	st.status = status
	now := time.Now().UTC()
	interaction := bridge.Interaction{
		UpdatedAt:      now,
		LastActivityAt: now,
		Evidence:       bridge.InteractionEvidence{Source: evidenceSource, Capability: Capabilities},
	}
	switch status.Type {
	case threadStatusIdle:
		interaction.State = bridge.InteractionIdle
		st.pending = nil
	case threadStatusActive:
		switch {
		case hasFlag(status.ActiveFlags, activeFlagWaitingOnApproval):
			interaction.State = bridge.InteractionWaitingForApproval
			interaction.Pending = st.pending
		case hasFlag(status.ActiveFlags, activeFlagWaitingOnUserInput):
			interaction.State = bridge.InteractionWaitingForInput
			interaction.Pending = st.pending
		default:
			interaction.State = bridge.InteractionWorking
			st.pending = nil
		}
	case threadStatusNotLoaded, threadStatusSystemError:
		interaction.State = bridge.InteractionUnknown
		st.pending = nil
	default:
		interaction.State = bridge.InteractionUnknown
		st.pending = nil
	}
	return interaction
}

func hasFlag(flags []string, want string) bool {
	for _, f := range flags {
		if f == want {
			return true
		}
	}
	return false
}

// summaryCap bounds any derived summary to a short label, matching
// bridge.PendingRequest.Summary's privacy contract (a label, not a
// transcript) and Bridge's own pending_request_summary column limit.
const summaryCap = 200

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func pendingFromExecApproval(env envelope) *bridge.PendingRequest {
	var p execCommandApprovalParams
	if err := json.Unmarshal(env.Params, &p); err != nil || p.CallID == "" {
		return nil
	}
	summary := "Run a command"
	if len(p.Command) > 0 {
		summary = "Run: " + truncate(strings.Join(p.Command, " "), summaryCap)
	}
	return &bridge.PendingRequest{ID: p.CallID, Type: bridge.PendingRequestApproval, Summary: summary, Kind: bridge.PendingKindCommand}
}

func pendingFromApplyPatch(env envelope) *bridge.PendingRequest {
	var p applyPatchApprovalParams
	if err := json.Unmarshal(env.Params, &p); err != nil || p.CallID == "" {
		return nil
	}
	paths := make([]string, 0, len(p.FileChanges))
	for _, fc := range p.FileChanges {
		if fc.Path != "" {
			paths = append(paths, fc.Path)
		}
	}
	summary := "Apply a patch"
	if len(paths) > 0 {
		summary = "Apply changes to: " + truncate(strings.Join(paths, ", "), summaryCap)
	}
	return &bridge.PendingRequest{ID: p.CallID, Type: bridge.PendingRequestApproval, Summary: summary, Kind: bridge.PendingKindFileChange}
}

func pendingFromUserInput(env envelope) *bridge.PendingRequest {
	var p toolRequestUserInputParams
	if err := json.Unmarshal(env.Params, &p); err != nil || p.ItemID == "" {
		return nil
	}
	summary := "Waiting for your answer"
	if len(p.Questions) > 0 && p.Questions[0].Text != "" {
		summary = truncate(p.Questions[0].Text, summaryCap)
	}
	return &bridge.PendingRequest{ID: p.ItemID, Type: bridge.PendingRequestInput, Summary: summary, Kind: bridge.PendingKindQuestion}
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
