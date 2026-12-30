package bridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/creack/pty"
	"github.com/orchael/bridgectl/internal/telemetry"
)

// ansiEscape matches ANSI/VT100 escape sequences (CSI sequences and 2-char
// escape sequences) so they can be stripped from PTY output when needed.
var ansiEscape = regexp.MustCompile(`\x1b(?:\[[0-9;?=<>]*[a-zA-Z~]|[@-Z\x5c-_])`)

// AttachRole controls whether the attaching client can send input (Writer) or
// is read-only (Observer).
type AttachRole int

const (
	// AttachRoleWriter requests the active-writer slot. Fails with
	// ErrWriterConflict when another client already holds the slot.
	AttachRoleWriter AttachRole = iota
	// AttachRoleObserver attaches read-only; WriteInput / Resize are rejected.
	AttachRoleObserver
)

// AttachState is returned by Supervisor.Attach and holds the replay buffer,
// live output channel, and session metadata for the attaching client.
type AttachState struct {
	ClientID  string
	Role      AttachRole
	Replay    []OutputChunk
	Live      <-chan OutputChunk
	ReplayGap bool
	OldestSeq uint64
	LastSeq   uint64
	// Checkpoint redraws the current screen as of LastSeq (see
	// liveScreen.checkpoint). Nil when the screen is unavailable. Transports
	// use it instead of a retained suffix when they cannot replay from the
	// start of the session.
	Checkpoint   []byte
	ExitRecorded bool
	ExitCode     int
	Cols         uint32
	Rows         uint32
}

// observerEntry holds the live channel for a single attached client.
type observerEntry struct {
	ch   chan OutputChunk
	role AttachRole
}

// SupervisorOption configures optional Supervisor behaviour.
type SupervisorOption func(*Supervisor)

type TelemetryObserver interface {
	SessionStarted(telemetry.Session)
	ObserveProviderChunk(telemetry.Session, telemetry.StreamType, []byte)
	ObserveInputChunk(telemetry.Session, []byte)
	SessionEnded(telemetry.Session)
	Close(context.Context) error
}

func WithTelemetry(observer TelemetryObserver) SupervisorOption {
	return func(s *Supervisor) { s.telemetry = observer }
}

// WithStore attaches a SessionStore so that session metadata is persisted on
// every terminal state transition and reloaded at startup via LoadHistory.
func WithStore(store SessionStore) SupervisorOption {
	return func(s *Supervisor) {
		s.store = store
	}
}

func WithRepoSetupRunner(runner RepoSetupRunner) SupervisorOption {
	return func(s *Supervisor) {
		s.repoSetup = runner
	}
}

// WithStartGate rejects a session launch while a local maintenance operation
// holds its lease. It is checked under the same lock that records pending
// launches, so session listing cannot miss a launch racing with the gate.
func WithStartGate(gate func() error) SupervisorOption {
	return func(s *Supervisor) { s.startGate = gate }
}

// Supervisor manages the lifecycle of PTY-backed provider sessions.
type Supervisor struct {
	registry        *Registry
	policy          Policy
	bufSize         int
	idleTimeout     time.Duration
	cleanupInterval time.Duration

	mu                 sync.RWMutex
	sessions           map[string]*managedSession
	starting           map[string]SessionInfo
	done               chan struct{}
	closeOnce          sync.Once
	telemetryCloseOnce sync.Once
	shuttingDown       bool
	reuseMu            sync.Mutex
	reuseLocks         map[string]*reuseLock

	store     SessionStore
	repoSetup RepoSetupRunner
	startGate func() error
	histMu    sync.RWMutex
	history   map[string]SessionInfo
	telemetry TelemetryObserver

	controlCloseOnce sync.Once
	control          ControlObserver
}

type reuseLock struct {
	sem  chan struct{}
	refs int
}

func (s *Supervisor) acquireReuse(ctx context.Context, key string) (func(), error) {
	s.reuseMu.Lock()
	lock := s.reuseLocks[key]
	if lock == nil {
		lock = &reuseLock{sem: make(chan struct{}, 1)}
		s.reuseLocks[key] = lock
	}
	lock.refs++
	s.reuseMu.Unlock()
	releaseRef := func() {
		s.reuseMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(s.reuseLocks, key)
		}
		s.reuseMu.Unlock()
	}
	select {
	case lock.sem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-lock.sem
			releaseRef()
			return nil, err
		}
		return func() { <-lock.sem; releaseRef() }, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

type managedSession struct {
	mu           sync.Mutex
	inputMu      sync.Mutex // serializes local and remote PTY writes
	persistMu    sync.Mutex // orders initial and terminal store writes without blocking session state
	telemetryMu  sync.Mutex
	info         SessionInfo
	startConfig  SessionConfig // the SessionConfig Start was called with, for InteractionWatcher
	provider     Provider
	cmd          *exec.Cmd
	ptmx         *os.File       // non-nil for PTY-backed sessions
	stdin        io.WriteCloser // non-nil for stream-JSON sessions
	streamJSON   bool           // true when provider uses stream-JSON mode
	buf          *ByteBuffer
	cancel       context.CancelFunc
	stopGrace    time.Duration
	lastActivity time.Time
	// Provider event sinks can run while a control operation holds ms.mu.
	// Record activity without taking that mutex to avoid callback deadlock.
	lastAgentEvent *atomic.Int64
	forceStop      bool
	recovered      bool
	readerDone     chan struct{}
	terminalWrites int // protected by mu; shutdown waits for terminal writes

	stripANSI bool // strip ANSI escape codes from PTY output before forwarding

	// Multi-observer state. All fields below are protected by ms.mu.
	//
	// observers holds all currently attached clients keyed by clientID.
	// The writer (if any) is always in observers too — activeWriter names it.
	observers  map[string]*observerEntry
	liveClosed bool // set by closeLive; new observers receive a pre-closed channel

	// screen tracks the current PTY screen for gap checkpoints. Nil for
	// stream-JSON, recovered and history sessions. Protected by ms.mu.
	screen                 *liveScreen
	terminalTurn           *terminalTurnCorrelation
	interruptedTitle       *interruptedTitleRecovery // private proof for a cancelled title
	interruptedDraftDigest string                    // exact remote prompt restored by provider after interruption
	terminalInputDirty     bool                      // local input may have left an unsubmitted draft
}

func NewSupervisor(registry *Registry, policy Policy, outputBufSize int, idleTimeout time.Duration, opts ...SupervisorOption) *Supervisor {
	if outputBufSize <= 0 {
		outputBufSize = 8 << 20
	}
	s := &Supervisor{
		registry:        registry,
		policy:          policy,
		bufSize:         outputBufSize,
		idleTimeout:     idleTimeout,
		cleanupInterval: 30 * time.Second,
		sessions:        make(map[string]*managedSession),
		starting:        make(map[string]SessionInfo),
		done:            make(chan struct{}),
		history:         make(map[string]SessionInfo),
		reuseLocks:      make(map[string]*reuseLock),
	}
	for _, opt := range opts {
		opt(s)
	}
	go s.cleanupLoop()
	return s
}

// StartOrReuse serializes matching launches on this daemon. A reused session
// keeps its original environment; callers never rerun setup on resume.

func (s *Supervisor) StartOrReuse(ctx context.Context, cfg SessionConfig) (*SessionInfo, bool, error) {
	if cfg.SessionID == "" || cfg.ProjectID == "" || cfg.RepoPath == "" {
		return nil, false, fmt.Errorf("%w: session_id, project_id and repo_path are required", ErrInvalidArgument)
	}
	cfg.RepoPath = canonicalSessionDirectory(cfg.RepoPath)
	cfg.launchFingerprint = launchFingerprint(cfg)
	if err := s.SnapshotSetup(&cfg); err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrRepoSetupFailed, err)
	}
	key := cfg.ProjectID + "\x00" + cfg.ProjectAlias + "\x00" + cfg.Options["provider"] + "\x00" + cfg.RepoPath
	if s.repoSetup != nil {
		var err error
		cfg.SetupFingerprint, err = s.setupFingerprint(cfg)
		if err != nil {
			return nil, false, fmt.Errorf("%w: %v", ErrRepoSetupFailed, err)
		}
	}
	release, err := s.acquireReuse(ctx, key)
	if err != nil {
		return nil, false, err
	}
	defer release()
	if err := checkBridgeReady(cfg); err != nil {
		return nil, false, err
	}
	existing, err := s.findReusable(cfg)
	if err != nil {
		return nil, false, err
	}
	if existing != nil {
		return existing, true, nil
	}
	info, err := s.Start(ctx, cfg)
	return info, false, err
}

func (s *Supervisor) findReusable(cfg SessionConfig) (*SessionInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var newest *SessionInfo
	var selected *managedSession
	for _, ms := range s.sessions {
		info := ms.snapshotInfo()
		if ms.recovered || info.Recovered || info.ExitRecorded || info.RepoPath == "" {
			continue
		}
		if info.ProjectID != cfg.ProjectID || ms.startConfig.ProjectAlias != cfg.ProjectAlias || info.Provider != cfg.Options["provider"] || canonicalSessionDirectory(info.RepoPath) != cfg.RepoPath {
			continue
		}
		if info.State == SessionStateStarting || info.State == SessionStateRunning || info.State == SessionStateAttached {
			if newest == nil || info.CreatedAt.After(newest.CreatedAt) || info.CreatedAt.Equal(newest.CreatedAt) && info.SessionID > newest.SessionID {
				candidate := info
				newest, selected = &candidate, ms
			}
		}
	}
	if newest == nil {
		return nil, nil
	}
	if selected.startConfig.SetupFingerprint != cfg.SetupFingerprint {
		return nil, fmt.Errorf("%w: setup configuration changed since this session started; stop it before starting with the new environment; agent not started", ErrRepoSetupFailed)
	}
	if selected.startConfig.launchFingerprint != cfg.launchFingerprint {
		return nil, fmt.Errorf("%w: launch options or caller environment changed since this session started; stop it before starting with the new environment; agent not started", ErrRepoSetupFailed)
	}
	return newest, nil
}

