package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/google/uuid"
	"golang.org/x/term"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/localserver"
)

// detachKey is ctrl-] (0x1d), used to detach from a session without stopping it.
const detachKey = 0x1d

const maxProviderErrorTail = 16 * 1024

var (
	autoStartDiscoverTarget       = localserver.DiscoverTargetBefore
	autoStartReadServerPID        = readServerPID
	autoStartServiceForPID        = serviceForPID
	autoStartServerListening      = localserver.IsServerListening
	autoStartSleep                = time.Sleep
	autoStartDirectCommand        = localServerStartCommand
	autoStartSecureDiscoveryError = secureServerDiscoveryError
	secureHealthError             = localserver.SecureHealthError
)

// autoStartWaitLimit bounds the whole readiness wait, including the discovery
// attempt in progress when it expires.
var autoStartWaitLimit = 15 * time.Second

// errSecureServerRecovered means the recorded server failed discovery but
// answered the follow-up probe, so it can be used.
var errSecureServerRecovered = errors.New("secure bridgectl server recovered")

func runSession(dir, providerName, project, projectAlias string, timeout time.Duration, reuse, requireBridge bool, expectedBridgeURL string) error {
	// Validate terminal before starting a session to avoid orphaning a
	// provider process when stdin is not interactive.
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return fmt.Errorf("stdin is not a terminal")
	}

	// Ensure a server is running (spawns a local-mode background process if needed).
	if err := ensureServer(); err != nil {
		return err
	}

	// Connect using auto-detected mode (local or secure).
	client, err := connectClient("", timeout)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	client.SetProject(project)

	cols, rows := currentTTYSize()
	sessionID := uuid.NewString()
	// WithCancel (not WithTimeout): the streaming attach has no natural wall-clock
	// limit. timeout still bounds unary RPCs (StartSession, etc.) via connectClient.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started, err := startFreshSessionWithSecretPrompt(ctx, client, &bridgev1.StartSessionRequest{
		ProjectId:            project,
		SessionId:            sessionID,
		RepoPath:             dir,
		Provider:             providerName,
		InitialCols:          cols,
		InitialRows:          rows,
		ReuseExisting:        reuse,
		ProjectAlias:         projectAlias,
		RequireBridgeControl: requireBridge,
		ExpectedBridgeUrl:    expectedBridgeURL,
	}, os.Stdin, os.Stderr)
	if err != nil {
		return formatStartSessionError(err)
	}
	sessionID = started.SessionId
	if started.Reused {
		fmt.Fprintf(os.Stderr, "Resuming session %s\n", sessionID)
	}

	// Put terminal in raw mode.
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return fmt.Errorf("set raw terminal: %w", err)
	}
	var restoreOnce sync.Once
	restore := func() {
		restoreOnce.Do(func() {
			_ = term.Restore(fd, oldState)
		})
	}
	defer restore()

	stream, err := client.AttachSession(ctx, &bridgev1.AttachSessionRequest{
		SessionId: sessionID,
		ClientId:  uuid.NewString(),
		AfterSeq:  0,
	})
	if err != nil {
		restore()
		return fmt.Errorf("attach session: %w", err)
	}

	var detached atomic.Bool
	var outputTail strings.Builder

	// Handle signals.
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	// SIGWINCH handling (resize) — only on unix.
	setupSigwinch(sigCh)

	go func() {
		for sig := range sigCh {
			if isSigwinch(sig) {
				c, r := currentTTYSize()
				_, _ = client.ResizeSession(context.Background(), &bridgev1.ResizeSessionRequest{
					SessionId: sessionID,
					ClientId:  stream.ClientID(),
					Cols:      c,
					Rows:      r,
				})
				continue
			}
			if started.Reused {
				detached.Store(true)
			} else {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
				_, _ = client.StopSession(stopCtx, &bridgev1.StopSessionRequest{SessionId: sessionID, Force: true})
				stopCancel()
			}
			cancel()
			return
		}
	}()

	// Forward stdin → session, watching for detach key.
	// Keystrokes are coalesced into batched WriteInput RPCs to avoid
	// hitting per-session rate limits when typing quickly.
	go func() {
		w := &inputWriter{cfg: inputWriterConfig{
			Reader:    os.Stdin,
			Client:    client,
			SessionID: sessionID,
			ClientID:  stream.ClientID(),
			DetachKey: detachKey,
			OnDetach: func() {
				detached.Store(true)
				cancel()
			},
			OnReadError: func(err error) {
				if err != io.EOF {
					fmt.Fprintf(os.Stderr, "\r\nstdin read failed: %v\r\n", err)
				}
			},
		}}
		w.Run()
	}()

	// Receive session output → stdout.
	display := newAttachDisplay(os.Stdout, os.Stderr, term.IsTerminal(int(os.Stdout.Fd())))
	attached := false
	err = stream.RecvAll(ctx, func(ev *bridgev1.AttachSessionEvent) error {
		switch ev.Type {
		case bridgev1.AttachEventType_ATTACH_EVENT_TYPE_ATTACHED:
			attached = true
			if started.Reused {
				_, _ = client.ResizeSession(ctx, &bridgev1.ResizeSessionRequest{SessionId: sessionID, ClientId: stream.ClientID(), Cols: cols, Rows: rows})
			}
			return nil
		case bridgev1.AttachEventType_ATTACH_EVENT_TYPE_OUTPUT:
			if err := codexAttachOutputAuthExpiredError(providerName, &outputTail, ev, started.Reused); err != nil {
				return err
			}
			_, writeErr := os.Stdout.Write(ev.Payload)
			return writeErr
		case bridgev1.AttachEventType_ATTACH_EVENT_TYPE_REPLAY_GAP:
			return display.replayGap(ev)
		case bridgev1.AttachEventType_ATTACH_EVENT_TYPE_ERROR:
			if err := codexAuthExpiredError(providerName, ev.Error); err != nil {
				return err
			}
			return errors.New(ev.Error)
		default:
			return nil
		}
	})
	display.stopMouseReporting()
	restore()
	display.printDeferredNotices()
	if !attached && !detached.Load() {
		return attachStreamError(err, sessionID, "")
	}

	if detached.Load() {
		fmt.Fprintf(os.Stderr, "\r\nDetached from session %s\r\n", sessionID)
		fmt.Fprintf(os.Stderr, "Reattach with: bridgectl session attach %s\r\n", sessionID)
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "\r\nsession ended: %v\r\n", err)
	}
	return nil
}

