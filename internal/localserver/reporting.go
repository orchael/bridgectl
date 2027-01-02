package localserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	jwt "github.com/golang-jwt/jwt/v5"
	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/auth"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/bridgecontrol"
	"github.com/orchael/bridgectl/internal/config"
	"github.com/orchael/bridgectl/internal/server"
	"github.com/orchael/bridgectl/internal/telemetry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

func newTelemetryObserver(telemetryCfg config.TelemetryConfig, stateDir, version string, logger *slog.Logger) (bridge.TelemetryObserver, error) {
	if telemetryCfg.Enabled {
		spoolDir := TelemetrySpoolDir(telemetryCfg.SpoolDir, stateDir)
		sourceID, err := telemetry.ResolveSourceID(telemetryCfg.SourceID, filepath.Join(stateDir, "telemetry", "source-id"))
		if err != nil {
			return nil, fmt.Errorf("configure telemetry source identity: %w", err)
		}
		identityKeyPath := filepath.Join(stateDir, "telemetry", "identity-key")
		if telemetryCfg.IdentityKeyFile != "" {
			identityKeyPath = expandTelemetryPath(telemetryCfg.IdentityKeyFile)
		}
		identityKey, err := telemetry.LoadOrCreateIdentityKey(identityKeyPath)
		if err != nil {
			return nil, fmt.Errorf("configure telemetry context identity: %w", err)
		}
		maxDiskBytes, err := config.ParseByteSize(telemetryCfg.MaxDiskSpace)
		if err != nil {
			return nil, fmt.Errorf("configure telemetry disk budget: %w", err)
		}
		segmentSpool, err := telemetry.NewSegmentSpool(spoolDir, telemetryCfg.MaxSegmentBytes, maxDiskBytes, func(segment telemetry.Segment) {
			logger.Warn("telemetry spool evicted oldest segment", "segment_id", segment.ID, "bytes", segment.Size)
		})
		if err != nil {
			return nil, fmt.Errorf("configure telemetry spool: %w", err)
		}
		var eventSink telemetry.Sink
		destination := "local"
		if telemetryCfg.CollectorURL != "" && telemetryCfg.CollectorTarget == "" {
			credentialPath := telemetryCfg.CollectorCredentialFile
			if credentialPath == "" {
				credentialPath = filepath.Join(stateDir, "bridge-credentials.json")
			}
			credentialData, readErr := SecureReadFile(expandTelemetryPath(credentialPath))
			if readErr != nil {
				return nil, fmt.Errorf("read telemetry collector credential: %w", readErr)
			}
			var credential struct {
				CollectorCredential string `json:"collector_credential"`
			}
			if readErr = json.Unmarshal(credentialData, &credential); readErr != nil || !CollectorCredentialPattern.MatchString(credential.CollectorCredential) {
				return nil, fmt.Errorf("invalid telemetry collector credential")
			}
			eventSink = telemetry.NewHTTPForwardingSink(segmentSpool, telemetryCfg.CollectorURL, credential.CollectorCredential, version, config.ParseDuration(telemetryCfg.FlushInterval, telemetry.DefaultFlushInterval), config.ParseDuration(telemetryCfg.RetryInterval, time.Second), func(err error) { logger.Warn("telemetry delivery", "error", err) })
			destination = "https_collector"
		} else if telemetryCfg.CollectorTarget != "" {
			var transportCredentials credentials.TransportCredentials
			if telemetryCfg.CollectorInsecure {
				transportCredentials = insecure.NewCredentials()
			} else {
				host, _, _ := net.SplitHostPort(telemetryCfg.CollectorTarget)
				serverName := telemetryCfg.CollectorServerName
				if serverName == "" {
					serverName = host
				}
				tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName}
				if telemetryCfg.CollectorCA != "" {
					caPEM, readErr := os.ReadFile(expandTelemetryPath(telemetryCfg.CollectorCA))
					if readErr != nil {
						return nil, fmt.Errorf("read telemetry collector CA: %w", readErr)
					}
					roots, poolErr := x509.SystemCertPool()
					if poolErr != nil {
						roots = x509.NewCertPool()
					}
					if !roots.AppendCertsFromPEM(caPEM) {
						return nil, fmt.Errorf("parse telemetry collector CA: no certificates found")
					}
					tlsConfig.RootCAs = roots
				}
				transportCredentials = credentials.NewTLS(tlsConfig)
			}
			conn, err := grpc.NewClient(telemetryCfg.CollectorTarget, grpc.WithTransportCredentials(transportCredentials))
			if err != nil {
				return nil, fmt.Errorf("configure telemetry collector: %w", err)
			}
			eventSink = telemetry.NewGRPCForwardingSink(
				segmentSpool,
				bridgev1.NewTelemetryCollectorServiceClient(conn),
				conn,
				config.ParseDuration(telemetryCfg.FlushInterval, telemetry.DefaultFlushInterval),
				config.ParseDuration(telemetryCfg.RetryInterval, time.Second),
				func(err error) { logger.Warn("telemetry delivery", "error", err) },
			)
			destination = "grpc_collector"
		} else {
			eventSink = telemetry.NewLocalSpoolingSink(segmentSpool,
				config.ParseDuration(telemetryCfg.FlushInterval, telemetry.DefaultFlushInterval),
				func(err error) { logger.Warn("telemetry local flush", "error", err) },
			)
		}
		kinds := make([]telemetry.EventKind, 0, len(telemetryCfg.Kinds))
		for _, kind := range telemetryCfg.Kinds {
			kinds = append(kinds, telemetry.EventKind(kind))
		}
		collector := telemetry.NewLiveCollectorWithIdentity(
			eventSink,
			telemetryCfg.QueueSize,
			telemetryCfg.IncludeRedactedText,
			telemetry.LiveIdentity{SourceID: sourceID, ActorID: telemetryCfg.ActorID, SourceLabel: telemetryCfg.SourceLabel, ContextKey: identityKey},
			func(err error) { logger.Warn("telemetry persistence", "error", err) },
			kinds...,
		)
		logger.Info("telemetry enabled", "source_id", sourceID, "destination", destination, "kinds", telemetryCfg.Kinds, "rolling_window", telemetryCfg.RollingWindow)
		return collector, nil
	}
	return nil, nil
}