func launchFingerprint(cfg SessionConfig) string {
	options := make(map[string]string, len(cfg.Options))
	for key, value := range cfg.Options {
		if key != "provider" {
			options[key] = value
		}
	}
	data, _ := json.Marshal(struct {
		Options     map[string]string
		Env         []string
		SkipSecrets bool
	}{options, cfg.Env, cfg.SkipSecrets})
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// LoadHistory reads all persisted sessions from the store and places them in
// the in-memory history map so they are visible via Get and List. Sessions
// that were not in a terminal state (i.e. the daemon crashed mid-flight) are
// marked as SessionStateFailed with an "orphaned by daemon restart" message
// and their updated state is written back to the store.
//
// Call LoadHistory once, before serving requests.
func (s *Supervisor) LoadHistory() error {
	if s.store == nil {
		return nil
	}
	infos, err := s.store.LoadAll()
	if err != nil {
		return err
	}
	s.histMu.Lock()
	defer s.histMu.Unlock()
	for _, info := range infos {
		if info.State != SessionStateStopped && info.State != SessionStateFailed {
			if s.recoverProcess(&info) {
				continue
			}
			info.State = SessionStateFailed
			if info.Error == "" {
				info.Error = "orphaned by daemon restart"
			}
			if info.StoppedAt.IsZero() {
				info.StoppedAt = nowUTC()
			}
			// Best-effort: ignore write errors during startup.
			if saveErr := s.store.Save(info); saveErr != nil {
				slog.Warn("session store: failed to update orphaned session", "session_id", info.SessionID, "error", saveErr)
			}
		}
		s.history[info.SessionID] = info
	}
	return nil
}

func (s *Supervisor) recoverProcess(info *SessionInfo) bool {
	if info.ProcessID <= 0 || !processAlive(info.ProcessID) {
		return false
	}

	ms := &managedSession{
		info: SessionInfo{
			SessionID:    info.SessionID,
			ProjectID:    info.ProjectID,
			Provider:     info.Provider,
			State:        SessionStateRunning,
			ProcessID:    info.ProcessID,
			CreatedAt:    info.CreatedAt,
			Error:        "recovered after daemon restart; live attach/input unavailable",
			Recovered:    true,
			ExitRecorded: info.ExitRecorded,
			ExitCode:     info.ExitCode,
			Cols:         info.Cols,
			Rows:         info.Rows,
		},
		buf:          NewByteBuffer(s.bufSize),
		stopGrace:    500 * time.Millisecond,
		lastActivity: time.Now(),
		recovered:    true,
	}

	if chunks, err := s.store.LoadChunks(info.SessionID); err == nil {
		for _, chunk := range chunks {
			ms.buf.AppendChunk(chunk)
		}
	} else {
		slog.Warn("session store: failed to load chunks for recovered session", "session_id", info.SessionID, "error", err)
	}
	ms.info.OldestSeq = ms.buf.OldestSeq()
	ms.info.LastSeq = ms.buf.LastSeq()

	s.mu.Lock()
	s.sessions[info.SessionID] = ms
	s.mu.Unlock()
	s.persistSession(ms.snapshotInfo())
	go s.monitorRecoveredProcess(ms)
	return true
}

func (s *Supervisor) monitorRecoveredProcess(ms *managedSession) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			ms.mu.Lock()
			pid := ms.info.ProcessID
			state := ms.info.State
			ms.mu.Unlock()
			if state == SessionStateStopped || state == SessionStateFailed {
				return
			}
			if processAlive(pid) {
				continue
			}
			ms.mu.Lock()
			if ms.info.State != SessionStateStopped && ms.info.State != SessionStateFailed {
				ms.info.State = SessionStateStopped
				ms.info.StoppedAt = nowUTC()
				ms.info.ProcessID = 0
			}
			ms.terminalWrites++
			info := ms.info
			ms.mu.Unlock()
			s.notifyControl(info)
			s.persistTerminal(ms, info)
			return
		}
	}
}

// persistSession writes info to the store if one is configured. Errors are
// logged at warn level and do not propagate — persistence is best-effort.
func (s *Supervisor) persistSession(info SessionInfo) {
	if s.store == nil {
		return
	}
	if err := s.store.Save(info); err != nil {
		slog.Warn("session store: failed to persist session", "session_id", info.SessionID, "error", err)
	}
}

// persistTerminal marks completion separately from the in-memory state so
// shutdown can wait with its context while a terminal store write is in flight.
func (s *Supervisor) persistTerminal(ms *managedSession, info SessionInfo) {
	ms.persistMu.Lock()
	s.persistSession(info)
	ms.persistMu.Unlock()
	ms.mu.Lock()
	ms.terminalWrites--
	ms.mu.Unlock()
}

// persistChunk writes a single PTY output chunk to the store. Errors are
// logged at warn level and do not propagate — persistence is best-effort.
func (s *Supervisor) persistChunk(sessionID string, chunk OutputChunk) {
	if s.store == nil {
		return
	}
	if err := s.store.SaveChunk(sessionID, chunk); err != nil {
		slog.Warn("session store: failed to persist chunk", "session_id", sessionID, "seq", chunk.Seq, "error", err)
	}
}

// attachHistory serves a read-only replay for a session that exists only in
// the persisted history (i.e. from a previous daemon lifetime). Returns
// ErrSessionNotFound if the session is not in history or has no store.
func (s *Supervisor) attachHistory(sessionID, clientID string, afterSeq uint64) (*AttachState, error) {
	if s.store == nil {
		return nil, ErrSessionNotFound
	}
	s.histMu.RLock()
	info, ok := s.history[sessionID]
	s.histMu.RUnlock()
	if !ok {
		return nil, ErrSessionNotFound
	}
	chunks, err := s.store.LoadChunks(sessionID)
	if err != nil {
		return nil, fmt.Errorf("load chunks for %q: %w", sessionID, err)
	}
	var replay []OutputChunk
	for _, c := range chunks {
		if c.Seq > afterSeq {
			replay = append(replay, c)
		}
	}
	var oldest, last uint64
	if len(chunks) > 0 {
		oldest = chunks[0].Seq
		last = chunks[len(chunks)-1].Seq
	}
	// A closed channel signals EOF immediately to the server's streaming loop.
	closed := make(chan OutputChunk)
	close(closed)
	return &AttachState{
		ClientID:     clientID,
		Replay:       replay,
		Live:         closed,
		ReplayGap:    oldest > 0 && afterSeq > 0 && afterSeq < oldest-1,
		OldestSeq:    oldest,
		LastSeq:      last,
		ExitRecorded: info.ExitRecorded,
		ExitCode:     info.ExitCode,
		Cols:         info.Cols,
		Rows:         info.Rows,
	}, nil
}

func (s *Supervisor) cleanupLoop() {
	ticker := time.NewTicker(s.cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			s.reapIdleSessions()
		}
	}
}

// reapIdleSessions stops sessions that have had no attached client and no
// activity for longer than idleTimeout. Sessions with a writer attached
// transition to SessionStateAttached and are skipped by the state check
// below, but a read-only AttachRoleObserver client leaves the state at
// SessionStateRunning, so the observers check is required too — otherwise a
// session someone is actively watching (just not driving) could be killed
// out from under them. This only cleans up orphaned sessions left running in
// the background (e.g. from repeated `session start` retries).
func (s *Supervisor) reapIdleSessions() {
	if s.idleTimeout <= 0 {
		return
	}
	var idle []string
	s.mu.RLock()
	for id, ms := range s.sessions {
		ms.mu.Lock()
		agentBusy := ms.info.ActiveTurnID != "" || ms.info.Interaction.State == InteractionWorking ||
			ms.info.Interaction.State == InteractionWaitingForInput || ms.info.Interaction.State == InteractionWaitingForApproval
		lastActivity := ms.lastActivity
		if ms.lastAgentEvent != nil {
			if eventTime := ms.lastAgentEvent.Load(); eventTime > lastActivity.UnixNano() {
				lastActivity = time.Unix(0, eventTime)
			}
		}
		if ms.info.State == SessionStateRunning && (ms.recovered || ms.cmd != nil && ms.cmd.Process != nil) && len(ms.observers) == 0 && !agentBusy && time.Since(lastActivity) > s.idleTimeout {
			idle = append(idle, id)
		}
		ms.mu.Unlock()
	}
	s.mu.RUnlock()
	for _, id := range idle {
		slog.Info("reaping idle session", "session_id", id, "idle_timeout", s.idleTimeout)
		_ = s.Stop(id, false)
	}
}

// resolveProvider tries the primary provider ID, then each fallback in order,
// returning the first one that is registered and passes its Health check. If
// no candidate succeeds, the last error is returned.
func (s *Supervisor) resolveProvider(ctx context.Context, primary string, fallbacks []string, env []string, mode string) (Provider, error) {
	candidates := make([]string, 0, 1+len(fallbacks))
	candidates = append(candidates, primary)
	candidates = append(candidates, fallbacks...)
	var lastErr error
	for _, id := range candidates {
		p, err := s.registry.Get(id)
		if err != nil {
			lastErr = err
			continue
		}
		var healthErr error
		if mode == "structured" {
			selector, ok := p.(interface{ SupportsExecutionMode(string) bool })
			if !ok || !selector.SupportsExecutionMode(mode) {
				lastErr = fmt.Errorf("%w: provider %s has no structured execution mode", ErrRemoteResponseUnsupported, id)
				continue
			}
		}
		if hp, ok := p.(interface {
			HealthForMode(context.Context, string, []string) error
		}); ok {
			healthErr = hp.HealthForMode(ctx, mode, env)
		} else if hp, ok := p.(EnvHealthProvider); ok && env != nil {
			healthErr = hp.HealthWithEnv(ctx, env)
		} else {
			healthErr = p.Health(ctx)
		}
		if healthErr != nil {
			lastErr = fmt.Errorf("%w: %v", ErrProviderUnavailable, healthErr)
			slog.Warn("provider unavailable, trying fallback", "provider", id, "error", healthErr)
			continue
		}
		if id != primary {
			slog.Info("using fallback provider", "requested", primary, "selected", id)
		}
		return p, nil
	}
	return nil, lastErr
}

func trimSetupError(err error) string {
	msg := err.Error()
	return strings.TrimPrefix(msg, ErrRepoSetupFailed.Error()+": ")
}

