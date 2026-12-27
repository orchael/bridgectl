package bridgecontrol

import (
	"container/list"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/orchael/bridgectl/internal/bridge"
)

const (
	dialTimeout           = 10 * time.Second
	writeTimeout          = 10 * time.Second
	helloAckTimeout       = 10 * time.Second
	defaultHeartbeatEvery = 30 * time.Second
	eventQueueSize        = 64
	// shutdownFlushBudget bounds the best-effort attempt to send any
	// lifecycle notifications still queued when a graceful shutdown begins,
	// matching the 2s budgets Supervisor already gives telemetry/control
	// Close calls elsewhere.
	shutdownFlushBudget = 2 * time.Second
)

// minIdleReadTimeout is a var (not const) so tests can shrink it to keep a
// silent-connection detection test fast without changing production
// behavior.
var minIdleReadTimeout = 30 * time.Second

// Config configures a Client. Endpoint and Credential are required; a
// Client should simply not be constructed (or Started) when Bridge
// enrollment has no control endpoint/credential, per the "no Bridge
// configuration means no control connection is attempted" invariant.
type Config struct {
	AgentInteractionFunc         func(context.Context, string, json.RawMessage) (json.RawMessage, string)
	AgentInteractionEvidenceFunc func(string, string, string, uint64, string, string, string) (json.RawMessage, string)
	AgentPromptFunc              func(context.Context, json.RawMessage) (json.RawMessage, string)
	AgentReadFunc                func(context.Context, string, json.RawMessage) (json.RawMessage, string)
	StartFunc                    func(context.Context, StartRequest) error
	// Scoped callbacks require protected containment and an authoritative,
	// session-long lease hold with rollback-resistant state. The Desktops effect
	// reservation alone is not a hold. No production implementation currently
	// supplies these guarantees. The match callback must verify the complete
	// lease and session binding before input is sealed or stop is dispatched.
	ScopedStartFunc          func(context.Context, StartRequest) error
	ScopedStopFunc           func(context.Context, LeaseSealRequest) error
	ScopedSessionMatchesFunc func(context.Context, LeaseSealRequest) (bool, error)
	StopFunc                 func(context.Context, StopRequest) error
	TerminalSupervisor       func() *bridge.Supervisor
	CommandPath              string
	ObserveFunc              func(string, uint64, int, int) (bridge.ActivityWindow, error)
	InstructionFunc          func(context.Context, string, string, string) error
	// Set true only when a nil callback result proves a matching provider RPC
	// response, not merely a socket write or local queue acceptance.
	InstructionAcknowledgesProvider bool
	InterruptFunc                   func(context.Context, string, string, string) error
	InterruptAcknowledgesProvider   bool
	// Prefer this for adapters that can distinguish a provider RPC result
	// from delivery of an interactive terminal stop key.
	InterruptWithReceiptFunc func(context.Context, string, string, string) (bridge.InterruptReceipt, error)
	// ScopedInstructionFunc must hold independently verified current lease and
	// rollback-resistant authority across input. No production implementation
	// is registered; a reservation or status check is insufficient.
	ScopedInstructionFunc func(context.Context, Command) error
	// DiagnoseFunc returns the canonical schema-versioned diagnostic report
	// for a session as JSON (see DiagnosticRequest). nil disables the
	// diagnose_session capability.
	DiagnoseFunc func(sessionID string) ([]byte, error)
	RespondFunc  func(context.Context, string, string, string) error
	ApprovalFunc func(context.Context, string, string, string) error
	// Endpoint is the control-plane WebSocket URL, e.g.
	// "wss://control.bridge.orchael.dev/v1/control". Taken verbatim from
	// Bridge's enrollment response; never hard-coded here.
	Endpoint string
	// Credential is the bri_... control-only credential. Never the
	// telemetry-only brc_ credential.
	Credential string
	// BridgectlVersion is sent in hello.bridgectl_version.
	BridgectlVersion string
	// InstallationID is used only for status reporting/logging.
	InstallationID string

	// StatusPath, if set, receives a small JSON status snapshot on every
	// connection-state change, for `bridgectl doctor` to read. Optional.
	StatusPath string
	// RevisionPath, if set, persists per-session revision counters so they
	// survive a daemon restart. Optional but strongly recommended in
	// production wiring (see RevisionStore's doc comment).
	RevisionPath string

	// SnapshotFunc returns the current authoritative list of active
	// sessions. Called once per successful (re)connect, immediately after
	// hello_ack. A nil result is treated as zero active sessions.
	SnapshotFunc func() []SessionSnapshot

	// HTTPClient overrides the client used for the WebSocket upgrade
	// request. Nil (the default) uses coder/websocket's own default
	// client/transport, which performs normal TLS certificate verification.
	// This exists for tests to point at a local TLS test server (e.g.
	// httptest.NewTLSServer's own .Client(), which trusts that server's
	// certificate) — production wiring must never set this to a client with
	// relaxed certificate verification.
	HTTPClient *http.Client

	Logger *slog.Logger
}

// queuedNotification is what Client.pending holds: a SessionSnapshot plus
// the instant it was enqueued, so a subsequent reconciliation can tell
// whether it predates the authoritative snapshot that just superseded it
// (see drainStalePending).
type queuedNotification struct {
	position   *list.Element
	info       SessionSnapshot
	enqueuedAt time.Time
}