func newControlClient(controlCfg config.ControlConfig, stateDir, version string, logger *slog.Logger, sup *bridge.Supervisor, limits server.RateLimitConfig, fallbacks map[string][]string, shared *server.RateLimiters, promptJournal bool) (*bridgecontrol.Client, error) {
	if controlCfg.Endpoint == "" || controlCfg.CredentialFile == "" {
		return nil, nil
	}
	if err := bridgecontrol.ValidateEndpoint(controlCfg.Endpoint); err != nil {
		return nil, fmt.Errorf("invalid control endpoint: %w", err)
	}
	data, err := SecureReadFile(expandTelemetryPath(controlCfg.CredentialFile))
	if err != nil {
		return nil, fmt.Errorf("read control credential: %w", err)
	}
	var credential struct {
		ControlCredential string `json:"control_credential"`
	}
	if json.Unmarshal(data, &credential) != nil || !ControlCredentialPattern.MatchString(credential.ControlCredential) {
		return nil, fmt.Errorf("invalid or missing control credential")
	}
	var stopFunc func(context.Context, bridgecontrol.StopRequest) error
	if sup != nil {
		stopFunc = newRemoteStopFunc(sup, logger, version, limits, fallbacks, shared)
	}
	var agentInteraction func(context.Context, string, json.RawMessage) (json.RawMessage, string)
	var agentEvidence func(string, string, string, uint64, string, string, string) (json.RawMessage, string)
	var agentPrompt func(context.Context, json.RawMessage) (json.RawMessage, string)
	var agentRead func(context.Context, string, json.RawMessage) (json.RawMessage, string)
	if sup != nil {
		rpc := server.New(sup, nil, logger, limits, "", fallbacks, nil, "", version)
		if shared != nil {
			rpc.SetRateLimiters(shared)
		}
		agentRead = newAgentReadFunc(rpc, sup)
		if promptJournal {
			agentPrompt = newAgentPromptFunc(rpc, sup)
			agentInteraction = newAgentInteractionFunc(rpc, sup)
			agentEvidence = newAgentInteractionEvidenceFunc(sup)
		}
	}
	return bridgecontrol.New(bridgecontrol.Config{
		FactoryRead:                  factoryResolver(sup),
		ManualObservation:            os.Getenv("BRIDGECTL_VERIFIED_CODEX_APPROVALS") == "1",
		AgentReadFunc:                agentRead,
		AgentPromptFunc:              agentPrompt,
		AgentInteractionFunc:         agentInteraction,
		AgentInteractionEvidenceFunc: agentEvidence,
		StartFunc:                    newRemoteStartFunc(sup, stateDir, logger, version, limits, fallbacks, shared),
		StopFunc:                     stopFunc,
		TerminalSupervisor:           func() *bridge.Supervisor { return sup },
		CommandPath:                  filepath.Join(stateDir, "bridge-control-commands"),
		ObserveFunc: func(id string, after uint64, events, bytes int) (bridge.ActivityWindow, error) {
			if sup == nil {
				return bridge.ActivityWindow{}, bridge.ErrSessionNotFound
			}
			return sup.ObserveActivity(id, after, events, bytes)
		},
		DiagnoseFunc: func(id string) ([]byte, error) {
			if sup == nil {
				return nil, bridge.ErrSessionNotFound
			}
			info, err := sup.Get(id)
			if err != nil {
				return nil, err
			}
			return server.DiagnosticReportJSON(info, stateDir, version)
		},
		InstructionFunc: func(ctx context.Context, id, _ string, text string) error {
			if sup == nil {
				return bridge.ErrSessionNotFound
			}
			return sup.SendInstruction(ctx, id, text)
		},
		InstructionAcknowledgesProvider: true,
		InterruptWithReceiptFunc: func(ctx context.Context, id, _, turnID string) (bridge.InterruptReceipt, error) {
			if sup == nil {
				return bridge.InterruptReceipt{}, bridge.ErrSessionNotFound
			}
			return sup.InterruptTurnWithReceipt(ctx, id, turnID)
		},
		ApprovalFunc: func(ctx context.Context, sessionID, pendingID, decision string) error {
			if sup == nil {
				return bridge.ErrSessionNotFound
			}
			return sup.DecideApproval(ctx, sessionID, pendingID, decision)
		},
		RespondFunc: func(ctx context.Context, sessionID, pendingID, text string) error {
			if sup == nil {
				return bridge.ErrSessionNotFound
			}
			return sup.RespondToInput(ctx, sessionID, pendingID, text)
		},
		Endpoint:         controlCfg.Endpoint,
		Credential:       credential.ControlCredential,
		BridgectlVersion: version,
		StatusPath:       filepath.Join(stateDir, bridgecontrol.StatusFileName),
		RevisionPath:     filepath.Join(stateDir, bridgecontrol.RevisionFileName),
		Logger:           logger,
		SnapshotFunc: func() []bridgecontrol.SessionSnapshot {
			if sup == nil {
				return nil
			}
			return bridgecontrol.ActiveSnapshots(sup.List(""))
		},
	}), nil
}