// ensureServer starts an enabled user service when one is configured. Otherwise
// it spawns a direct local server, preserving isolated development state.
func ensureServer() error {
	managed, err := managedAutoStartAvailable()
	if err != nil {
		return err
	}
	// Check for existing server (local or secure).
	target, _ := autoStartDiscoverTarget("", time.Time{})
	if target != "" {
		if managed {
			pid := autoStartReadServerPID()
			if pid == 0 {
				return fmt.Errorf("cannot verify which process owns the running bridgectl server; check the user service and server PID before starting a session")
			}
			service, err := autoStartServiceForPID(context.Background(), pid)
			if err != nil {
				return fmt.Errorf("verify bridgectl server owner: %w", err)
			}
			if service.kind != "systemd" {
				return fmt.Errorf("a direct bridgectl server is running while a managed user service is enabled; finish active sessions, stop the direct server with 'bridgectl server stop --direct', then start the user service")
			}
		}
		return nil
	}
	if managed {
		if pid := autoStartReadServerPID(); pid > 0 && processAlive(pid) {
			service, err := autoStartServiceForPID(context.Background(), pid)
			if err != nil {
				return fmt.Errorf("verify bridgectl server owner: %w", err)
			}
			if service.kind == "systemd" {
				return waitForAutoStartedServer()
			}
			// A PID can be reused after an unclean exit. Secure servers use
			// TCP and do not hold the local Unix socket lock.
			if autoStartServerListening("") {
				return fmt.Errorf("bridgectl server process %d is running outside the enabled user service; check it before starting another server", pid)
			}
		}
		startCmd := newServerStartCmd()
		startCmd.SetOut(io.Discard)
		if _, err := runSystemdServerAction(startCmd, "start"); err != nil {
			return err
		}
		return waitForAutoStartedServer()
	}
	if err := autoStartSecureDiscoveryError(); errors.Is(err, errSecureServerRecovered) {
		return nil
	} else if err != nil {
		return err
	}

	// Find our own binary to spawn the server (local mode only).
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find executable: %w", err)
	}

	cmd := autoStartDirectCommand(self)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start server process: %w", err)
	}
	// Detach — don't wait for the child.
	go func() { _ = cmd.Wait() }()

	return waitForAutoStartedServer()
}