func checkBridgeReady(cfg SessionConfig) error {
	if cfg.CheckBridgeReady == nil {
		return nil
	}
	if err := cfg.CheckBridgeReady(); err != nil {
		return fmt.Errorf("%w: %v; agent not started", ErrBridgeUnavailable, err)
	}
	return nil
}

func (s *Supervisor) Start(ctx context.Context, cfg SessionConfig) (*SessionInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cfg.SessionID == "" {
		return nil, fmt.Errorf("%w: session_id is required", ErrInvalidArgument)
	}
	if cfg.ProjectID == "" {
		return nil, fmt.Errorf("%w: project_id is required", ErrInvalidArgument)
	}
	if cfg.RepoPath == "" {
		return nil, fmt.Errorf("%w: repo_path is required", ErrInvalidArgument)
	}
	cfg.RepoPath = canonicalSessionDirectory(cfg.RepoPath)
	cfg.launchFingerprint = launchFingerprint(cfg)
	if err := s.SnapshotSetup(&cfg); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRepoSetupFailed, err)
	}
	if err := s.policy.ValidateRepoPath(cfg.RepoPath); err != nil {
		return nil, err
	}
	if cfg.SetupFingerprint == "" && s.repoSetup != nil {
		var err error
		cfg.SetupFingerprint, err = s.setupFingerprint(cfg)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrRepoSetupFailed, err)
		}
	}

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		return nil, ErrSupervisorShuttingDown
	}
	if s.startGate != nil {
		if err := s.startGate(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	if _, exists := s.sessions[cfg.SessionID]; exists {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %q", ErrSessionAlreadyExists, cfg.SessionID)
	}
	if _, exists := s.starting[cfg.SessionID]; exists {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %q", ErrSessionAlreadyExists, cfg.SessionID)
	}
	projectCount := 0
	globalCount := 0
	for _, ms := range s.sessions {
		ms.mu.Lock()
		state, projectID := ms.info.State, ms.info.ProjectID
		ms.mu.Unlock()
		if state == SessionStateRunning || state == SessionStateStarting || state == SessionStateAttached {
			globalCount++
			if projectID == cfg.ProjectID {
				projectCount++
			}
		}
	}
	for id, pending := range s.starting {
		if _, exists := s.sessions[id]; exists {
			continue
		}
		globalCount++
		if pending.ProjectID == cfg.ProjectID {
			projectCount++
		}
	}
	if err := s.policy.CheckSessionLimits(projectCount, globalCount); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.starting[cfg.SessionID] = SessionInfo{
		SessionID: cfg.SessionID,
		ProjectID: cfg.ProjectID,
		Provider:  cfg.Options["provider"],
		RepoPath:  cfg.RepoPath,
		State:     SessionStateStarting,
		CreatedAt: time.Now(),
	}
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.starting, cfg.SessionID); s.mu.Unlock() }()

	var secretWrapper []string
	var err error
	if cfg.SkipSecrets {
		secretWrapper = nil
	} else if cfg.SetupSnapshot != nil {
		secretWrapper = cfg.SetupSnapshot.SecretWrapper()
	} else if source, ok := s.repoSetup.(RepoProjectSetup); ok {
		secretWrapper, err = source.SecretWrapperProject(cfg.RepoPath, cfg.ProjectID, cfg.ProjectAlias)
	} else if source, ok := s.repoSetup.(RepoSecretWrapper); ok {
		secretWrapper, err = source.SecretWrapper(cfg.RepoPath)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: secret configuration: %v; agent not started", ErrRepoSetupFailed, err)
	}
	if len(secretWrapper) > 0 {
		secretWrapper, err = ResolveSecretWrapper(secretWrapper, os.Environ(), cfg.RepoPath)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: env-secrets is unavailable on the execution host PATH; install it with `npm install -g env-secrets` (https://github.com/markcallen/env-secrets), then retry; agent not started: %v", ErrRepoSetupFailed, SecretLoadFailureMarker, err)
		}
	}

	if s.repoSetup != nil {
		var env []string
		var err error
		if cfg.SetupSnapshot != nil {
			env, err = cfg.SetupSnapshot.Prepare(ctx, cfg.Env)
		} else if selected, ok := s.repoSetup.(RepoProjectSetup); ok {
			env, err = selected.PrepareProject(ctx, cfg.RepoPath, cfg.ProjectID, cfg.ProjectAlias, cfg.Env)
		} else {
			env, err = s.repoSetup.Prepare(ctx, cfg.RepoPath, cfg.Env)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %s", ErrRepoSetupFailed, trimSetupError(err))
		}
		cfg.Env = env
	}

	if len(secretWrapper) > 0 {
		if err := verifySecretWrapper(ctx, secretWrapper, cfg.RepoPath, SecretProcessEnv(cfg.Env, os.Environ(), cfg.RepoPath)); err != nil {
			return nil, fmt.Errorf("%w: %s: env-secrets could not retrieve the configured AWS secret; check its name, region, profile, and execution-host AWS permissions. Fix the configuration or accept a one-launch retry without configured secrets; agent not started (%v)", ErrRepoSetupFailed, SecretLoadFailureMarker, err)
		}
		cfg.SecretWrapped = true
		cfg.SecretWrapper = secretWrapper
	}

	var provider Provider
	if cfg.SecretWrapped {
		// Credential health checks cannot see values that env-secrets will
		// inject into the child. Do not select a fallback provider here.
		provider, err = s.registry.Get(cfg.Options["provider"])
	} else {
		provider, err = s.resolveProvider(ctx, cfg.Options["provider"], cfg.Fallbacks, cfg.Env, cfg.Options["execution_mode"])
	}
	if err != nil {
		return nil, err
	}
	if cfg.Options["execution_mode"] == "structured" {
		selector, ok := provider.(interface{ SupportsExecutionMode(string) bool })
		if !ok || !selector.SupportsExecutionMode("structured") {
			return nil, fmt.Errorf("%w: provider %s has no structured execution mode", ErrRemoteResponseUnsupported, provider.ID())
		}
	} else if cfg.Options["execution_mode"] != "" && cfg.Options["execution_mode"] != "interactive" {
		return nil, ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if cfg.InitialCols == 0 {
		cfg.InitialCols = 120
	}
	if cfg.InitialRows == 0 {
		cfg.InitialRows = 40
	}

	if err := checkBridgeReady(cfg); err != nil {
		return nil, err
	}
	sessionCtx, cancel := context.WithCancel(context.Background())
	cmd, err := provider.BuildCommand(sessionCtx, cfg)
	if err != nil {
		cancel()
		return nil, err
	}
	agentActivity := new(atomic.Int64)
	s.bindAgentEventSink(provider, cfg.SessionID, agentActivity)
	if len(secretWrapper) > 0 {
		if err := validateProviderExecutable(cmd.Path); err != nil {
			cancel()
			return nil, err
		}
		args := append(append([]string(nil), secretWrapper[1:]...), cmd.Path)
		args = append(args, cmd.Args[1:]...)
		wrapped := exec.CommandContext(sessionCtx, secretWrapper[0], args...)
		wrapped.Dir, wrapped.Env = cmd.Dir, SecretProcessEnv(cmd.Env, os.Environ(), cfg.RepoPath)
		cmd = wrapped
	}

	// Detect whether the provider requests stream-JSON mode (no PTY).
	useStreamJSON := false
	if sjp, ok := provider.(StreamJSONProvider); ok && sjp.IsStreamJSON() {
		useStreamJSON = true
	}

	// Detect whether the provider requests ANSI escape code stripping.
	stripANSI := false
	if sap, ok := provider.(StripANSIProvider); ok && sap.IsStripANSI() {
		stripANSI = true
	}

	now := nowUTC()
	interactionCaps := interactionCapabilitiesFor(provider)
	var screen *liveScreen
	if !useStreamJSON {
		screen = newLiveScreen()
	}
	storedCfg := cfg
	storedCfg.Env = nil // environment belongs only to the provider child process
	storedCfg.SecretWrapper = nil
	storedCfg.SetupSnapshot = nil
	storedCfg.CheckBridgeReady = nil
	ms := &managedSession{
		screen: screen,
		info: SessionInfo{
			SessionID: cfg.SessionID,
			ProjectID: cfg.ProjectID,
			Provider:  provider.ID(),
			RepoPath:  cfg.RepoPath,
			State:     SessionStateRunning,
			CreatedAt: now,
			Cols:      cfg.InitialCols,
			Rows:      cfg.InitialRows,
			Interaction: Interaction{
				State:          InteractionUnknown,
				UpdatedAt:      now,
				LastActivityAt: now,
				Evidence:       InteractionEvidence{Capability: interactionCaps},
			},
			InteractionCapabilities: interactionCaps,
		},
		startConfig:    storedCfg,
		provider:       provider,
		cmd:            cmd,
		streamJSON:     useStreamJSON,
		stripANSI:      stripANSI,
		buf:            NewByteBuffer(s.bufSize),
		cancel:         cancel,
		stopGrace:      provider.StopGrace(),
		lastActivity:   time.Now(),
		lastAgentEvent: agentActivity,
		readerDone:     make(chan struct{}),
	}

	if err := ctx.Err(); err != nil {
		cancel()
		return nil, err
	}
	if useStreamJSON {
		setNewProcessGroup(cmd)
		stdinPipe, err := cmd.StdinPipe()
		if err != nil {
			cancel()
			return nil, fmt.Errorf("get stdin pipe: %w", err)
		}
		// Use os.Pipe directly so that cmd.Wait does not close the read end via
		// closeAfterWait. readLoopStreamJSON owns the read end and receives a
		// natural EOF when the child process exits and the write end closes.
		stdoutR, stdoutW, err := os.Pipe()
		if err != nil {
			cancel()
			_ = stdinPipe.Close()
			return nil, fmt.Errorf("create stdout pipe: %w", err)
		}
		cmd.Stdout = stdoutW
		if err := cmd.Start(); err != nil {
			cancel()
			_ = stdinPipe.Close()
			_ = stdoutR.Close()
			_ = stdoutW.Close()
			return nil, fmt.Errorf("start stream-json session: %w", err)
		}
		cmd.Env = nil // the child has its copy; do not retain secrets in session state
		// Close the write end in the parent; only the child holds it now.
		_ = stdoutW.Close()
		stdoutPipe := stdoutR
		ms.stdin = stdinPipe
		ms.info.ProcessID = cmd.Process.Pid
		s.mu.Lock()
		if s.shuttingDown {
			s.mu.Unlock()
			cancel()
			_ = stdinPipe.Close()
			_ = stdoutPipe.Close()
			_ = cmd.Wait()
			return nil, ErrSupervisorShuttingDown
		}
		if _, exists := s.sessions[cfg.SessionID]; exists {
			s.mu.Unlock()
			cancel()
			_ = stdinPipe.Close()
			return nil, fmt.Errorf("%w: %q", ErrSessionAlreadyExists, cfg.SessionID)
		}
		s.sessions[cfg.SessionID] = ms
		s.mu.Unlock()
		s.observeSessionStarted(ms)
		go s.readLoopStreamJSON(ms, stdoutPipe)
		ms.persistMu.Lock()
		go s.waitLoop(ms)
	} else {
		ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{
			Cols: uint16(cfg.InitialCols),
			Rows: uint16(cfg.InitialRows),
		})
		if err != nil {
			cancel()
			return nil, fmt.Errorf("start pty session: %w", err)
		}
		cmd.Env = nil // the child has its copy; do not retain secrets in session state
		ms.ptmx = ptmx
		ms.info.ProcessID = cmd.Process.Pid
		s.mu.Lock()
		if s.shuttingDown {
			s.mu.Unlock()
			cancel()
			_ = ptmx.Close()
			_ = cmd.Wait()
			return nil, ErrSupervisorShuttingDown
		}
		if _, exists := s.sessions[cfg.SessionID]; exists {
			s.mu.Unlock()
			cancel()
			_ = ptmx.Close()
			return nil, fmt.Errorf("%w: %q", ErrSessionAlreadyExists, cfg.SessionID)
		}
		s.sessions[cfg.SessionID] = ms
		s.mu.Unlock()
		s.observeSessionStarted(ms)
		go s.readLoop(ms)
		ms.persistMu.Lock()
		go s.waitLoop(ms)
	}
	if cfg.Options["execution_mode"] == "structured" {
		watcher, ok := provider.(InteractionWatcher)
		if !ok {
			ms.mu.Lock()
			ms.info.State, ms.info.Error = SessionStateFailed, "structured provider has no interaction watcher"
			failed := ms.info
			ms.mu.Unlock()
			s.persistSession(failed)
			ms.persistMu.Unlock()
			cancel()
			return nil, ErrRemoteResponseUnsupported
		}
		updates, watchErr := watcher.WatchInteraction(sessionCtx, cfg.SessionID, cfg)
		if watchErr != nil {
			ms.mu.Lock()
			ms.info.State, ms.info.Error = SessionStateFailed, watchErr.Error()
			failed := ms.info
			ms.mu.Unlock()
			s.persistSession(failed)
			ms.persistMu.Unlock()
			cancel()
			return nil, fmt.Errorf("structured provider initialization: %w", watchErr)
		}
		s.consumeInteractionUpdates(sessionCtx, cfg.SessionID, updates)
	} else {
		s.startInteractionWatcher(sessionCtx, provider, ms, cfg)
	}

	ms.mu.Lock()
	info := ms.info
	ms.mu.Unlock()
	s.persistSession(info)
	ms.persistMu.Unlock()
	return &info, nil
}