// Client is the optional outbound control-plane WebSocket client. All
// exported methods are non-blocking and safe to call from the Supervisor's
// hot path; the actual network I/O happens on a single background
// goroutine started by Start.
type Client struct {
	commandMu          sync.Mutex
	startMu            sync.Mutex
	leaseMu            sync.Mutex
	workerMu           sync.Mutex
	workerWG           sync.WaitGroup
	workerStopping     bool
	workerCtx          context.Context
	workerCancel       context.CancelFunc
	workerSlots        chan struct{}
	commandSlots       chan struct{}
	agentReadSlots     chan struct{}
	agentOverloadSlots chan struct{}
	agentPromptSlots   chan struct{}
	stopSlots          chan struct{}
	sealSlots          chan struct{}
	// identityMu guards organizationID/installationID independently of
	// commandMu: executeCommand holds commandMu for the lifetime of a
	// dispatched remote action, up to 30s (see command.go). setStatus reads
	// these fields on every state transition, including the deferred call
	// in run() when Close is tearing the client down under a short caller
	// deadline (enrollment reload's 5s budget) — it must never wait behind
	// an in-flight command for that long.
	identityMu     sync.Mutex
	organizationID string
	installationID string
	// lastConnectedAt is guarded by identityMu; see Status.LastConnectedAt.
	lastConnectedAt time.Time
	cfg             Config
	revisions       *RevisionStore
	rng             *rand.Rand
	rngMu           sync.Mutex

	// interactions allocates bridgecontrol's own restart-durable wire
	// revision for interaction-state updates, independent of the session
	// lifecycle revision in c.revisions. Persisted alongside it (see New)
	// for the same restart-recovery reason RevisionStore's doc comment
	// gives for lifecycle revisions: without persistence, a daemon restart
	// would reissue a low interaction revision that Bridge would reject as
	// stale against what it already has on file.
	interactions *RevisionStore
	// A failed row is retired only after Bridge acknowledges the snapshot
	// that carried its terminal status.
	snapshotMu         sync.Mutex // serializes terminal retirement with revision allocation
	snapshotPending    map[string]snapshotRetirement
	failedEventPending map[string]failedEventRetirement
	deferredFailed     bool // an authoritative snapshot could not fit all known failures
	// lastSentLocalRev records, per session, the Supervisor-local
	// bridge.Interaction.Revision most recently included on the wire, so an
	// unchanged interaction state is never resent (and never consumes a new
	// wire revision) on every incremental lifecycle event. In practice only
	// ever touched from the single serve goroutine (see
	// sendEvent/sendSnapshot); guarded with its own mutex regardless so that
	// invariant is enforced rather than merely assumed.
	interactionMu    sync.Mutex
	lastSentLocalRev map[string]int64

	// pending holds at most one queued notification per session_id: a
	// repeated Notify for a session already pending simply overwrites its
	// entry with the latest state, rather than queuing a second item. This
	// guarantees a session's latest reported state is never lost to a plain
	// FIFO eviction — only distinct *sessions* compete for the bounded
	// eventQueueSize slots (see the overflow handling in Notify), not
	// individual updates to the same session.
	mu           sync.Mutex
	pending      map[string]queuedNotification
	pendingOrder list.List
	// dirty signals serve's select loop that pending has at least one entry
	// worth draining. Buffered 1: multiple Notify calls between drains
	// collapse into a single wakeup, which is fine since the wakeup always
	// drains the entire map, not just one entry.
	dirty chan struct{}
	// reconcileCh requests a fresh authoritative snapshot at the next
	// opportunity. Fed by readLoop on a server-reported revision_gap and by
	// Notify when the pending map overflows (see Notify) — both cases where
	// the queue can no longer be trusted to converge on its own and a
	// snapshot is the only way back to a known-correct state.
	reconcileCh chan struct{}

	closeCh   chan struct{}
	closeOnce sync.Once
	doneCh    chan struct{}
}

type snapshotRetirement struct {
	failedRevisions map[string]int64
	moreFailed      bool
}

type failedEventRetirement struct {
	sessionID string
	revision  int64
}

type preparedEvent struct {
	msgType   string
	messageID string
	payload   sessionPayload
}

// New constructs a Client. It does not connect until Start is called.
func New(cfg Config) *Client {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	workerCtx, workerCancel := context.WithCancel(context.Background())
	return &Client{
		workerCtx:          workerCtx,
		workerCancel:       workerCancel,
		workerSlots:        make(chan struct{}, 16),
		commandSlots:       make(chan struct{}, 4),
		agentReadSlots:     make(chan struct{}, agentReadConcurrency),
		agentOverloadSlots: make(chan struct{}, 1),
		agentPromptSlots:   make(chan struct{}, 2),
		stopSlots:          make(chan struct{}, 8),
		sealSlots:          make(chan struct{}, 8),
		cfg:                cfg,
		revisions:          NewRevisionStore(cfg.RevisionPath),
		interactions:       NewRevisionStore(interactionRevisionPath(cfg.RevisionPath)),
		lastSentLocalRev:   make(map[string]int64),
		rng:                rand.New(rand.NewSource(time.Now().UnixNano())),
		pending:            make(map[string]queuedNotification),
		dirty:              make(chan struct{}, 1),
		reconcileCh:        make(chan struct{}, 1),
		closeCh:            make(chan struct{}),
		doneCh:             make(chan struct{}),
	}
}

// interactionRevisionPath derives a sibling path for the interaction-state
// revision store from the lifecycle revision store's path, keeping the two
// independent persisted files rather than interleaving two counters in one.
// An empty base path (revision persistence disabled) stays empty, matching
// RevisionStore's own in-memory-only fallback.
func interactionRevisionPath(base string) string {
	return InteractionRevisionPath(base)
}

// InteractionRevisionPath is the exported form of interactionRevisionPath for
// read-only consumers (see `bridgectl session diagnose`).
func InteractionRevisionPath(base string) string {
	if base == "" {
		return ""
	}
	return base + ".interaction"
}

// Start begins the background connect/reconnect loop. It returns
// immediately; ctx bounds the connection's lifetime in addition to Close.
func (c *Client) Start(ctx context.Context) {
	go c.run(ctx)
}

