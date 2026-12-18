package localserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/grpc"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/auth"
	"github.com/orchael/bridgectl/internal/server"
)

// DirectListenerStatusFile is the state-directory file the daemon writes when
// it started without its direct (TCP) listener because Step CA was
// unavailable while Bridge control was active. `bridgectl doctor` reads it.
const DirectListenerStatusFile = "direct-listener-status.json"

// defaultDirectListenerRetryInterval is how often a degraded daemon retries
// Step CA issuance to bring the direct listener back.
const defaultDirectListenerRetryInterval = time.Minute

// DirectListenerState is the lifecycle state recorded in the status file.
type DirectListenerState string

const (
	// DirectListenerDegraded means the direct listener is disabled because
	// Step CA could not issue a server certificate.
	DirectListenerDegraded DirectListenerState = "degraded"
	// DirectListenerActive means a previously degraded direct listener
	// recovered and is serving again.
	DirectListenerActive DirectListenerState = "active"
)

// DirectListenerStatus is the persisted direct-listener state.
type DirectListenerStatus struct {
	State       DirectListenerState `json:"state"`
	Listen      string              `json:"listen"`
	Reason      string              `json:"reason,omitempty"`
	Since       time.Time           `json:"since"`
	LastAttempt time.Time           `json:"last_attempt,omitzero"`
	Retrying    bool                `json:"retrying"`
	// Action is what the operator must change when retrying alone cannot
	// succeed (for example a missing provisioner password file).
	Action    string    `json:"action,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// DirectListenerStatusPath returns the status file path for stateDir.
func DirectListenerStatusPath(stateDir string) string {
	return filepath.Join(stateDir, DirectListenerStatusFile)
}

// ReadDirectListenerStatus reads the persisted direct-listener status.
// It returns an error wrapping os.ErrNotExist when the daemon is running
// normally (no degradation was ever recorded).
func ReadDirectListenerStatus(stateDir string) (*DirectListenerStatus, error) {
	data, err := os.ReadFile(DirectListenerStatusPath(stateDir))
	if err != nil {
		return nil, err
	}
	var st DirectListenerStatus
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("parse %s: %w", DirectListenerStatusFile, err)
	}
	return &st, nil
}

func writeDirectListenerStatus(stateDir string, st DirectListenerStatus) error {
	st.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	path := DirectListenerStatusPath(stateDir)
	tmp, err := os.CreateTemp(stateDir, DirectListenerStatusFile+".*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

func removeDirectListenerStatus(stateDir string) {
	if err := os.Remove(DirectListenerStatusPath(stateDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Default().Debug("remove direct listener status", "error", err)
	}
}

// startupStepCATimeout bounds the first Step CA attempt when the daemon can
// fall back to Bridge control: a stalled CA must not keep the local socket
// from appearing within the CLI's auto-start wait. Overridable in tests.
var startupStepCATimeout = 4 * time.Second

// startupBudget is the time Start may spend before it opens the local
// socket, shared by provider runtime probes and the first Step CA attempt so
// their sum stays inside the CLI's 5s auto-start wait. Overridable in tests.
var startupBudget = 4500 * time.Millisecond

// minStartupStepCAWindow keeps a first Step CA attempt possible when runtime
// probes used most of the budget; the deferred direct listener retries after
// startup either way.
const minStartupStepCAWindow = 500 * time.Millisecond

// startupStepCAWindow returns how long the first Step CA attempt may take
// given when Start began: startupStepCATimeout, cut to the remaining startup
// budget. The cut never goes below minStartupStepCAWindow, but a smaller
// startupStepCATimeout is kept as configured.
func startupStepCAWindow(began time.Time) time.Duration {
	remaining := startupBudget - time.Since(began)
	if remaining < minStartupStepCAWindow {
		remaining = minStartupStepCAWindow
	}
	if startupStepCATimeout < remaining {
		return startupStepCATimeout
	}
	return remaining
}

// stateDirPrivate reports an error unless stateDir is owner-only (no group
// or other bits). A degraded daemon serves an unauthenticated unix socket.
// The socket is bound before it can be chmod'ed to 0600, so only a directory
// nobody else can traverse closes the window in which another user could
// connect and keep that connection; bridgectl creates its state directory
// 0700 for this reason.
func stateDirPrivate(stateDir string) error {
	info, err := os.Stat(stateDir)
	if err != nil {
		return err
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("state directory %s has mode %04o; the unauthenticated fallback socket requires owner-only access (chmod 700)", stateDir, perm)
	}
	return nil
}

// canDegradeDirectListener reports whether a Step CA failure during startup
// may be tolerated: only when the server certificate comes from Step CA and
// Bridge control is active, so the installation stays reachable through
// Bridge while the direct listener waits for Step CA to recover.
func canDegradeDirectListener(stepCA *StepCAConfig, controlActive bool) bool {
	return controlActive && stepCA != nil && stepCA.URL != ""
}

// directListenerAction returns what the operator must change for a Step CA
// failure that retrying alone cannot fix, or "" when retrying may succeed.
// Retries never prompt (they are non-interactive), so a JWK provisioner
// without a password file keeps failing until the config provides one;
// mTLS renewal of an existing certificate still needs no password and is
// retried regardless.
func directListenerAction(err error) string {
	if errors.Is(err, errProvisionerPasswordRequired) {
		return "set step_ca.provisioner_password_file in the daemon config, then restart bridgectl server"
	}
	return ""
}

// directListenerPlan holds what a degraded daemon needs to bring up its
// direct listener once Step CA recovers.
type directListenerPlan struct {
	mode          ServerMode
	listenAddr    string
	serverSANs    []string
	stepCA        *StepCAConfig
	certValidity  time.Duration
	checkInterval time.Duration
	retryInterval time.Duration
	jwtPublicKeys map[string]string
	stepCAClients []ConfiguredJWTClient
	// ensurePKI obtains PKI material; overridable in tests.
	ensurePKI func(ctx context.Context) (*PKIMaterial, error)
	// newBridgeServer builds the gRPC service for the direct listener,
	// sharing the daemon's supervisor and rate limiters.
	newBridgeServer func(*auth.JWTVerifier) *server.BridgeServer
	initialErr      error
}

// startDirectListenerRecovery records the degraded state and, when a
// background retry is safe, starts the retry loop.
func (s *Server) startDirectListenerRecovery(plan *directListenerPlan) {
	now := time.Now().UTC()
	// Retries are non-interactive, so they are always safe to run: mTLS
	// renewal of an existing certificate needs no password, and JWK issuance
	// without a password file fails fast and records the required action.
	status := DirectListenerStatus{
		State:       DirectListenerDegraded,
		Listen:      plan.listenAddr,
		Reason:      plan.initialErr.Error(),
		Since:       now,
		LastAttempt: now,
		Retrying:    true,
		Action:      directListenerAction(plan.initialErr),
	}
	if err := writeDirectListenerStatus(s.stateDir, status); err != nil {
		s.logger.Warn("could not record direct listener status", "error", err)
	}
	if status.Action != "" {
		s.logger.Warn("direct listener needs a config change to recover", "listen", plan.listenAddr, "action", status.Action)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.directMu.Lock()
	s.directCancel = cancel
	s.directDone = done
	s.directMu.Unlock()
	go func() {
		defer close(done)
		s.directListenerRetryLoop(ctx, plan, status)
	}()
}

func (s *Server) directListenerRetryLoop(ctx context.Context, plan *directListenerPlan, status DirectListenerStatus) {
	interval := plan.retryInterval
	if interval <= 0 {
		interval = defaultDirectListenerRetryInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if s.tryActivateDirectListener(ctx, plan, &status) {
			// Keep the recovered server certificate fresh for the rest of
			// the daemon's life; ctx is the same lifetime Stop cancels.
			s.certRenewalLoop(ctx)
			return
		}
	}
}

// tryActivateDirectListener makes one attempt to obtain PKI material and
// start the direct listener. It reports whether the listener is now serving.
func (s *Server) tryActivateDirectListener(ctx context.Context, plan *directListenerPlan, status *DirectListenerStatus) bool {
	reqCtx, cancel := context.WithTimeout(ctx, certRenewalRequestTimeout)
	mat, err := plan.ensurePKI(reqCtx)
	cancel()
	if ctx.Err() != nil {
		return false
	}
	status.LastAttempt = time.Now().UTC()
	if err != nil {
		s.logger.Warn("direct listener still disabled: Step CA unavailable", "listen", plan.listenAddr, "error", err)
		status.Reason = err.Error()
		status.Action = directListenerAction(err)
		if werr := writeDirectListenerStatus(s.stateDir, *status); werr != nil {
			s.logger.Warn("could not record direct listener status", "error", werr)
		}
		return false
	}

	var opts []grpc.ServerOption
	var verifier *auth.JWTVerifier
	if plan.mode == ModeTLS {
		opts, verifier, err = buildTLSOnlyGRPCOpts(mat, s.stateDir, s.logger, plan.jwtPublicKeys, plan.stepCAClients)
	} else {
		opts, verifier, err = buildSecureGRPCOpts(mat, s.stateDir, s.logger, plan.jwtPublicKeys, plan.stepCAClients)
	}
	if err != nil {
		s.logger.Error("direct listener: build gRPC options", "error", err)
		status.Reason = err.Error()
		_ = writeDirectListenerStatus(s.stateDir, *status)
		return false
	}
	ln, err := net.Listen("tcp", plan.listenAddr)
	if err != nil {
		s.logger.Error("direct listener: listen", "addr", plan.listenAddr, "error", err)
		status.Reason = err.Error()
		_ = writeDirectListenerStatus(s.stateDir, *status)
		return false
	}
	gs := grpc.NewServer(opts...)
	bridgev1.RegisterBridgeServiceServer(gs, plan.newBridgeServer(verifier))

	s.directMu.Lock()
	if ctx.Err() != nil {
		s.directMu.Unlock()
		_ = ln.Close()
		return false
	}
	s.directGRPC = gs
	s.directListener = ln
	s.directMu.Unlock()

	s.manageServerCert = true
	s.serverSANs = plan.serverSANs
	s.stepCA = plan.stepCA
	s.pkiMat = mat
	s.certValidity = plan.certValidity
	s.certRenewalCheckInterval = plan.checkInterval

	go func() {
		if err := gs.Serve(ln); err != nil {
			s.logger.Error("direct listener serve", "error", err)
		}
	}()

	status.State = DirectListenerActive
	// Record the address actually bound (a configured port 0 is resolved).
	status.Listen = ln.Addr().String()
	status.Reason = ""
	status.Action = ""
	status.Retrying = false
	if err := writeDirectListenerStatus(s.stateDir, *status); err != nil {
		s.logger.Warn("could not record direct listener status", "error", err)
	}
	// Logged at WARN, like the outage it resolves, so the default log level
	// shows both the degraded start and the recovery.
	attrs := []any{"addr", ln.Addr().String(), "cert", mat.ServerCertPath}
	if _, notAfter, err := ServerCertExpiry(mat.ServerCertPath); err == nil {
		attrs = append(attrs, "expires", notAfter.Format(time.RFC3339))
	}
	s.logger.Warn("Step CA recovered: server certificate issued and direct listener started", attrs...)
	return true
}

// DirectAddr returns the recovered direct listener's address, or "" when it
// is not serving.
func (s *Server) DirectAddr() string {
	s.directMu.Lock()
	defer s.directMu.Unlock()
	if s.directListener == nil {
		return ""
	}
	return s.directListener.Addr().String()
}

// stopDirectListener cancels recovery and returns the direct gRPC server, if
// one was started, so Stop can drain it alongside the main server.
func (s *Server) stopDirectListener() *grpc.Server {
	s.directMu.Lock()
	defer s.directMu.Unlock()
	if s.directCancel != nil {
		s.directCancel()
	}
	return s.directGRPC
}