func (s *Supervisor) bindAgentEventSink(provider Provider, sessionID string, activity *atomic.Int64) {
	sinkProvider, ok := provider.(AgentEventSinkProvider)
	if !ok {
		return
	}
	if _, durable := s.store.(AgentEventStore); !durable {
		return
	}
	sinkProvider.SetAgentEventSink(sessionID, func(event AgentEvent) error {
		_, err := s.AppendAgentEvent(event)
		if err == nil {
			activity.Store(time.Now().UnixNano())
		}
		return err
	})
}

func validateProviderExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%w: provider executable %q: %v", ErrProviderUnavailable, path, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return fmt.Errorf("%w: provider executable %q is not executable", ErrProviderUnavailable, path)
	}
	return nil
}

func (s *Supervisor) setupFingerprint(cfg SessionConfig) (string, error) {
	if cfg.SetupSnapshot != nil {
		return cfg.SetupSnapshot.Fingerprint(), nil
	}
	if source, ok := s.repoSetup.(RepoProjectSetup); ok {
		return source.FingerprintProject(cfg.RepoPath, cfg.ProjectID, cfg.ProjectAlias)
	}
	if source, ok := s.repoSetup.(RepoSetupFingerprinter); ok {
		return source.Fingerprint(cfg.RepoPath)
	}
	return "", nil
}

func (s *Supervisor) SnapshotSetup(cfg *SessionConfig) error {
	if cfg.RepoPath == "" {
		return fmt.Errorf("%w: repo_path is required", ErrInvalidArgument)
	}
	cfg.RepoPath = canonicalSessionDirectory(cfg.RepoPath)
	if err := s.policy.ValidateRepoPath(cfg.RepoPath); err != nil {
		return err
	}
	if cfg.SetupSnapshot != nil || s.repoSetup == nil {
		return nil
	}
	if source, ok := s.repoSetup.(RepoProjectSnapshotter); ok {
		snapshot, err := source.SnapshotProject(cfg.RepoPath, cfg.ProjectID, cfg.ProjectAlias)
		if err != nil {
			return err
		}
		cfg.SetupSnapshot = snapshot
		if cfg.ProjectAlias == "" {
			if selected, ok := snapshot.(interface{ ProjectAlias() string }); ok {
				cfg.ProjectAlias = selected.ProjectAlias()
			}
		}
	}
	return nil
}

// BridgeRequired reports the execution host's effective launch policy.
func (s *Supervisor) BridgeRequired(cfg SessionConfig) (bool, error) {
	if cfg.SetupSnapshot != nil {
		return cfg.SetupSnapshot.BridgeRequired(), nil
	}
	if source, ok := s.repoSetup.(interface {
		BridgeRequiredProject(repoPath, projectID, projectAlias string) (bool, error)
	}); ok {
		return source.BridgeRequiredProject(cfg.RepoPath, cfg.ProjectID, cfg.ProjectAlias)
	}
	return false, nil
}

func (s *Supervisor) BridgeURL(cfg SessionConfig) (string, error) {
	if cfg.SetupSnapshot != nil {
		return cfg.SetupSnapshot.BridgeURL(), nil
	}
	if source, ok := s.repoSetup.(interface {
		BridgeURLProject(repoPath, projectID, projectAlias string) (string, error)
	}); ok {
		return source.BridgeURLProject(cfg.RepoPath, cfg.ProjectID, cfg.ProjectAlias)
	}
	return "", nil
}

// canonicalSessionDirectory returns the absolute path with symlinks resolved.
// When the path does not exist yet, the deepest existing ancestor is resolved
// and the missing components are appended, so a path under a symlinked root
// (e.g. /tmp -> /private/tmp on macOS) still compares equal to the resolved
// root.
func canonicalSessionDirectory(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	var missing []string
	for dir := abs; ; dir = filepath.Dir(dir) {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved)
		}
		if filepath.Dir(dir) == dir {
			return filepath.Clean(abs)
		}
		missing = append(missing, filepath.Base(dir))
	}
}

func verifySecretWrapper(parent context.Context, wrapper []string, dir string, env []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	args := append(append([]string(nil), wrapper[1:]...), self, "--version")
	cmd := exec.CommandContext(ctx, wrapper[0], args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("env-secrets exited with %v", err)
	}
	return nil
}

func (s *Supervisor) readLoop(ms *managedSession) {
	defer signalReaderDone(ms)
	defer s.closeLive(ms)
	buf := make([]byte, 8192)
	for {
		n, err := ms.ptmx.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			slog.Debug("provider output", "session_id", ms.info.SessionID, "provider", ms.info.Provider, "bytes", len(chunk))
			s.appendChunk(ms, chunk, ChunkTypeOutput)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				slog.Info("session PTY closed", "session_id", ms.info.SessionID, "provider", ms.info.Provider)
			} else {
				ms.mu.Lock()
				stopping := ms.info.State == SessionStateStopping
				if ms.info.Error == "" && !ms.info.ExitRecorded && !stopping {
					ms.info.Error = err.Error()
				}
				ms.mu.Unlock()
				if stopping {
					slog.Debug("session PTY closed during stop", "session_id", ms.info.SessionID, "provider", ms.info.Provider, "error", err)
					return
				}
				slog.Warn("session PTY read error", "session_id", ms.info.SessionID, "provider", ms.info.Provider, "error", err)
				// Force-terminate the process so any pending WriteInput calls see
				// SessionNotFound rather than writing to a dead PTY file descriptor.
				sessionID := ms.info.SessionID
				go func() {
					if stopErr := s.Stop(sessionID, true); stopErr != nil {
						slog.Debug("stop after PTY read error", "session_id", sessionID, "error", stopErr)
					}
				}()
			}
			return
		}
	}
}

// claudeStreamEvent is the JSON shape emitted by `claude --output-format stream-json`.
// Only the fields we inspect are declared; unknown fields are discarded.
type claudeStreamEvent struct {
	Type  string `json:"type"`
	Delta *struct {
		Type     string `json:"type"`
		Text     string `json:"text,omitempty"`
		Thinking string `json:"thinking,omitempty"`
	} `json:"delta,omitempty"`
}