// Notify enqueues a session lifecycle change for publication to Bridge. It
// never blocks the caller (the Supervisor). Repeated calls for the same
// session_id coalesce into a single pending entry holding the latest state,
// so no update is ever silently lost to eviction just because the *same*
// session changed state again before it could be sent.
//
// The bounded eventQueueSize instead limits how many *distinct* sessions
// may be pending at once — a much rarer condition in practice, since the
// Supervisor's own concurrency limits bound how many sessions can be
// simultaneously active. If that limit is ever hit, the oldest pending
// session is evicted to make room, but — unlike a plain drop — this also
// schedules a fresh authoritative snapshot (scheduleReconcile) rather than
// letting Bridge's view of the evicted session drift indefinitely until
// some future reconnect: the very next snapshot re-derives every session's
// true current state from the Supervisor directly, so nothing is lost for
// longer than it takes to send one more snapshot.
func (c *Client) Notify(info SessionSnapshot) {
	c.mu.Lock()
	previous, alreadyPending := c.pending[info.SessionID]
	if !alreadyPending && len(c.pending) >= eventQueueSize {
		oldest := c.pendingOrder.Front()
		oldestID := oldest.Value.(string)
		c.pendingOrder.Remove(oldest)
		delete(c.pending, oldestID)
		c.cfg.Logger.Warn("bridgecontrol: pending notification queue full, evicted oldest session and scheduled reconciliation", "evicted_session_id", oldestID, "new_session_id", info.SessionID)
		c.scheduleReconcile()
	}
	position := previous.position
	if position != nil {
		c.pendingOrder.MoveToBack(position)
	} else {
		position = c.pendingOrder.PushBack(info.SessionID)
	}
	c.pending[info.SessionID] = queuedNotification{info: info, enqueuedAt: time.Now(), position: position}
	c.mu.Unlock()

	select {
	case c.dirty <- struct{}{}:
	default:
	}
}

// scheduleReconcile requests a fresh authoritative snapshot at the next
// opportunity. Safe to call from any goroutine and at any time (including
// while disconnected, in which case the request is simply picked up by the
// next connection's serve loop).
func (c *Client) scheduleReconcile() {
	select {
	case c.reconcileCh <- struct{}{}:
	default:
	}
}

// Close stops the client and waits for its background goroutine to exit, or
// for ctx to expire. It is safe to call multiple times.
func (c *Client) Close(ctx context.Context) error {
	c.closeOnce.Do(func() { c.stopStartWorkers(); close(c.closeCh) })
	select {
	case <-c.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) run(ctx context.Context) {
	defer close(c.doneCh)
	defer func() { c.stopStartWorkers(); c.workerWG.Wait() }()
	defer c.setStatus(StateDisconnected, "")

	attempt := 0
	for {
		select {
		case <-c.closeCh:
			return
		case <-ctx.Done():
			return
		default:
		}

		c.setStatus(StateConnecting, "")
		err := c.connectAndServe(ctx)
		if err == nil {
			return // graceful local shutdown
		}
		attempt++
		c.setStatus(classifyStatus(err), err.Error())
		delay := c.nextBackoff(attempt)
		c.cfg.Logger.Warn("bridgecontrol: connection lost, reconnecting", "error", err, "attempt", attempt, "delay", delay)
		select {
		case <-time.After(delay):
		case <-c.closeCh:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (c *Client) nextBackoff(attempt int) time.Duration {
	c.rngMu.Lock()
	defer c.rngMu.Unlock()
	return backoffDelay(attempt, c.rng)
}

func (c *Client) setStatus(state State, lastErr string) {
	if c.cfg.StatusPath == "" {
		return
	}
	// The server's hello_ack is authoritative; startup configuration may
	// omit the installation ID or refer to a previous enrollment.
	c.identityMu.Lock()
	installationID := c.installationID
	c.identityMu.Unlock()
	if installationID == "" {
		installationID = c.cfg.InstallationID
	}
	now := time.Now().UTC()
	c.identityMu.Lock()
	if state == StateConnected {
		c.lastConnectedAt = now
	} else if c.lastConnectedAt.IsZero() {
		// Carry the value across a daemon restart.
		if prev, err := ReadStatus(c.cfg.StatusPath); err == nil {
			c.lastConnectedAt = prev.LastConnectedAt
		}
	}
	lastConnected := c.lastConnectedAt
	c.identityMu.Unlock()
	st := Status{State: state, InstallationID: installationID, LastError: lastErr, UpdatedAt: now, LastConnectedAt: lastConnected}
	if err := WriteStatus(c.cfg.StatusPath, st); err != nil {
		c.cfg.Logger.Warn("bridgecontrol: failed to persist status", "error", err)
	}
}

// classifyStatus turns a connection failure into a coarse status for
// `doctor`. Bridge's control protocol has no dedicated error code
// distinguishing "credential rejected" from other closes (see
// docs/control-plane-v1.md); this is a best-effort classification based on
// the documented HTTP status codes and close reason text.
func classifyStatus(err error) State {
	if err == nil {
		return StateDisconnected
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "401"), strings.Contains(msg, "invalid control credential"), strings.Contains(msg, "credential no longer valid"):
		return StateAuthRejected
	case strings.Contains(msg, "503"), strings.Contains(msg, "too many connections"):
		return StateUnavailable
	default:
		return StateDisconnected
	}
}

func (c *Client) connectAndServe(parent context.Context) error {
	dialCtx, cancel := context.WithTimeout(parent, dialTimeout)
	defer cancel()

	conn, resp, err := websocket.Dial(dialCtx, c.cfg.Endpoint, &websocket.DialOptions{
		HTTPClient: c.cfg.HTTPClient,
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + c.cfg.Credential}},
	})
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dial control endpoint: HTTP %d: %w", resp.StatusCode, err)
		}
		return fmt.Errorf("dial control endpoint: %w", err)
	}
	conn.SetReadLimit(maxMessageBytes)
	defer func() { _ = conn.CloseNow() }()

	if err := c.sendHello(parent, conn); err != nil {
		return err
	}
	ack, err := c.readHelloAck(parent, conn)
	if err != nil {
		return err
	}
	c.identityMu.Lock()
	c.organizationID = ack.OrganizationID
	c.installationID = ack.InstallationID
	c.identityMu.Unlock()
	c.setStatus(StateConnected, "")
	c.cfg.Logger.Info("bridgecontrol: connected", "installation_id", ack.InstallationID, "heartbeat_interval_s", ack.HeartbeatIntervalSeconds)
	c.snapshotMu.Lock()
	c.snapshotPending = nil // Old-connection acknowledgements cannot retire new snapshots.
	c.failedEventPending = nil
	c.deferredFailed = false
	c.snapshotMu.Unlock()

	overflow, err := c.sendAuthoritativeSnapshot(parent, conn)
	if err != nil {
		return err
	}

	heartbeatInterval := time.Duration(ack.HeartbeatIntervalSeconds) * time.Second
	if heartbeatInterval <= 0 {
		heartbeatInterval = defaultHeartbeatEvery
	}
	return c.serve(parent, conn, heartbeatInterval, overflow)
}

