package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/google/uuid"
	"golang.org/x/term"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

type scopedSessionClient interface {
	Health(context.Context) (*bridgev1.HealthResponse, error)
	StartSession(context.Context, *bridgev1.StartSessionRequest) (*bridgev1.StartSessionResponse, error)
}

func verifyScopedLaunchSupport(client scopedSessionClient, structured bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	health, err := client.Health(ctx)
	if err != nil {
		return fmt.Errorf("check daemon launch support: %w; agent not started", err)
	}
	if !health.GetSupportsScopedLaunch() {
		return errors.New("connected daemon is too old for scoped launch; restart or upgrade bridgectl on the execution host; agent not started")
	}
	if structured && !health.GetSupportsStructuredLaunch() {
		return errors.New("connected daemon is too old for structured launch; restart or upgrade bridgectl on the execution host; agent not started")
	}
	return nil
}

func startFreshSession(ctx context.Context, client scopedSessionClient, req *bridgev1.StartSessionRequest) (*bridgev1.StartSessionResponse, error) {
	if req == nil || req.GetReuseExisting() {
		return nil, errors.New("fresh launch cannot reuse an existing session; agent not started")
	}
	if err := verifyScopedLaunchSupport(client, req.GetAgentOpts()["execution_mode"] == "structured"); err != nil {
		return nil, err
	}
	return client.StartSession(ctx, req)
}

// runRemoteSession starts a new session on a remote bridge server and attaches
// an interactive terminal. It uses mTLS + JWT credentials (auto-discovered or
// explicitly provided) to connect, creates a session via the StartSession RPC,
// and then attaches with AttachSession + WriteInput.
func runRemoteSession(dir, providerName, project, projectAlias string, timeout time.Duration, remote, certOverride, keyOverride, jwtKeyOverride, serverNameOverride string, reuse, requireBridge bool, expectedBridgeURL string) error {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return fmt.Errorf("stdin is not a terminal")
	}

	client, err := connectRemoteClient(remote, timeout, certOverride, keyOverride, jwtKeyOverride, serverNameOverride)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	client.SetProject(project)

	ws, wsErr := pty.GetsizeFull(os.Stdin)
	var cols, rows uint32
	if wsErr != nil {
		cols, rows = 120, 40
	} else {
		cols, rows = uint32(ws.Cols), uint32(ws.Rows)
	}

	sessionID := uuid.NewString()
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
		RequireBridgeControl: requireBridge,
		ProjectAlias:         projectAlias,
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
		return attachStreamError(err, sessionID, remote)
	}

	if detached.Load() {
		fmt.Fprintf(os.Stderr, "\r\nDetached from session %s\r\n", sessionID)
		fmt.Fprintf(os.Stderr, "Reattach with: bridgectl session attach --remote %s %s\r\n", remote, sessionID)
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "\r\nsession ended: %v\r\n", err)
	}
	return nil
}

// runRemoteSessionNoTTY runs a session on a remote bridge server without a
// terminal, forwarding raw stdin to the provider and writing output to stdout.
func runRemoteSessionNoTTY(dir, providerName, project, projectAlias string, timeout time.Duration, remote, certOverride, keyOverride, jwtKeyOverride, serverNameOverride string, reuse, requireBridge bool, expectedBridgeURL string) error {
	client, err := connectRemoteClient(remote, timeout, certOverride, keyOverride, jwtKeyOverride, serverNameOverride)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	client.SetProject(project)

	sessionID := uuid.NewString()
	clientID := uuid.NewString()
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
		RequireBridgeControl: requireBridge,
		ProjectAlias:         projectAlias,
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