// Check the approved Linux workspace before the RPC canonicalizes allowed
// paths. Entering through an alias must impose the same boundary as entering
// by name, even if the final destination has a separate approval.
func checkDesktopWorkspace(root, directory string) error {
	denied := status.Error(codes.PermissionDenied, "unsafe remote workspace path")
	abs, err := filepath.Abs(directory)
	if err != nil {
		return denied
	}
	info, statErr := os.Lstat(root)
	if os.IsNotExist(statErr) && !inDesktopWorkspace(abs, root) {
		return nil // ordinary host without a desktop workspace
	}
	if statErr != nil {
		return denied
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// Leave unrelated missing paths to normal RPC validation and rate limits.
		if os.IsNotExist(err) && !inDesktopWorkspace(abs, root) && !crossesDesktopWorkspace(abs, root) {
			return nil
		}
		return denied
	}
	if !info.IsDir() || info.Mode().Perm()&0o002 != 0 {
		target, err := filepath.EvalSymlinks(root)
		if inDesktopWorkspace(abs, root) || (err == nil && inDesktopWorkspace(resolved, target)) {
			return denied
		}
	}
	if abs == resolved || inDesktopWorkspace(resolved, root) {
		return nil
	}
	// The destination is outside. Follow intermediate links too, since
	// EvalSymlinks alone would lose e.g. alias -> workspace -> outside.
	if crossesDesktopWorkspace(abs, root) {
		return denied
	}
	return nil
}