func (c *Client) serve(ctx context.Context, conn *websocket.Conn, heartbeatInterval time.Duration, overflow []SessionSnapshot) error {
	readErrCh := make(chan error, 1)
	// idleReadTimeout detects a silently dead connection (e.g. a network
	// partition or a docker/NAT path black-holing packets) that never
	// produces an explicit read/write error: a TCP write can keep
	// "succeeding" locally (accepted into the kernel send buffer) long after
	// delivery has actually stopped, so relying on write errors alone can
	// leave a dead connection undetected for a very long time. Bounding
	// every read to a few heartbeat intervals means bridgectl notices within
	// a bounded window even when the peer never sends a close frame, mirroring
	// Bridge's own 90s server-side idle timeout for a 30s heartbeat interval.
	idleReadTimeout := 3 * heartbeatInterval
	if idleReadTimeout < minIdleReadTimeout {
		idleReadTimeout = minIdleReadTimeout
	}
	go c.readLoop(ctx, conn, idleReadTimeout, readErrCh)
	for _, session := range overflow {
		if err := c.sendEvent(ctx, conn, session); err != nil {
			return err
		}
	}

	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.closeCh:
			// Supervisor.Shutdown/Close already enqueues final terminal
			// notifications (e.g. session_stopped) before calling
			// Client.Close; without a best-effort flush here they would sit
			// in the queue forever once the socket closes, leaving Bridge's
			// view of those sessions stale until a reconnect that may never
			// happen.
			c.flushPendingEvents(conn)
			_ = conn.Close(websocket.StatusNormalClosure, "client shutting down")
			return nil
		case <-ctx.Done():
			c.flushPendingEvents(conn)
			_ = conn.Close(websocket.StatusNormalClosure, "shutting down")
			return nil
		case err := <-readErrCh:
			return err
		case <-c.reconcileCh:
			overflow, err := c.sendAuthoritativeSnapshot(ctx, conn)
			if err != nil {
				return err
			}
			for _, session := range overflow {
				if err := c.sendEvent(ctx, conn, session); err != nil {
					return err
				}
			}
		case <-ticker.C:
			if err := c.sendHeartbeat(ctx, conn); err != nil {
				return err
			}
		case <-c.dirty:
			c.snapshotMu.Lock()
			prepared := make([]preparedEvent, 0)
			for _, item := range c.drainAllPending() {
				prepared = append(prepared, c.prepareEventLocked(item.info))
			}
			c.snapshotMu.Unlock()
			for _, event := range prepared {
				if err := c.sendPreparedEvent(ctx, conn, event); err != nil {
					return err
				}
			}
		}
	}
}

// readLoop owns the connection's only Read call, per coder/websocket's
// single-reader requirement. It runs concurrently with serve's writes
// (concurrent Read+Write from separate goroutines is explicitly supported).
// Each read is individually bounded by idleTimeout so a peer that stops
// responding entirely (rather than closing cleanly) is still detected.
const commandQueueCapacity = 16