func waitForAutoStartedServer() error {
	start := time.Now()
	deadline := start.Add(autoStartWaitLimit)
	for i := 0; i < 50 && time.Now().Before(deadline); i++ {
		autoStartSleep(100 * time.Millisecond)
		target, _ := autoStartDiscoverTarget("", deadline)
		if target != "" {
			return nil
		}
	}
	if err := autoStartSecureDiscoveryError(); errors.Is(err, errSecureServerRecovered) {
		return nil
	} else if err != nil {
		return err
	}
	return fmt.Errorf("server did not start within %s", time.Since(start).Round(time.Second))
}

// managedAutoStartAvailable checks service state before choosing direct startup.
// An isolated state directory must never control the installed user service.
func managedAutoStartAvailable() (bool, error) {
	if currentGOOS != "linux" || os.Getenv("BRIDGECTL_STATE_DIR") != "" {
		return false, nil
	}
	for _, unit := range []string{"bridgectl.service", "bridge.service"} {
		out, err := serverServiceCommand(5*time.Second, "systemctl", "--user", "show", unit,
			"-p", "LoadState", "-p", "ActiveState", "-p", "UnitFileState")
		if errors.Is(err, exec.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			if systemdUserBusUnavailable(out) {
				return false, nil
			}
			return false, fmt.Errorf("inspect bridgectl user service %s: %w", unit, err)
		}
		state, active, err := parseSystemdUnitState(out)
		if err != nil {
			return false, fmt.Errorf("inspect bridgectl user service %s: %w", unit, err)
		}
		if state != "loaded" {
			continue
		}
		if systemdUnitOperating(active) || systemdUnitEnabled(out) {
			return true, nil
		}
	}
	return false, nil
}

func systemdUserBusUnavailable(output []byte) bool {
	message := strings.ToLower(string(output))
	if !strings.Contains(message, "failed to connect to bus") {
		return false
	}
	return strings.Contains(message, "no medium found") ||
		strings.Contains(message, "no such file or directory") ||
		strings.Contains(message, "host is down")
}

func localServerStartCommand(self string) *exec.Cmd {
	cmd := exec.Command(self, "server", "start", "--direct")
	cmd.Env = withoutMachineCredentials(os.Environ())
	setDetachedProcess(cmd)
	return cmd
}

// withoutMachineCredentials drops enrollment secrets so a daemon spawned during
// `bridgectl login` does not hold them or pass them to sessions.
func withoutMachineCredentials(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if key == envClientPass || key == envEnrollKey {
			continue
		}
		out = append(out, e)
	}
	return out
}