// readLoopStreamJSON reads newline-delimited JSON from a stream-JSON provider's
// stdout, parses thinking and text deltas, and appends typed OutputChunks.
func (s *Supervisor) readLoopStreamJSON(ms *managedSession, r io.ReadCloser) {
	defer signalReaderDone(ms)
	defer func() { _ = r.Close() }()
	defer s.closeLive(ms)
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			slog.Info("session stream-JSON pipe closed", "session_id", ms.info.SessionID, "provider", ms.info.Provider)
			return
		}
		line = bytes.TrimSuffix(line, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})
		if len(line) == 0 {
			if err != nil {
				// EOF or pipe closed by cmd.Wait — either way, no more data.
				slog.Info("session stream-JSON pipe closed", "session_id", ms.info.SessionID, "provider", ms.info.Provider)
				return
			}
			continue
		}
		var ev claudeStreamEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			// Non-JSON line (e.g. a log or warning): emit as raw output.
			s.appendChunk(ms, line, ChunkTypeOutput)
			continue
		}
		if ev.Type == "content_block_delta" && ev.Delta != nil {
			switch ev.Delta.Type {
			case "thinking_delta":
				if ev.Delta.Thinking != "" {
					s.appendChunk(ms, []byte(ev.Delta.Thinking), ChunkTypeThinking)
				}
			case "text_delta":
				if ev.Delta.Text != "" {
					s.appendChunk(ms, []byte(ev.Delta.Text), ChunkTypeOutput)
				}
			}
		}
		s.observeStreamJSONInteraction(ms, ev.Type)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				slog.Warn("session stream-JSON read error", "session_id", ms.info.SessionID, "provider", ms.info.Provider, "error", err)
				ms.mu.Lock()
				if ms.info.Error == "" && !ms.info.ExitRecorded {
					ms.info.Error = err.Error()
				}
				ms.mu.Unlock()
			} else {
				slog.Info("session stream-JSON pipe closed", "session_id", ms.info.SessionID, "provider", ms.info.Provider)
			}
			return
		}
	}
}

// observeStreamJSONInteraction derives an authoritative Working/Idle
// interaction-state transition from the Anthropic Messages streaming
// protocol's own turn-boundary events (message_start / message_stop). This
// is structural, not a heuristic: these are the real event types the
// protocol emits to mark a turn beginning/ending, not an inference over
// output text. It never claims WaitingForInput or WaitingForApproval —
// stream-json as currently invoked by bridgectl (see claude_chat.go) has no
// wired channel for a permission/approval request, so a provider only
// gains that capability by explicitly declaring
// ApprovalStateSupported and being wired to a real request event.
func (s *Supervisor) observeStreamJSONInteraction(ms *managedSession, eventType string) {
	caps := ms.info.InteractionCapabilities
	if !caps.InteractionStateSupported {
		return
	}
	var state InteractionStateValue
	switch eventType {
	case "message_start":
		state = InteractionWorking
	case "message_stop":
		state = InteractionIdle
	default:
		return
	}
	source := ms.info.Provider + "-stream-json"
	if err := s.UpdateInteraction(ms.info.SessionID, Interaction{
		State:    state,
		Evidence: InteractionEvidence{Source: source, Capability: caps},
	}); err != nil {
		slog.Debug("interaction update failed", "session_id", ms.info.SessionID, "error", err)
	}
}

// startInteractionWatcher launches provider's InteractionWatcher, if it
// implements one, and forwards every value it emits into UpdateInteraction.
// Interactive watchers are optional observers. Structured mode starts its
// watcher synchronously in Start because control readiness is mandatory.
func (s *Supervisor) startInteractionWatcher(ctx context.Context, provider Provider, ms *managedSession, cfg SessionConfig) {
	watcher, ok := provider.(InteractionWatcher)
	if !ok {
		return
	}
	sessionID := ms.info.SessionID
	go func() {
		ch, err := watcher.WatchInteraction(ctx, sessionID, cfg)
		if err != nil {
			slog.Debug("interaction watcher failed to start", "session_id", sessionID, "error", err)
			return
		}
		s.consumeInteractionUpdatesLoop(ctx, sessionID, ch)
	}()
}

func (s *Supervisor) consumeInteractionUpdates(ctx context.Context, sessionID string, ch <-chan Interaction) {
	go s.consumeInteractionUpdatesLoop(ctx, sessionID, ch)
}

func (s *Supervisor) consumeInteractionUpdatesLoop(ctx context.Context, sessionID string, ch <-chan Interaction) {
	for {
		select {
		case interaction, ok := <-ch:
			if !ok {
				return
			}
			if updErr := s.UpdateInteraction(sessionID, interaction); updErr != nil {
				slog.Debug("interaction watcher update failed", "session_id", sessionID, "error", updErr)
			}
		case <-ctx.Done():
			return
		}
	}
}

func signalReaderDone(ms *managedSession) {
	if ms.readerDone != nil {
		close(ms.readerDone)
	}
}

// closeLive marks the session output as exhausted and closes every observer
// channel. Resize can also append output, so closure shares its lock with
// appendChunk's sequence assignment and fanout.
// The observers map is kept intact so deferred Detach calls (from AttachSession
// goroutines draining their channels) can still clean up session state.
func (s *Supervisor) closeLive(ms *managedSession) {
	ms.mu.Lock()
	ms.liveClosed = true
	ms.screen.freeze()
	for _, entry := range ms.observers {
		close(entry.ch)
	}
	ms.mu.Unlock()
}

// appendChunk adds a new chunk with the given type to the session buffer and
// fans it out to all attached observers. Chunks for slow observers are dropped
// with a warning; the observer remains attached.
//
// Sends are done under ms.mu with a non-blocking select so that closeLive
// (which also holds ms.mu when closing channels) cannot race.
func (s *Supervisor) appendChunk(ms *managedSession, payload []byte, ctype ChunkType) {
	if s.telemetry != nil {
		switch ctype {
		case ChunkTypeOutput:
			s.telemetry.ObserveProviderChunk(telemetrySession(ms), telemetry.StreamOutput, bytes.Clone(payload))
		case ChunkTypeThinking:
			s.telemetry.ObserveProviderChunk(telemetrySession(ms), telemetry.StreamThinking, bytes.Clone(payload))
		}
	}
	displayPayload := payload
	if ctype == ChunkTypeOutput && ms.stripANSI {
		displayPayload = ansiEscape.ReplaceAll(payload, nil)
	}
	ms.mu.Lock()
	s.appendChunkLocked(ms, displayPayload, ctype)
	ms.mu.Unlock()
}

// appendChunkLocked publishes a chunk in the same order as its sequence and
// persistence write. The caller must hold ms.mu.
func (s *Supervisor) appendChunkLocked(ms *managedSession, displayPayload []byte, ctype ChunkType) {
	if ms.liveClosed {
		return
	}
	chunk := ms.buf.AppendSized(displayPayload, ctype, ms.info.Cols, ms.info.Rows)
	if ms.screen != nil && ctype == ChunkTypeOutput {
		// Same lock as sequence assignment: the screen always matches the
		// newest sequence, whatever readers observe.
		ms.screen.apply(chunk)
	}
	// Persistence and publication must follow sequence order even when PTY
	// output and a resize arrive from different goroutines.
	s.persistChunk(ms.info.SessionID, chunk)
	ms.info.OldestSeq = ms.buf.OldestSeq()
	ms.info.LastSeq = ms.buf.LastSeq()
	ms.lastActivity = time.Now()
	for clientID, entry := range ms.observers {
		select {
		case entry.ch <- chunk:
		default:
			slog.Warn("observer channel full, dropping chunk", "session_id", ms.info.SessionID, "client_id", clientID)
		}
	}
}

// fanoutControlEvent broadcasts a control chunk to all current observers
// without appending it to the replay buffer or persisting it.
//
// Sends are done under ms.mu with a non-blocking select so that closeLive
// (which also holds ms.mu when closing channels) cannot race.
func (s *Supervisor) fanoutControlEvent(ms *managedSession, ctype ChunkType, payload []byte) {
	chunk := OutputChunk{Type: ctype, Payload: payload}
	ms.mu.Lock()
	if ms.liveClosed {
		ms.mu.Unlock()
		return
	}
	for clientID, entry := range ms.observers {
		select {
		case entry.ch <- chunk:
		default:
			slog.Warn("observer channel full, dropping control event", "session_id", ms.info.SessionID, "client_id", clientID, "type", ctype)
		}
	}
	ms.mu.Unlock()
}

// NotifyWriterClaimed broadcasts a ChunkTypeWriterClaimed control event to all
// observers of sessionID so they learn immediately which client now owns the
// writer role. The payload is the claimant clientID.
func (s *Supervisor) NotifyWriterClaimed(sessionID, claimantClientID string) {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return
	}
	s.fanoutControlEvent(ms, ChunkTypeWriterClaimed, []byte(claimantClientID))
}

// NotifyWriterReleased broadcasts a ChunkTypeWriterReleased control event to
// all observers of sessionID. The payload is the releasing clientID.
func (s *Supervisor) NotifyWriterReleased(sessionID, releasingClientID string) {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return
	}
	s.fanoutControlEvent(ms, ChunkTypeWriterReleased, []byte(releasingClientID))
}

func (s *Supervisor) waitLoop(ms *managedSession) {
	err := ms.cmd.Wait()
	if ms.readerDone != nil {
		<-ms.readerDone
	}

	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}

	ms.mu.Lock()
	stopping := ms.info.State == SessionStateStopping
	startupFailed := ms.info.State == SessionStateFailed
	ms.info.StoppedAt = nowUTC()
	ms.info.ExitRecorded = true
	ms.info.ExitCode = exitCode
	ms.info.ProcessID = 0
	if startupFailed || err != nil && !ms.forceStop && !stopping {
		ms.info.State = SessionStateFailed
		if ms.info.Error == "" {
			ms.info.Error = err.Error()
		}
		slog.Warn("session process failed", "session_id", ms.info.SessionID, "provider", ms.info.Provider, "exit_code", exitCode, "error", err)
	} else {
		ms.info.State = SessionStateStopped
		slog.Info("session process exited", "session_id", ms.info.SessionID, "provider", ms.info.Provider, "exit_code", exitCode)
	}
	tsession := telemetrySessionLocked(ms)
	infoCopy := ms.info
	ms.terminalWrites++
	ms.telemetryMu.Lock()
	ms.cancel()
	ms.mu.Unlock()
	if s.telemetry != nil {
		s.telemetry.SessionEnded(tsession)
	}
	ms.telemetryMu.Unlock()
	s.notifyControl(infoCopy)
	s.persistTerminal(ms, infoCopy)
}

func (s *Supervisor) Stop(sessionID string, force bool) error {
	return s.StopContext(context.Background(), sessionID, force)
}