func (c *Client) readLoop(ctx context.Context, conn *websocket.Conn, idleTimeout time.Duration, errCh chan<- error) {
	terminals := &terminalManager{supervisor: c.cfg.TerminalSupervisor, ttl: 15 * time.Second}
	defer terminals.close()
	commandCtx, commandCancel := context.WithCancel(ctx)
	defer commandCancel()
	// One bounded queue per connection preserves command order while keeping
	// the reader free to admit a stop during a slow instruction or approval.
	commandQueue := make(chan Command, commandQueueCapacity)
	startCommandWorker := func() bool {
		return c.launchWorker(c.commandSlots, func(workerCtx context.Context) {
			for {
				select {
				case <-workerCtx.Done():
					return
				case <-commandCtx.Done():
					return
				case command := <-commandQueue:
					if commandCtx.Err() != nil {
						return
					}
					result := c.executeCommand(commandCtx, command)
					_ = c.writeEnvelope(commandCtx, conn, "command_result", result)
				}
			}
		})
	}
	commandWorker := startCommandWorker()
	for {
		rctx, cancel := context.WithTimeout(ctx, idleTimeout)
		_, data, err := conn.Read(rctx)
		cancel()
		if err != nil {
			select {
			case errCh <- err:
			default:
			}
			return
		}
		var env envelope
		if err := json.Unmarshal(data, &env); err != nil {
			select {
			case errCh <- fmt.Errorf("malformed server message: %w", err):
			default:
			}
			return
		}
		if env.ProtocolVersion != ProtocolVersion {
			select {
			case errCh <- fmt.Errorf("unsupported protocol_version %d in server message (want %d)", env.ProtocolVersion, ProtocolVersion):
			default:
			}
			return
		}
		switch env.Type {
		case "start_session":
			var request StartRequest
			if json.Unmarshal(env.Payload, &request) != nil {
				continue
			}
			if !c.launchStartWorker(func(workerCtx context.Context) {
				_ = c.writeEnvelope(workerCtx, conn, "start_session_result", c.executeStart(workerCtx, request))
			}) {
				// A duplicate of an already-running request may reach this limit;
				// do not claim a definitive rejection while its outcome is unknown.
				_ = c.writeEnvelope(ctx, conn, "start_session_result", CommandResult{ID: request.ID, Status: "unknown", Code: "delivery_unknown"})
			}
		case "lease_seal":
			var request LeaseSealRequest
			if json.Unmarshal(env.Payload, &request) != nil {
				continue
			}
			if !c.launchSealWorker(func(workerCtx context.Context) {
				_ = c.writeEnvelope(workerCtx, conn, "lease_seal_result", c.executeLeaseSeal(workerCtx, request))
			}) {
				_ = c.writeEnvelope(ctx, conn, "lease_seal_result", CommandResult{ID: request.ID, Status: "unknown", Code: "seal_unconfirmed"})
			}
		case "stop_session":
			var request StopRequest
			if json.Unmarshal(env.Payload, &request) != nil {
				continue
			}
			if !c.launchStopWorker(func(workerCtx context.Context) {
				_ = c.writeEnvelope(workerCtx, conn, "stop_session_result", c.executeStop(workerCtx, request))
			}) {
				_ = c.writeEnvelope(ctx, conn, "stop_session_result", CommandResult{ID: request.ID, Status: "unknown", Code: "delivery_unknown"})
			}
		case "terminal_cancel":
			var request struct {
				ID string `json:"request_id"`
			}
			if json.Unmarshal(env.Payload, &request) == nil {
				terminals.cancelStream(request.ID)
			}
		case "terminal_request":
			var request TerminalRequest
			if json.Unmarshal(env.Payload, &request) != nil {
				continue
			}
			result := TerminalResult{ID: request.ID, Code: "invalid_request"}
			if request.OrganizationID == c.organizationID && request.InstallationID == c.installationID {
				if request.Stream {
					terminals.startStream(ctx, request, func(result TerminalResult) error { return c.writeEnvelope(ctx, conn, "terminal_result", result) })
					continue
				}
				result = terminals.handle(request)
			}
			if err := c.writeEnvelope(ctx, conn, "terminal_result", result); err != nil {
				return
			}
		case "observe_session":
			var request ObservationRequest
			if json.Unmarshal(env.Payload, &request) != nil {
				continue
			}
			result := c.observe(request)
			if err := c.writeEnvelope(ctx, conn, "session_activity", result); err != nil {
				return
			}
		case "agent_control_interaction":
			var request agentReadRequest
			if json.Unmarshal(env.Payload, &request) == nil {
				c.scheduleAgentReply(commandCtx, c.agentPromptSlots, request, c.agentInteraction, func(ctx context.Context, reply agentReadResponse) error {
					return c.writeEnvelope(ctx, conn, "agent_control_interaction_result", reply)
				})
			}
		case "agent_control_prompt":
			var request agentReadRequest
			if json.Unmarshal(env.Payload, &request) == nil {
				c.scheduleAgentReply(commandCtx, c.agentPromptSlots, request, c.agentPrompt, func(ctx context.Context, reply agentReadResponse) error {
					return c.writeEnvelope(ctx, conn, "agent_control_prompt_result", reply)
				})
			}
		case "agent_control_read":
			var request agentReadRequest
			if json.Unmarshal(env.Payload, &request) != nil {
				continue
			}
			c.dispatchAgentRead(commandCtx, conn, request)
		case "diagnose_session":
			var request DiagnosticRequest
			if json.Unmarshal(env.Payload, &request) != nil {
				continue
			}
			if err := c.writeEnvelope(ctx, conn, "session_diagnostic", c.diagnose(request)); err != nil {
				return
			}
		case "command":
			var command Command
			if json.Unmarshal(env.Payload, &command) != nil {
				continue
			}
			if !commandWorker {
				// Prior connections may still be draining. Retry admission when
				// another command arrives after their worker slots free up.
				commandWorker = startCommandWorker()
			}
			if !commandWorker {
				// The same ID may already be executing on an older connection.
				_ = c.writeEnvelope(ctx, conn, "command_result", CommandResult{ID: command.ID, Status: "unknown", Code: "delivery_unknown"})
				continue
			}
			select {
			case commandQueue <- command:
			default:
				// Saturation cannot distinguish a new command from a duplicate
				// of one that already reached the worker or durable ledger.
				_ = c.writeEnvelope(ctx, conn, "command_result", CommandResult{ID: command.ID, Status: "unknown", Code: "delivery_unknown"})
			}
		case msgError:
			var p errorPayload
			_ = json.Unmarshal(env.Payload, &p)
			c.cfg.Logger.Warn("bridgecontrol: server error", "code", p.Code, "message", p.Message)
			if p.ReconcileRequired || p.Code == errCodeRevisionGap {
				c.scheduleReconcile()
			}
		case msgAck:
			var p ackPayload
			if json.Unmarshal(env.Payload, &p) == nil {
				c.retireSnapshot(p)
				c.retireFailedEvent(p)
			}
		default:
			// Bridge's milestone-1 protocol never pushes any other message
			// type; ignore unknown types rather than treating them as fatal,
			// in case a future protocol version adds informational messages.
		}
	}
}

// sendAuthoritativeSnapshot sends a fresh session_snapshot and then
// discards any queued notification that predates it (see
// drainStalePending). Used both right after the initial hello_ack and after
// a revision_gap reconcile — every case where the snapshot, not the queue,
// becomes the authoritative source of truth going forward.
func (c *Client) sendAuthoritativeSnapshot(ctx context.Context, conn *websocket.Conn) ([]SessionSnapshot, error) {
	// Captured before SnapshotFunc() runs (inside sendSnapshot), not after:
	// erring toward an earlier cutoff means a notification that actually
	// raced the read keeps rather than loses a real update. Supervisor.Start
	// is asynchronous, so this matters on the very first connection too, not
	// only on reconnects — a session can start while the initial dial and
	// handshake are still in flight.
	cutoff := time.Now()
	c.snapshotMu.Lock()
	overflow, err := c.sendSnapshotLocked(ctx, conn)
	if err != nil {
		c.snapshotMu.Unlock()
		return nil, err
	}
	c.drainStalePending(cutoff)
	c.snapshotMu.Unlock()
	return overflow, nil
}