func inDesktopWorkspace(path, root string) bool {
	return path == root || strings.HasPrefix(path, strings.TrimSuffix(root, "/")+"/")
}

// Walk Linux path components in lookup order. Do not clean a link target
// before resolving its components: a symlink followed by ".." has to be
// expanded first. A missing suffix cannot add any more aliases.
func crossesDesktopWorkspace(abs, root string) bool {
	current := "/"
	pending := strings.Split(abs, "/")
	links := 0
	for len(pending) > 0 {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			continue
		}
		next := filepath.Join(current, part)
		if next == root {
			return true
		}
		info, err := os.Lstat(next)
		if err != nil {
			return !os.IsNotExist(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			current = next
			continue
		}
		links++
		target, err := os.Readlink(next)
		if err != nil || links > 40 {
			return true
		}
		if filepath.IsAbs(target) {
			current = "/"
		}
		pending = append(strings.Split(target, "/"), pending...)
	}
	return false
}

func newRemoteStartFunc(sup *bridge.Supervisor, stateDir string, logger *slog.Logger, version string, limits server.RateLimitConfig, fallbacks map[string][]string, shared *server.RateLimiters) func(context.Context, bridgecontrol.StartRequest) error {
	rpc := server.New(sup, nil, logger, limits, "", fallbacks, nil, "", version)
	rpc.SetDiagnoseStateDir(stateDir)
	if shared != nil {
		rpc.SetRateLimiters(shared)
	}
	return func(ctx context.Context, req bridgecontrol.StartRequest) error {
		if sup == nil {
			return bridge.ErrSessionNotFound
		}
		if runtime.GOOS == "linux" {
			if err := checkDesktopWorkspace("/workspace", req.Directory); err != nil {
				return err
			}
		}
		ctx = auth.ContextWithClaims(ctx, &auth.BridgeClaims{ProjectID: req.ProjectID, RegisteredClaims: jwt.RegisteredClaims{Subject: req.UserID}})
		_, err := rpc.StartSession(ctx, &bridgev1.StartSessionRequest{SessionId: req.SessionID, ProjectId: req.ProjectID, RepoPath: req.Directory, Provider: req.Provider})
		return err
	}
}

// newRemoteStopFunc goes through the same local RPC authorization and rate
// limits as CLI stops. Project scope is derived from the local session.
func newRemoteStopFunc(sup *bridge.Supervisor, logger *slog.Logger, version string, limits server.RateLimitConfig, fallbacks map[string][]string, shared *server.RateLimiters) func(context.Context, bridgecontrol.StopRequest) error {
	rpc := server.New(sup, nil, logger, limits, "", fallbacks, nil, "", version)
	if shared != nil {
		rpc.SetRateLimiters(shared)
	}
	return func(ctx context.Context, req bridgecontrol.StopRequest) error {
		if sup == nil {
			return bridge.ErrSessionNotFound
		}
		info, err := sup.Get(req.SessionID)
		if err != nil {
			if errors.Is(err, bridge.ErrSessionNotFound) {
				return status.Error(codes.NotFound, "session not found")
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		ctx = auth.ContextWithClaims(ctx, &auth.BridgeClaims{ProjectID: info.ProjectID, RegisteredClaims: jwt.RegisteredClaims{Subject: req.UserID}})
		_, err = rpc.StopSession(ctx, &bridgev1.StopSessionRequest{SessionId: req.SessionID})
		return err
	}
}