// StopContext checks cancellation under the session lock, immediately before
// changing state or signaling the process. Remote commands use their expiry
// context so a stop waiting on another session operation cannot act late.
func (s *Supervisor) StopContext(ctx context.Context, sessionID string, force bool) error {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrSessionNotFound, sessionID)
	}

	ms.mu.Lock()
	if err := ctx.Err(); err != nil {
		ms.mu.Unlock()
		return err
	}
	if ms.info.State == SessionStateStopped || ms.info.State == SessionStateFailed {
		slog.Debug("stop called on already-terminated session", "session_id", sessionID, "state", ms.info.State)
		ms.mu.Unlock()
		return nil
	}
	slog.Info("stopping session process", "session_id", sessionID, "provider", ms.info.Provider, "force", force, "pid", ms.info.ProcessID)
	if ms.recovered {
		ms.info.State = SessionStateStopping
		ms.forceStop = force
		pid := ms.info.ProcessID
		grace := ms.stopGrace
		infoCopy := ms.info
		ms.mu.Unlock()
		s.notifyControl(infoCopy)

		if force {
			killProcessGroup(pid)
		} else {
			terminateProcessGroup(pid)
		}

		go func() {
			deadline := time.Now().Add(grace)
			for time.Now().Before(deadline) {
				if !processAlive(pid) {
					ms.mu.Lock()
					ms.info.State = SessionStateStopped
					ms.info.StoppedAt = nowUTC()
					ms.info.ProcessID = 0
					stoppedInfo := ms.info
					ms.terminalWrites++
					ms.mu.Unlock()
					s.notifyControl(stoppedInfo)
					s.persistTerminal(ms, stoppedInfo)
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
			if !force && pid > 0 && processAlive(pid) {
				killProcessGroup(pid)
			}
			ms.mu.Lock()
			ms.info.State = SessionStateStopped
			ms.info.StoppedAt = nowUTC()
			ms.info.ProcessID = 0
			stoppedInfo := ms.info
			ms.terminalWrites++
			ms.mu.Unlock()
			s.notifyControl(stoppedInfo)
			s.persistTerminal(ms, stoppedInfo)
		}()
		return nil
	}
	if ms.cmd == nil || ms.cmd.Process == nil {
		ms.mu.Unlock()
		return fmt.Errorf("%w: session has no live process handle", ErrSessionNotRunning)
	}
	ms.info.State = SessionStateStopping
	ms.forceStop = force
	pid := ms.cmd.Process.Pid
	grace := ms.stopGrace
	stdin := ms.stdin
	infoCopy := ms.info
	ms.mu.Unlock()
	s.notifyControl(infoCopy)

	// Closing stdin signals EOF to stream-JSON providers that read from stdin.
	if stdin != nil {
		_ = stdin.Close()
	}

	if force {
		killProcessGroup(pid)
		return nil
	}
	terminateProcessGroup(pid)

	go func() {
		time.Sleep(grace)
		ms.mu.Lock()
		state := ms.info.State
		pid := ms.cmd.Process.Pid
		ms.mu.Unlock()
		if state == SessionStateStopping && pid > 0 {
			killProcessGroup(pid)
		}
	}()
	return nil
}

func (s *Supervisor) WriteInput(sessionID, clientID string, data []byte) (int, error) {
	if err := s.policy.ValidateInputBytes(data); err != nil {
		return 0, err
	}
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrSessionNotFound, sessionID)
	}
	ms.inputMu.Lock()
	defer ms.inputMu.Unlock()
	ms.mu.Lock()
	if ms.recovered {
		ms.mu.Unlock()
		return 0, ErrSessionRecoveryUnavailable
	}
	if ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached {
		ms.mu.Unlock()
		return 0, ErrSessionNotRunning
	}
	if ms.info.ActiveWriterClientID == "" {
		ms.mu.Unlock()
		return 0, ErrClientNotAttached
	}
	if ms.info.ActiveWriterClientID != clientID {
		ms.mu.Unlock()
		return 0, ErrClientMismatch
	}
	if turn := ms.terminalTurn; turn != nil {
		if guard, ok := ms.provider.(TerminalPromptGuard); ok {
			guard.CancelTerminalPrompt(sessionID, turn.promptID)
		}
		// A human now owns the terminal. Keep the remote prompt's durable
		// delivery record, but stop attributing subsequent hooks to it.
		ms.terminalTurn = nil
		ms.interruptedDraftDigest = ""
		ms.refreshActiveTurnLocked()
		_, _ = s.AppendAgentEvent(AgentEvent{SessionID: sessionID, Provider: ms.info.Provider,
			TaskID: turn.taskID, PromptID: turn.promptID, TurnID: turn.turnID,
			Source: "bridgectl", Type: "agent.error", Payload: map[string]string{"code": "local_takeover"}})
	}
	ms.interruptedTitle = nil
	ms.terminalInputDirty = true
	ms.lastActivity = time.Now()
	streamJSON := ms.streamJSON
	stdin := ms.stdin
	ptmx := ms.ptmx
	tsession := telemetrySessionLocked(ms)
	ms.telemetryMu.Lock()
	ms.mu.Unlock()
	if s.telemetry != nil {
		s.telemetry.ObserveInputChunk(tsession, bytes.Clone(data))
	}
	ms.telemetryMu.Unlock()
	slog.Debug("provider input", "session_id", sessionID, "provider", ms.info.Provider, "bytes", len(data))
	if streamJSON {
		n, err := stdin.Write(data)
		return n, err
	}
	n, err := ptmx.Write(data)
	return n, err
}

// UpdateInteraction records a new authoritative interaction-state report for
// sessionID. Callers must only invoke this from a real provider/runtime
// signal (see InteractionEvidence.Source) — never in response to bridgectl
// merely writing bytes to a session's stdin/PTY (WriteInput does not, and
// must not, call this). next.Evidence.Source identifies that signal; an
// empty Source is rejected.
//
// The stored revision and UpdatedAt only advance when next actually differs
// from the current state (a different State, or a different Pending
// request identity/summary — see Interaction.changed); a repeated report of
// the same value still refreshes LastActivityAt and is still forwarded to
// the optional ControlObserver so Bridge's staleness reasoning has a fresh
// timestamp to work with, but never fabricates a new state transition.
func (s *Supervisor) UpdateInteraction(sessionID string, next Interaction) error {
	if next.Evidence.Source == "" {
		return fmt.Errorf("bridge: UpdateInteraction requires a non-empty evidence source")
	}
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrSessionNotFound, sessionID)
	}
	now := nowUTC()
	ms.mu.Lock()
	cur := ms.info.Interaction
	next.LastActivityAt = now
	if cur.changed(next) {
		next.Revision = cur.Revision + 1
		next.UpdatedAt = now
	} else {
		next.Revision = cur.Revision
		next.UpdatedAt = cur.UpdatedAt
		incoming := next.Pending
		next.Pending = cur.Pending
		// Kind is local-only metadata that is not part of the revision (it is
		// not on the wire), so a provider classifying an already-pending
		// request must still become visible without bumping the revision or
		// resending an identical payload to Bridge.
		if cur.Pending != nil && incoming != nil && incoming.Kind != "" && cur.Pending.Kind != incoming.Kind {
			merged := *cur.Pending
			merged.Kind = incoming.Kind
			next.Pending = &merged
		}
	}
	ms.info.Interaction = next
	observeRejectedTurn := ""
	var rejectedRevision uint64
	observeStopTurn := ""
	var observeStopSequence uint64
	var observeStopRevision uint64
	if next.Evidence.Source == "claude-hooks" && (next.Evidence.Signal == "UserPromptSubmit" || next.Evidence.Signal == "SessionStart") {
		ms.interruptedTitle = nil
	}
	if next.Evidence.Source == "claude-hooks" && next.Evidence.Signal == "SessionStart" {
		ms.terminalInputDirty = false
	}
	if turn := ms.terminalTurn; turn != nil && next.Evidence.Source == "claude-hooks" {
		if next.Evidence.Signal != "Stop" && (next.EffectiveState() != InteractionIdle ||
			next.Pending != nil || next.Evidence.Signal == "SessionStart" || next.Evidence.Signal == "Interrupt") {
			// Work resumed or the session changed. A subsequent idle_prompt
			// notification must never revive this candidate.
			turn.stopPending = false
			turn.stopCandidate = ""
		}
		event := AgentEvent{SessionID: sessionID, Provider: ms.info.Provider, TaskID: turn.taskID,
			PromptID: turn.promptID, TurnID: turn.turnID, Source: "observation", Verification: "observed_transition"}
		switch next.Evidence.Signal {
		case "Interrupt":
			if turn.interruptRequested && next.EffectiveState() == InteractionIdle {
				event.Type = "turn.interrupted"
				ms.interruptedDraftDigest = turn.promptDigest
				ms.terminalTurn = nil
			}
		case "PromptRejected":
			event.Type = "prompt.delivery_unknown"
			event.Payload = map[string]string{"code": "hook_content_mismatch", "enter_sent": "true", "hook_prompt_form": next.Evidence.PromptForm,
				"hook_prompt_bytes": strconv.Itoa(next.Evidence.PromptLength), "trim_leading_newline_matches": strconv.FormatBool(next.Evidence.PromptTrimLeadingMatch),
				"trim_trailing_newline_matches": strconv.FormatBool(next.Evidence.PromptTrimTrailingMatch), "human_intervention_required": "true"}
			ms.terminalInputDirty = true
		case "RemoteRejected":
			// Claude's hook returned deny with interrupt=true, but that only
			// proves delivery to its hook helper. Reconcile a fresh idle UI
			// before settling the correlated turn.
			if snapshot, err := terminalSnapshotLocked(ms); err == nil {
				turn.interruptRequested = true
				turn.interruptSequence = snapshot.Sequence
				turn.interruptRevision++
				observeRejectedTurn, rejectedRevision = turn.turnID, turn.interruptRevision
			}
		case "UserPromptSubmit":
			turn.promptVerified = next.Evidence.PromptVerified
			if next.Evidence.PromptVerified {
				verified := event
				verified.Type, verified.Source = "prompt.verified", "provider-hook"
				verified.Payload = map[string]string{"hook_prompt_form": next.Evidence.PromptForm}
				if _, err := s.AppendAgentEvent(verified); err != nil {
					ms.mu.Unlock()
					return err
				}
			}
			if !turn.acked {
				// UserPromptSubmit runs before prompt policy checks finish;
				// Claude may still block the prompt. This is progress evidence,
				// never native prompt acknowledgement.
				event.Type = "turn.started"
				turn.acked = true
			}
		case "Stop":
			if next.EffectiveState() == InteractionIdle {
				if snapshot, err := terminalSnapshotLocked(ms); err == nil {
					turn.stopPending = true
					turn.stopCandidate = next.Evidence.FinalMessage
					turn.stopSequence = snapshot.Sequence
					turn.stopRevision++
					observeStopTurn, observeStopSequence, observeStopRevision = turn.turnID, snapshot.Sequence, turn.stopRevision
				}
			}
		case "StopFailure":
			event.Type = "turn.failed"
			event.Source, event.Verification = "provider-hook", "observed_transition"
			ms.terminalTurn = nil
		}
		if event.Type != "" {
			if _, err := s.AppendAgentEvent(event); err != nil {
				ms.mu.Unlock()
				return err
			}
		}
	}
	if turn := ms.terminalTurn; turn != nil && turn.interruptRequested && next.Evidence.Source == "claude-terminal" && next.Evidence.Signal == "InterruptObserved" {
		event := AgentEvent{SessionID: sessionID, Provider: ms.info.Provider, TaskID: turn.taskID,
			PromptID: turn.promptID, TurnID: turn.turnID, Source: "observation", Verification: "observed_transition", Type: "turn.interrupted"}
		if _, err := s.AppendAgentEvent(event); err != nil {
			ms.mu.Unlock()
			return err
		}
		ms.terminalTurn = nil
		ms.interruptedDraftDigest = turn.promptDigest
	}
	ms.refreshActiveTurnLocked()
	info := ms.info
	ms.mu.Unlock()
	if observeRejectedTurn != "" {
		go s.awaitTerminalInterrupt(sessionID, observeRejectedTurn, rejectedRevision)
	}
	if observeStopTurn != "" {
		go s.awaitTerminalStop(sessionID, observeStopTurn, observeStopSequence, observeStopRevision)
	}
	s.notifyControl(info)
	return nil
}