// drainAllPending atomically removes and returns every currently pending
// notification. Called once per c.dirty wakeup so a single signal (dirty is
// buffered 1 and coalesces repeated Notify calls) always empties the whole
// map, not just one entry.
func (c *Client) drainAllPending() []queuedNotification {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) == 0 {
		return nil
	}
	out := make([]queuedNotification, 0, len(c.pending))
	for _, item := range c.pending {
		item.position = nil
		out = append(out, item)
	}
	c.pending = make(map[string]queuedNotification)
	c.pendingOrder.Init()
	return out
}

// drainStalePending removes pending notifications enqueued strictly before
// cutoff (the instant just before the snapshot's SnapshotFunc() read) and
// keeps the rest. Anything predating cutoff is necessarily already
// reflected (or superseded) by the snapshot's live Supervisor read;
// resending it afterward with a freshly assigned revision would let stale
// state overwrite what the snapshot just established. A discarded stopped
// notification's revision bookkeeping is forgotten here because stopped
// history is omitted from the snapshot. Failed notifications keep their
// revisions until Bridge acknowledges the snapshot carrying that status.
func (c *Client) drainStalePending(cutoff time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, item := range c.pending {
		if !item.enqueuedAt.Before(cutoff) {
			continue
		}
		if item.info.Status == StatusStopped {
			c.revisions.Forget(id)
			c.forgetInteraction(id)
		}
		c.pendingOrder.Remove(item.position)
		delete(c.pending, id)
	}
}

// flushPendingEvents makes a best-effort, time-bounded attempt to send any
// notifications still pending when a graceful shutdown begins, so a final
// session_stopped enqueued just before Close() isn't silently lost. Unlike
// drainStalePending, this path sends (rather than discards) the pending
// entries, because shutdown is the one case where the client is not about
// to reconcile with a fresh snapshot afterward.
//
// Deliberately uses a fresh background deadline rather than the caller's
// ctx: this is invoked from the very branches (closeCh/ctx.Done) where the
// caller's context may already be cancelled or expired, which would make
// every send fail immediately and defeat the flush entirely.
func (c *Client) flushPendingEvents(conn *websocket.Conn) {
	deadline := time.Now().Add(shutdownFlushBudget)
	c.snapshotMu.Lock()
	prepared := make([]preparedEvent, 0)
	for _, item := range c.drainAllPending() {
		prepared = append(prepared, c.prepareEventLocked(item.info))
	}
	c.snapshotMu.Unlock()
	for _, event := range prepared {
		if time.Now().After(deadline) {
			return
		}
		sendCtx, cancel := context.WithDeadline(context.Background(), deadline)
		err := c.sendPreparedEvent(sendCtx, conn, event)
		cancel()
		if err != nil {
			return // connection is going or gone; nothing more we can do
		}
	}
}

func (c *Client) writeEnvelope(ctx context.Context, conn *websocket.Conn, msgType string, payload any) error {
	return c.writeEnvelopeID(ctx, conn, msgType, payload, uuid.NewString())
}

func (c *Client) writeEnvelopeID(ctx context.Context, conn *websocket.Conn, msgType string, payload any, messageID string) error {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		raw = b
	}
	env := envelope{ProtocolVersion: ProtocolVersion, Type: msgType, MessageID: messageID, Payload: raw}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return conn.Write(wctx, websocket.MessageText, b)
}

func (c *Client) sendHello(ctx context.Context, conn *websocket.Conn) error {
	version := c.cfg.BridgectlVersion
	if version == "" {
		version = "dev"
	}
	if len(version) > maxBridgectlVersion {
		version = version[:maxBridgectlVersion]
	}
	caps, _ := json.Marshal(map[string]bool{"agent_control_interaction_v1": c.canInteract(), "agent_control_read_v1": c.cfg.AgentReadFunc != nil, "agent_control_write_v1": c.cfg.AgentPromptFunc != nil && c.cfg.CommandPath != "", "terminal_session": c.cfg.TerminalSupervisor != nil, "terminal_stream": c.cfg.TerminalSupervisor != nil, "observe_session": c.cfg.ObserveFunc != nil, "send_instruction": c.cfg.InstructionFunc != nil, "interrupt_turn": c.cfg.InterruptFunc != nil || c.cfg.InterruptWithReceiptFunc != nil, "diagnose_session": c.cfg.DiagnoseFunc != nil, "start_session": c.cfg.StartFunc != nil, "stop_session": c.canStop(), "lease_seal": c.canLeaseSeal(), "codex_turn_result": c.cfg.ObserveFunc != nil})
	return c.writeEnvelope(ctx, conn, msgHello, helloPayload{BridgectlVersion: version, Capabilities: caps})
}

func (c *Client) readHelloAck(ctx context.Context, conn *websocket.Conn) (*helloAckPayload, error) {
	rctx, cancel := context.WithTimeout(ctx, helloAckTimeout)
	defer cancel()
	_, data, err := conn.Read(rctx)
	if err != nil {
		return nil, fmt.Errorf("read hello_ack: %w", err)
	}
	var env envelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("malformed hello_ack: %w", err)
	}
	// Checked before even looking at Type, mirroring Bridge's own server:
	// a version mismatch means the rest of the envelope (including an
	// "error" type) can't be trusted to mean what protocol v1 says it does.
	if env.ProtocolVersion != ProtocolVersion {
		return nil, fmt.Errorf("unsupported protocol_version %d in server envelope (want %d)", env.ProtocolVersion, ProtocolVersion)
	}
	if env.Type == msgError {
		var p errorPayload
		_ = json.Unmarshal(env.Payload, &p)
		return nil, fmt.Errorf("bridge rejected hello: %s: %s", p.Code, p.Message)
	}
	if env.Type != msgHelloAck {
		return nil, fmt.Errorf("unexpected message %q before hello_ack", env.Type)
	}
	var ack helloAckPayload
	if err := json.Unmarshal(env.Payload, &ack); err != nil {
		return nil, fmt.Errorf("malformed hello_ack payload: %w", err)
	}
	if ack.ProtocolVersion != ProtocolVersion {
		return nil, fmt.Errorf("unsupported protocol_version %d in hello_ack payload (want %d)", ack.ProtocolVersion, ProtocolVersion)
	}
	return &ack, nil
}