func secureServerDiscoveryError() error {
	stateDir := localserver.StateDir()
	if localserver.DiscoverMode(stateDir) != localserver.ModeSecure {
		return nil
	}
	addrData, err := os.ReadFile(filepath.Join(stateDir, "server.addr"))
	if err != nil {
		return nil
	}
	addr := strings.TrimSpace(string(addrData))
	if addr == "" {
		return nil
	}
	if expired, notAfter := localserver.LocalClientCertExpired(stateDir); expired {
		return fmt.Errorf("secure bridgectl server is recorded at %s, but the health probe failed: the local-client certificate under %s/certs expired on %s; restart the server (bridgectl server start --listen ...) to reissue it", addr, stateDir, notAfter.Format(time.RFC3339))
	}
	err = secureHealthError(stateDir, 2*time.Second)
	if err == nil {
		return errSecureServerRecovered
	}
	if errors.Is(err, localserver.ErrHealthTimeout) {
		return fmt.Errorf("secure bridgectl server is recorded at %s, but it did not answer the health probe in time; the machine or server may be overloaded, so check CPU, memory and disk space, then retry", addr)
	}
	return fmt.Errorf("secure bridgectl server is recorded at %s, but the health probe failed: %w; check the user service and credentials under %s/certs", addr, err, stateDir)
}

// runSessionNoTTY runs a session without a terminal, forwarding raw stdin to
// the provider and writing output to stdout. Used for scripting, piping, and
// automated tests (e.g. the echo provider in CI).
func runSessionNoTTY(dir, providerName, project, projectAlias string, timeout time.Duration, reuse, requireBridge bool, expectedBridgeURL string) error {
	if err := ensureServer(); err != nil {
		return err
	}

	client, err := connectClient("", timeout)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	client.SetProject(project)

	sessionID := uuid.NewString()
	clientID := uuid.NewString()
	// WithCancel (not WithTimeout): the streaming attach has no natural wall-clock
	// limit. timeout still bounds unary RPCs (StartSession, etc.) via connectClient.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started, err := startFreshSession(ctx, client, &bridgev1.StartSessionRequest{
		ProjectId:            project,
		SessionId:            sessionID,
		RepoPath:             dir,
		Provider:             providerName,
		InitialCols:          80,
		InitialRows:          24,
		ReuseExisting:        reuse,
		ProjectAlias:         projectAlias,
		RequireBridgeControl: requireBridge,
		ExpectedBridgeUrl:    expectedBridgeURL,
	})
	if err != nil {
		return formatStartSessionError(err)
	}
	sessionID = started.SessionId

	stream, err := client.AttachSession(ctx, &bridgev1.AttachSessionRequest{
		SessionId: sessionID,
		ClientId:  clientID,
		AfterSeq:  0,
	})
	if err != nil {
		return fmt.Errorf("attach session: %w", err)
	}

	// attached is closed when the server confirms the session is live and
	// ready to route WriteInput calls (ms.attachedClient is set server-side
	// before the ATTACHED event is sent).
	attached := make(chan struct{})
	var attachOnce sync.Once
	var outputTail strings.Builder

	// Forward stdin to session once attached; stop session on EOF.
	go func() {
		select {
		case <-attached:
		case <-ctx.Done():
			return
		}
		w := &inputWriter{cfg: inputWriterConfig{
			Reader:    os.Stdin,
			Client:    client,
			SessionID: sessionID,
			ClientID:  stream.ClientID(),
			OnReadError: func(_ error) {
				if !started.Reused {
					stopCtx, stopCancel := context.WithTimeout(context.Background(), 3*time.Second)
					_, _ = client.StopSession(stopCtx, &bridgev1.StopSessionRequest{SessionId: sessionID, Force: true})
					stopCancel()
				}
				cancel()
			},
		}}
		w.Run()
	}()

	err = stream.RecvAll(ctx, func(ev *bridgev1.AttachSessionEvent) error {
		if ev.Type == bridgev1.AttachEventType_ATTACH_EVENT_TYPE_ATTACHED {
			attachOnce.Do(func() { close(attached) })
			return nil
		}
		switch ev.Type {
		case bridgev1.AttachEventType_ATTACH_EVENT_TYPE_OUTPUT:
			if err := codexAttachOutputAuthExpiredError(providerName, &outputTail, ev, started.Reused); err != nil {
				return err
			}
			_, writeErr := os.Stdout.Write(ev.Payload)
			return writeErr
		case bridgev1.AttachEventType_ATTACH_EVENT_TYPE_ERROR:
			if err := codexAuthExpiredError(providerName, ev.Error); err != nil {
				return err
			}
			return errors.New(ev.Error)
		default:
			return nil
		}
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("session ended: %w", err)
	}
	return nil
}