func (s *Supervisor) completeTerminalStopLocked(ms *managedSession, turn *terminalTurnCorrelation) bool {
	event := AgentEvent{SessionID: ms.info.SessionID, Provider: ms.info.Provider, TaskID: turn.taskID,
		PromptID: turn.promptID, TurnID: turn.turnID}
	if turn.stopCandidate != "" {
		message := event
		message.Type = "assistant.message"
		message.Payload = map[string]string{"text": turn.stopCandidate, "phase": "final_answer"}
		message.Source, message.Verification = "provider-hook", "observed_transition"
		if _, err := s.AppendAgentEvent(message); err != nil {
			return false
		}
	}
	event.Type, event.Source, event.Verification = "turn.completed", "observation", "observed_transition"
	if _, err := s.AppendAgentEvent(event); err != nil {
		return false
	}
	ms.terminalTurn = nil
	ms.refreshActiveTurnLocked()
	return true
}

func (s *Supervisor) Resize(sessionID, clientID string, cols, rows uint32) error {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrSessionNotFound, sessionID)
	}
	ms.mu.Lock()
	if ms.recovered {
		ms.mu.Unlock()
		return ErrSessionRecoveryUnavailable
	}
	if ms.info.ActiveWriterClientID == "" {
		ms.mu.Unlock()
		return ErrClientNotAttached
	}
	if ms.info.ActiveWriterClientID != clientID {
		ms.mu.Unlock()
		return ErrClientMismatch
	}
	if ms.streamJSON {
		ms.info.Cols = cols
		ms.info.Rows = rows
		ms.lastActivity = time.Now()
		ms.mu.Unlock()
		return nil // no PTY to resize for stream-JSON sessions
	}
	if err := pty.Setsize(ms.ptmx, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)}); err != nil {
		ms.mu.Unlock()
		return err
	}
	ms.info.Cols = cols
	ms.info.Rows = rows
	ms.lastActivity = time.Now()
	// A zero-byte ordered frame persists resize geometry even if the PTY is idle.
	s.appendChunkLocked(ms, nil, ChunkTypeOutput)
	ms.mu.Unlock()
	return nil
}

// Attach connects clientID to the session. role controls whether the client
// attaches as a writer (can send input) or observer (read-only).
//
// Writers: only one writer is allowed at a time. Returns ErrWriterConflict if
// another client already holds the writer slot.
//
// Observers: unlimited. Observers always succeed unless the session is not found.
func (s *Supervisor) Attach(sessionID, clientID string, afterSeq uint64, role AttachRole) (*AttachState, error) {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		// For stopped/failed sessions that were persisted in a previous daemon
		// lifetime, serve the stored chunks in read-only mode (no live channel).
		if state, err := s.attachHistory(sessionID, clientID, afterSeq); state != nil || err != ErrSessionNotFound {
			return state, err
		}
		return nil, fmt.Errorf("%w: %q", ErrSessionNotFound, sessionID)
	}

	ms.mu.Lock()
	defer ms.mu.Unlock()

	if ms.recovered || ms.info.ExitRecorded {
		oldest := ms.buf.OldestSeq()
		last := ms.buf.LastSeq()
		closed := make(chan OutputChunk)
		close(closed)
		return &AttachState{
			ClientID:     clientID,
			Role:         AttachRoleObserver,
			Replay:       ms.buf.After(afterSeq),
			Live:         closed,
			Checkpoint:   ms.screen.checkpoint(last),
			ReplayGap:    oldest > 0 && afterSeq > 0 && afterSeq < oldest-1,
			OldestSeq:    oldest,
			LastSeq:      last,
			ExitRecorded: ms.info.ExitRecorded,
			ExitCode:     ms.info.ExitCode,
			Cols:         ms.info.Cols,
			Rows:         ms.info.Rows,
		}, nil
	}

	// Enforce single-writer constraint.
	if role == AttachRoleWriter && ms.info.ActiveWriterClientID != "" {
		return nil, ErrWriterConflict
	}

	if ms.observers == nil {
		ms.observers = make(map[string]*observerEntry)
	}

	// Close and evict any stale channel from a prior attach with the same client_id
	// to avoid leaking goroutines that are draining the old channel.
	if existing, ok := ms.observers[clientID]; ok {
		close(existing.ch)
		delete(ms.observers, clientID)
	}

	// Build the live channel. If the read loop already finished, hand the caller
	// a pre-closed channel so it drains immediately.
	var liveCh chan OutputChunk
	if ms.liveClosed {
		liveCh = make(chan OutputChunk)
		close(liveCh)
	} else {
		liveCh = make(chan OutputChunk, 128)
		ms.observers[clientID] = &observerEntry{ch: liveCh, role: role}
	}

	if role == AttachRoleWriter {
		ms.interruptedTitle = nil
		ms.info.ActiveWriterClientID = clientID
		ms.info.Attached = true
		ms.info.AttachedClientID = clientID
		ms.info.State = SessionStateAttached
		ms.refreshActiveTurnLocked()
		s.notifyControl(ms.info)
	}
	ms.info.ObserverCount = s.countObservers(ms)
	ms.lastActivity = time.Now()

	oldest := ms.buf.OldestSeq()
	last := ms.buf.LastSeq()
	return &AttachState{
		ClientID:     clientID,
		Role:         role,
		Replay:       ms.buf.After(afterSeq),
		Live:         liveCh,
		ReplayGap:    oldest > 0 && afterSeq > 0 && afterSeq < oldest-1,
		OldestSeq:    oldest,
		LastSeq:      last,
		Checkpoint:   ms.screen.checkpoint(last),
		ExitRecorded: ms.info.ExitRecorded,
		ExitCode:     ms.info.ExitCode,
		Cols:         ms.info.Cols,
		Rows:         ms.info.Rows,
	}, nil
}

// countObservers returns the number of read-only observers in ms.observers.
// Must be called with ms.mu held.
func (s *Supervisor) countObservers(ms *managedSession) int {
	n := 0
	for _, entry := range ms.observers {
		if entry.role == AttachRoleObserver {
			n++
		}
	}
	return n
}

// Detach removes clientID from the session's observer set. It returns true if
// the detaching client held the active-writer slot (so the server can broadcast
// a WRITER_RELEASED event), and any error.
func (s *Supervisor) Detach(sessionID, clientID string) (wasWriter bool, err error) {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		// History sessions are served read-only; detach is a no-op.
		s.histMu.RLock()
		_, inHistory := s.history[sessionID]
		s.histMu.RUnlock()
		if inHistory {
			return false, nil
		}
		return false, fmt.Errorf("%w: %q", ErrSessionNotFound, sessionID)
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.recovered {
		return false, nil
	}
	if _, present := ms.observers[clientID]; !present {
		return false, ErrClientMismatch
	}
	delete(ms.observers, clientID)

	// If the detaching client held the writer slot, clear it.
	if ms.info.ActiveWriterClientID == clientID {
		ms.info.ActiveWriterClientID = ""
		ms.info.Attached = false
		ms.info.AttachedClientID = ""
		s.resumeTerminalObservationLocked(ms)
		wasWriter = true
	}
	ms.info.ObserverCount = s.countObservers(ms)
	if len(ms.observers) == 0 && ms.info.State == SessionStateAttached {
		ms.info.State = SessionStateRunning
		ms.refreshActiveTurnLocked()
		s.notifyControl(ms.info)
	}
	return wasWriter, nil
}

func (s *Supervisor) Get(sessionID string) (*SessionInfo, error) {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if ok {
		info := ms.snapshotInfo()
		return &info, nil
	}
	// Fall back to history (sessions persisted from a previous daemon lifetime).
	s.histMu.RLock()
	info, ok := s.history[sessionID]
	s.histMu.RUnlock()
	if ok {
		return &info, nil
	}
	return nil, fmt.Errorf("%w: %q", ErrSessionNotFound, sessionID)
}