// sendSnapshotLocked requires snapshotMu and returns rows that did not fit the
// wire snapshot. The caller sends those as lifecycle events after the snapshot
// so Bridge sees every live and known failed session even at the 500-row cap.
func (c *Client) sendSnapshotLocked(ctx context.Context, conn *websocket.Conn) ([]SessionSnapshot, error) {
	var snaps []SessionSnapshot
	if c.cfg.SnapshotFunc != nil {
		snaps = c.cfg.SnapshotFunc()
	}
	// A failed session with no persisted wire revision has never been
	// reported to Bridge. Keep failed history out of the bounded snapshot
	// once its terminal event was acknowledged and its revision forgotten.
	known := make([]SessionSnapshot, 0, len(snaps))
	for _, s := range snaps {
		if s.Status == StatusFailed && c.revisions.Current(s.SessionID) == 0 {
			continue
		}
		known = append(known, s)
	}
	snaps = known
	moreFailed := false
	truncated := false
	var overflow []SessionSnapshot
	if len(snaps) > maxSnapshotSessions {
		truncated = true
		overflow = append(overflow, snaps[maxSnapshotSessions:]...)
		for _, s := range overflow {
			moreFailed = moreFailed || s.Status == StatusFailed
		}
		snaps = snaps[:maxSnapshotSessions]
	}
	sessions := make([]sessionPayload, 0, len(snaps))
	failedRevisions := make(map[string]int64)
	now := time.Now().UTC()
	for _, s := range snaps {
		rev := c.revisions.Current(s.SessionID)
		if rev <= 0 {
			rev = c.revisions.Next(s.SessionID)
		}
		occurred := s.CreatedAt.UTC()
		if occurred.IsZero() {
			occurred = now
		}
		sessions = append(sessions, sessionPayload{
			SessionID:    s.SessionID,
			Provider:     s.Provider,
			ProjectID:    s.ProjectID,
			Status:       s.Status,
			ActiveTurnID: s.ActiveTurnID,
			Revision:     rev,
			OccurredAt:   occurred,
			Interaction:  c.toInteractionPayload(s.SessionID, s.Interaction, true),
		})
		if s.Status == StatusFailed {
			failedRevisions[s.SessionID] = rev
		}
	}
	messageID := uuid.NewString()
	c.deferredFailed = moreFailed
	if len(failedRevisions) > 0 || moreFailed {
		// A newer authoritative snapshot supersedes any earlier unacked one.
		c.snapshotPending = map[string]snapshotRetirement{
			messageID: {failedRevisions: failedRevisions, moreFailed: moreFailed},
		}
	} else {
		c.snapshotPending = nil
	}
	if truncated {
		c.cfg.Logger.Warn("bridgecontrol: session count exceeds snapshot limit, sending overflow events", "limit", maxSnapshotSessions, "overflow", len(overflow))
	}
	if err := c.writeEnvelopeID(ctx, conn, msgSessionSnapshot, sessionSnapshotPayload{Sessions: sessions}, messageID); err != nil {
		delete(c.snapshotPending, messageID)
		return nil, err
	}
	return overflow, nil
}

func (c *Client) retireSnapshot(ack ackPayload) {
	if ack.Result != "applied" && ack.Result != "duplicate" {
		return
	}
	c.snapshotMu.Lock()
	retire, ok := c.snapshotPending[ack.MessageID]
	delete(c.snapshotPending, ack.MessageID)
	if !ok {
		c.snapshotMu.Unlock()
		return
	}
	retired := 0
	for id, rev := range retire.failedRevisions {
		for messageID, pending := range c.failedEventPending {
			if pending.sessionID == id && pending.revision <= rev {
				delete(c.failedEventPending, messageID)
			}
		}
		// A notification queued after SnapshotFunc's read may describe a newer
		// state even when its wire revision has not yet been allocated. Keep
		// the counter until the serve goroutine sends that notification.
		c.mu.Lock()
		_, queued := c.pending[id]
		c.mu.Unlock()
		if !queued && c.revisions.ForgetIfCurrent(id, rev) {
			c.forgetInteraction(id)
			retired++
		}
	}
	c.snapshotMu.Unlock()
	if retire.moreFailed && retired > 0 {
		c.scheduleReconcile()
	}
}

func (c *Client) retireFailedEvent(ack ackPayload) {
	if ack.Result != "applied" && ack.Result != "duplicate" {
		return
	}
	c.snapshotMu.Lock()
	retire, ok := c.failedEventPending[ack.MessageID]
	if !ok {
		c.snapshotMu.Unlock()
		return
	}
	delete(c.failedEventPending, ack.MessageID)
	retired := c.revisions.ForgetIfCurrent(retire.sessionID, retire.revision)
	if retired {
		c.forgetInteraction(retire.sessionID)
	}
	deferred := c.deferredFailed
	c.snapshotMu.Unlock()
	if retired && deferred {
		c.scheduleReconcile()
	}
}