func appendProviderOutputTail(tail *strings.Builder, payload []byte) {
	if len(payload) == 0 {
		return
	}
	tail.Write(payload)
	if tail.Len() <= maxProviderErrorTail {
		return
	}
	text := tail.String()
	if len(text) <= maxProviderErrorTail {
		return
	}
	tail.Reset()
	tail.WriteString(text[len(text)-maxProviderErrorTail:])
}

func codexOutputAuthExpiredError(providerName string, tail *strings.Builder, payload []byte) error {
	if !isCodexAuthProvider(providerName) {
		return nil
	}
	appendProviderOutputTail(tail, payload)
	return codexAuthExpiredError(providerName, tail.String())
}

func codexAttachOutputAuthExpiredError(providerName string, tail *strings.Builder, ev *bridgev1.AttachSessionEvent, reused bool) error {
	if reused && ev.GetReplay() {
		return nil
	}
	return codexOutputAuthExpiredError(providerName, tail, ev.GetPayload())
}

func codexAuthExpiredError(providerName, text string) error {
	if !isCodexAuthProvider(providerName) || !looksLikeCodexAuthExpired(text) {
		return nil
	}
	return errors.New("codex account auth is expired; refresh this desktop's account login (auth.json), or update its secret and reload credentials, then start a new session")
}

func isCodexAuthProvider(name string) bool {
	return name == "codex" || name == "codex-review" || name == "codex-edit"
}

func looksLikeCodexAuthExpired(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "token_expired") ||
		strings.Contains(lower, "provided authentication token is expired")
}

// formatStartSessionError reformats gRPC errors from StartSession into
// user-friendly multi-line output. Repo setup failures in particular get
// structured with the exit code and indented script output.
func formatStartSessionError(err error) error {
	s, ok := status.FromError(err)
	if !ok {
		return fmt.Errorf("start session: %w", err)
	}
	if s.Code() != codes.FailedPrecondition {
		return fmt.Errorf("start session: %s", s.Message())
	}
	msg := strings.TrimPrefix(s.Message(), "start session: ")
	const marker = "repo setup failed: "
	idx := strings.Index(msg, marker)
	if idx < 0 {
		return fmt.Errorf("start session: %s", msg)
	}
	detail := msg[idx+len(marker):]

	var b strings.Builder
	b.WriteString("repo setup failed\n\n")

	switch {
	case strings.HasPrefix(detail, "setup timed out"):
		b.WriteString("  " + detail + "\n")
	case strings.HasPrefix(detail, "command failed: "):
		rest := detail[len("command failed: "):]
		if outIdx := strings.Index(rest, "; output: "); outIdx >= 0 {
			fmt.Fprintf(&b, "  %s\n\n", rest[:outIdx])
			output := strings.TrimSpace(rest[outIdx+len("; output: "):])
			b.WriteString("  Output:\n")
			for _, line := range strings.Split(output, "\n") {
				b.WriteString("    " + line + "\n")
			}
		} else {
			b.WriteString("  " + rest + "\n")
		}
	default:
		b.WriteString("  " + detail + "\n")
	}

	return errors.New(strings.TrimRight(b.String(), "\n"))
}

func currentTTYSize() (uint32, uint32) {
	ws, err := pty.GetsizeFull(os.Stdin)
	if err != nil {
		return 120, 40
	}
	return uint32(ws.Cols), uint32(ws.Rows)
}