// List returns live and historical sessions. It excludes launches still in
// repository setup: List feeds Bridge control snapshots and telemetry, and a
// launch that fails during setup emits no terminal notification, so publishing
// it there would leave a session that never existed reported as starting.
func (s *Supervisor) List(projectID string) []SessionInfo {
	return s.list(projectID, false)
}

// ListWithPending is List plus launches still in repository setup, reported
// as STARTING. Local session listings use it so a maintenance check such as
// `bridgectl update` sees a launch that has been accepted but not yet spawned.
func (s *Supervisor) ListWithPending(projectID string) []SessionInfo {
	return s.list(projectID, true)
}

func (s *Supervisor) list(projectID string, includePending bool) []SessionInfo {
	// Snapshot live session IDs and their info under the live lock.
	s.mu.RLock()
	liveIDs := make(map[string]struct{}, len(s.sessions)+len(s.starting))
	out := make([]SessionInfo, 0, len(s.sessions))
	for id, ms := range s.sessions {
		liveIDs[id] = struct{}{}
		info := ms.snapshotInfo()
		if projectID != "" && info.ProjectID != projectID {
			continue
		}
		out = append(out, info)
	}
	if includePending {
		for id, pending := range s.starting {
			if _, exists := liveIDs[id]; exists {
				continue
			}
			// A pending launch supersedes a historical record with the
			// same ID, so the history pass below must skip it.
			liveIDs[id] = struct{}{}
			if projectID != "" && pending.ProjectID != projectID {
				continue
			}
			out = append(out, pending)
		}
	}
	s.mu.RUnlock()

	// Append historical sessions not present in the live map.
	s.histMu.RLock()
	for id, info := range s.history {
		if _, live := liveIDs[id]; live {
			continue
		}
		if projectID != "" && info.ProjectID != projectID {
			continue
		}
		out = append(out, info)
	}
	s.histMu.RUnlock()
	return out
}

// Shutdown gracefully stops all active sessions and waits until they reach a
// terminal state. If ctx expires, any remaining sessions are force-stopped and
// ctx.Err() is returned.
func (s *Supervisor) Shutdown(ctx context.Context) error {
	s.closeOnce.Do(func() {
		close(s.done)
	})

	s.mu.Lock()
	s.shuttingDown = true
	s.mu.Unlock()

	s.stopSessions(s.nonTerminalSessionIDs(), false)
	if err := s.waitForAllSessions(ctx); err != nil {
		s.stopSessions(s.nonTerminalSessionIDs(), true)
		s.waitBestEffort(2 * time.Second)
		s.closeTelemetryBestEffort()
		s.closeControlBestEffort()
		return err
	}
	flushCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	s.closeTelemetry(flushCtx)
	s.closeControl(flushCtx)
	return nil
}

func (s *Supervisor) nonTerminalSessionIDs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]string, 0, len(s.sessions))
	for id, ms := range s.sessions {
		info := ms.snapshotInfo()
		if info.State == SessionStateStopped || info.State == SessionStateFailed {
			continue
		}
		ids = append(ids, id)
	}
	return ids
}

func (s *Supervisor) stopSessions(ids []string, force bool) {
	for _, id := range ids {
		if err := s.Stop(id, force); err != nil && !errors.Is(err, ErrSessionNotFound) {
			slog.Warn("session stop failed", "session_id", id, "force", force, "error", err)
		}
	}
}

func (s *Supervisor) waitBestEffort(timeout time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := s.waitForAllSessions(ctx); err != nil {
		slog.Warn("timed out waiting for forced sessions to persist terminal state", "error", err)
	}
}

func (s *Supervisor) waitForAllSessions(ctx context.Context) error {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.allSessionsPersisted() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (s *Supervisor) allSessionsPersisted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ms := range s.sessions {
		ms.mu.Lock()
		done := (ms.info.State == SessionStateStopped || ms.info.State == SessionStateFailed) && ms.terminalWrites == 0
		ms.mu.Unlock()
		if !done {
			return false
		}
	}
	return true
}

func (s *Supervisor) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
	})
	s.mu.Lock()
	s.shuttingDown = true
	s.mu.Unlock()

	s.mu.RLock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.mu.RUnlock()
	for _, id := range ids {
		_ = s.Stop(id, true)
	}
	s.waitBestEffort(2 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.closeTelemetry(ctx)
	s.closeControl(ctx)
}

func (s *Supervisor) observeSessionStarted(ms *managedSession) {
	if s.telemetry != nil {
		s.telemetry.SessionStarted(telemetrySession(ms))
	}
	s.notifyControl(ms.snapshotInfo())
}

// notifyControl forwards a session's current state to the optional
// ControlObserver. It is safe to call with or without ms.mu held by the
// caller: pass an already-copied SessionInfo (e.g. ms.info while holding
// ms.mu, since SessionInfo is a plain value type) rather than re-deriving it
// via ms.snapshotInfo(), which itself locks ms.mu and would deadlock if
// called while that lock is already held.
func (s *Supervisor) notifyControl(info SessionInfo) {
	if s.control == nil {
		return
	}
	if info.State != SessionStateRunning && info.State != SessionStateAttached {
		info.ActiveTurnID = ""
	}
	s.control.SessionChanged(info)
}

func telemetrySession(ms *managedSession) telemetry.Session {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return telemetrySessionLocked(ms)
}

// Caller holds ms.mu; stream-JSON output must retain its existing framing.
func telemetrySessionLocked(ms *managedSession) telemetry.Session {
	session := telemetry.Session{SessionID: ms.info.SessionID, ProjectID: ms.info.ProjectID, Provider: ms.info.Provider, RepoPath: ms.info.RepoPath}
	if !ms.streamJSON {
		session.Cols = ms.info.Cols
		session.Rows = ms.info.Rows
	}
	return session
}

func (s *Supervisor) closeTelemetry(ctx context.Context) {
	if s.telemetry == nil {
		return
	}
	s.telemetryCloseOnce.Do(func() {
		if err := s.telemetry.Close(ctx); err != nil {
			slog.Warn("telemetry flush failed", "error", err)
		}
	})
}

func (s *Supervisor) closeControl(ctx context.Context) {
	if s.control == nil {
		return
	}
	s.controlCloseOnce.Do(func() {
		if err := s.control.Close(ctx); err != nil {
			slog.Warn("control observer close failed", "error", err)
		}
	})
}

func (s *Supervisor) closeControlBestEffort() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.closeControl(ctx)
}

func (s *Supervisor) closeTelemetryBestEffort() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s.closeTelemetry(ctx)
}

// ClaimWriterResult is returned by ClaimWriter.
type ClaimWriterResult struct {
	// PreviousWriterClientID is set when force evicted an existing writer.
	PreviousWriterClientID string
}

// ClaimWriter promotes clientID to the active-writer slot. If force is true
// and another client holds the slot, that client is evicted (its channel is
// not closed here; the server must send them a WRITER_RELEASED event). Returns
// ErrWriterConflict when force is false and the slot is taken.
func (s *Supervisor) ClaimWriter(sessionID, clientID string, force bool) (*ClaimWriterResult, error) {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrSessionNotFound, sessionID)
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()

	if ms.recovered {
		return nil, ErrSessionRecoveryUnavailable
	}

	// Idempotent: caller already holds the slot.
	if ms.info.ActiveWriterClientID == clientID {
		return &ClaimWriterResult{}, nil
	}

	prevWriter := ms.info.ActiveWriterClientID
	if prevWriter != "" && !force {
		return nil, ErrWriterConflict
	}

	// Ensure the claimant is already observing (has a live channel).
	if _, present := ms.observers[clientID]; !present {
		return nil, fmt.Errorf("%w: client %q must be attached before claiming writer", ErrClientNotAttached, clientID)
	}

	// Downgrade the previous writer to observer in the observers map (keep their channel).
	if prevEntry, prev := ms.observers[prevWriter]; prev {
		prevEntry.role = AttachRoleObserver
	}

	ms.observers[clientID].role = AttachRoleWriter
	ms.interruptedTitle = nil
	ms.info.ActiveWriterClientID = clientID
	ms.info.Attached = true
	ms.info.AttachedClientID = clientID
	if ms.info.State == SessionStateRunning {
		ms.info.State = SessionStateAttached
	}
	ms.info.ObserverCount = s.countObservers(ms)
	return &ClaimWriterResult{PreviousWriterClientID: prevWriter}, nil
}

// ReleaseWriter demotes clientID from the active-writer slot to observer.
// Returns ErrClientMismatch if clientID does not currently hold the slot.
func (s *Supervisor) ReleaseWriter(sessionID, clientID string) error {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrSessionNotFound, sessionID)
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()

	if ms.recovered {
		return nil
	}
	if ms.info.ActiveWriterClientID != clientID {
		return ErrClientMismatch
	}

	// Downgrade to observer.
	if entry, present := ms.observers[clientID]; present {
		entry.role = AttachRoleObserver
	}
	ms.info.ActiveWriterClientID = ""
	ms.info.Attached = false
	ms.info.AttachedClientID = ""
	s.resumeTerminalObservationLocked(ms)
	ms.info.ObserverCount = s.countObservers(ms)
	if len(ms.observers) == 0 && ms.info.State == SessionStateAttached {
		ms.info.State = SessionStateRunning
	}
	return nil
}

func (ms *managedSession) snapshotInfo() SessionInfo {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.refreshActiveTurnLocked()
	info := ms.info
	info.OldestSeq = ms.buf.OldestSeq()
	info.LastSeq = ms.buf.LastSeq()
	return info
}

// refreshActiveTurnLocked mirrors the provider's current authoritative turn
// into both snapshots and outbound control notifications.
func (ms *managedSession) refreshActiveTurnLocked() {
	ms.info.ActiveTurnID = ""
	if ms.recovered || ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached {
		return
	}
	if p, ok := ms.provider.(interface{ ActiveTurnID(string) string }); ok {
		ms.info.ActiveTurnID = p.ActiveTurnID(ms.info.SessionID)
	}
	if ms.info.ActiveTurnID == "" && ms.terminalTurn != nil {
		ms.info.ActiveTurnID = ms.terminalTurn.turnID
	}
}