// toInteractionPayload converts current into the wire payload, or returns
// nil when there is nothing new to report.
//
// A session_snapshot is always a full authoritative reconciliation (force
// is true): it always includes the session's current interaction state,
// using its already-allocated wire revision if this session has reported
// one before, or allocating one now for a session interaction state is
// being described for the first time (mirroring how the lifecycle revision
// just above handles the same "already known" vs "first snapshot" split).
//
// An incremental session_started/updated/stopped event (force is false)
// only includes interaction when it actually changed since the last time
// this Client sent one for sessionID (tracked by Supervisor's local
// bridge.Interaction.Revision, not the wire revision): resending an
// unchanged value on every lifecycle event would be wasted traffic and
// would burn a wire revision for no reason.
func (c *Client) toInteractionPayload(sessionID string, current bridge.Interaction, force bool) *interactionPayload {
	c.interactionMu.Lock()
	last, seen := c.lastSentLocalRev[sessionID]
	localRev := int64(current.Revision)
	changed := !seen || last != localRev
	if !force && !changed {
		c.interactionMu.Unlock()
		return nil
	}
	c.lastSentLocalRev[sessionID] = localRev
	c.interactionMu.Unlock()

	wireRev := c.interactions.Current(sessionID)
	if wireRev <= 0 {
		wireRev = c.interactions.Next(sessionID)
	} else if changed {
		wireRev = c.interactions.Next(sessionID)
	}

	var pending *pendingRequestPayload
	if p := current.Pending; p != nil {
		pending = &pendingRequestPayload{ID: p.ID, Type: string(p.Type), Summary: p.Summary}
	}
	updatedAt, lastActivityAt := current.UpdatedAt.UTC(), current.LastActivityAt.UTC()
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}
	if lastActivityAt.IsZero() {
		lastActivityAt = updatedAt
	}
	return &interactionPayload{
		State:          string(current.EffectiveState()),
		Revision:       wireRev,
		UpdatedAt:      updatedAt,
		LastActivityAt: lastActivityAt,
		Pending:        pending,
		Source:         current.Evidence.Source,
		Capability: interactionCapabilityPayload{
			RemoteResponseSupported:     current.Evidence.Capability.RemoteResponseSupported,
			StructuredApprovalSupported: current.Evidence.Capability.StructuredApprovalSupported,
			InteractionStateSupported:   current.Evidence.Capability.InteractionStateSupported,
			ApprovalStateSupported:      current.Evidence.Capability.ApprovalStateSupported,
			PendingSummarySupported:     current.Evidence.Capability.PendingSummarySupported,
		},
	}
}

// forgetInteraction drops interaction wire-revision bookkeeping for a
// session that has reached a terminal state, mirroring revisions.Forget.
func (c *Client) forgetInteraction(sessionID string) {
	c.interactions.Forget(sessionID)
	c.interactionMu.Lock()
	delete(c.lastSentLocalRev, sessionID)
	c.interactionMu.Unlock()
}

func (c *Client) sendHeartbeat(ctx context.Context, conn *websocket.Conn) error {
	if err := c.writeEnvelope(ctx, conn, msgHeartbeat, nil); err != nil {
		return err
	}
	// The status file is otherwise written only on state *change*, so a
	// healthy long-lived connection would leave a "connected" entry
	// untouched for as long as it stays up. Refreshing it here is what
	// makes doctor's staleness check (bridgecontrol.StatusStaleAfter)
	// meaningful: an old timestamp can then only mean heartbeats have
	// actually stopped (daemon killed, powered off, or otherwise wedged),
	// not "still connected, just hasn't needed to write again."
	c.setStatus(StateConnected, "")
	return nil
}

// sendEvent publishes one incremental lifecycle change. It classifies the
// message type from local bookkeeping (has bridgectl ever told Bridge about
// this session id before, and is the new status terminal), not from the
// Supervisor call site, since a dropped-and-later-resent notification must
// still map to a coherent session_started/updated/stopped sequence.
func (c *Client) sendEvent(ctx context.Context, conn *websocket.Conn, info SessionSnapshot) error {
	c.snapshotMu.Lock()
	event := c.prepareEventLocked(info)
	c.snapshotMu.Unlock()
	return c.sendPreparedEvent(ctx, conn, event)
}

// prepareEventLocked requires snapshotMu so acknowledgement retirement cannot
// reset a counter between draining a queued notification and allocating its
// revision. Network writes occur after releasing the lock so ACK reads run.
func (c *Client) prepareEventLocked(info SessionSnapshot) preparedEvent {
	existed := c.revisions.Current(info.SessionID) > 0
	rev := c.revisions.Next(info.SessionID)
	msgType := msgSessionUpdated
	switch {
	case !existed:
		msgType = msgSessionStarted
	case info.Status == StatusStopped || info.Status == StatusFailed:
		msgType = msgSessionStopped
	}
	payload := sessionPayload{
		SessionID:    info.SessionID,
		Provider:     info.Provider,
		ProjectID:    info.ProjectID,
		Status:       info.Status,
		ActiveTurnID: info.ActiveTurnID,
		Revision:     rev,
		OccurredAt:   time.Now().UTC(),
		Interaction:  c.toInteractionPayload(info.SessionID, info.Interaction, false),
	}
	messageID := uuid.NewString()
	if info.Status == StatusFailed {
		if c.failedEventPending == nil {
			c.failedEventPending = make(map[string]failedEventRetirement)
		}
		c.failedEventPending[messageID] = failedEventRetirement{sessionID: info.SessionID, revision: rev}
	}
	return preparedEvent{msgType: msgType, messageID: messageID, payload: payload}
}

func (c *Client) sendPreparedEvent(ctx context.Context, conn *websocket.Conn, event preparedEvent) error {
	if err := c.writeEnvelopeID(ctx, conn, event.msgType, event.payload, event.messageID); err != nil {
		c.snapshotMu.Lock()
		delete(c.failedEventPending, event.messageID)
		c.snapshotMu.Unlock()
		return err
	}
	c.snapshotMu.Lock()
	if event.payload.Status == StatusStopped {
		if c.revisions.ForgetIfCurrent(event.payload.SessionID, event.payload.Revision) {
			c.forgetInteraction(event.payload.SessionID)
		}
	}
	deferred := c.deferredFailed
	c.snapshotMu.Unlock()
	if deferred && (event.payload.Status == StatusStopped || event.payload.Status == StatusFailed) {
		c.scheduleReconcile()
	}
	return nil
}
