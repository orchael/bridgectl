package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/auth"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/bridgecontrol"
	"github.com/orchael/bridgectl/internal/reposetup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestStartSessionRejectsOptionalMismatchedBridgeOrigin(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bridge-enrollment.json"), []byte(`{"bridge_url":"https://one.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	registry := bridge.NewRegistry()
	if err := registry.Register(&serverTestProvider{id: "cat", version: "1"}); err != nil {
		t.Fatal(err)
	}
	supervisor := bridge.NewSupervisor(registry, bridge.DefaultPolicy(), 1024, time.Minute)
	defer supervisor.Close()
	s := New(supervisor, registry, nil, RateLimitConfig{}, "test", nil, nil, "", "")
	s.SetDiagnoseStateDir(dir)
	ctx := auth.ContextWithClaims(context.Background(), &auth.BridgeClaims{ProjectID: "project"})
	_, err := s.StartSession(ctx, &bridgev1.StartSessionRequest{ProjectId: "project", SessionId: uuid.NewString(), RepoPath: t.TempDir(), Provider: "cat", ExpectedBridgeUrl: "https://two.example"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("optional origin mismatch = %v", err)
	}
}

func TestCompareBridgeOriginsAcceptsDefaultHTTPSPort(t *testing.T) {
	if err := compareBridgeOrigins("https://BRIDGE.example:443", "https://bridge.example/"); err != nil {
		t.Fatal(err)
	}
	if err := compareBridgeOrigins("https://bridge.example:8443", "https://bridge.example"); err == nil {
		t.Fatal("accepted different ports")
	}
}

func TestStartSessionEnforcesHostBridgePolicyWithSetupDisabled(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".bridgectl.yaml"), []byte("version: 1\nbridge:\n  required: true\n  url: https://bridge.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	registry := bridge.NewRegistry()
	if err := registry.Register(&serverTestProvider{id: "cat", version: "1"}); err != nil {
		t.Fatal(err)
	}
	setup := reposetup.NewCoordinator(reposetup.Options{Enabled: false})
	supervisor := bridge.NewSupervisor(registry, bridge.DefaultPolicy(), 1024, time.Minute, bridge.WithRepoSetupRunner(setup))
	defer supervisor.Close()
	s := New(supervisor, registry, nil, RateLimitConfig{}, "test", nil, nil, "", "")
	s.SetDiagnoseStateDir(t.TempDir())
	ctx := auth.ContextWithClaims(context.Background(), &auth.BridgeClaims{ProjectID: "project"})
	_, err := s.StartSession(ctx, &bridgev1.StartSessionRequest{ProjectId: "project", SessionId: uuid.NewString(), RepoPath: repo, Provider: "cat"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("disabled setup bypassed required Bridge: %v", err)
	}
}

func TestRequireBridgeControlUsesExecutionHostState(t *testing.T) {
	dir := t.TempDir()
	s := &BridgeServer{diagnoseStateDir: dir}
	if err := s.requireBridgeControl(); err == nil {
		t.Fatal("missing execution-host control state was accepted")
	}
	metadata := []byte(`{"installation_id":"machine-a","control_endpoint":"wss://bridge.example/control","bridge_url":"https://bridge.example"}`)
	if err := os.WriteFile(filepath.Join(dir, "bridge-enrollment.json"), metadata, 0o600); err != nil {
		t.Fatal(err)
	}
	statusPath := filepath.Join(dir, bridgecontrol.StatusFileName)
	connected := bridgecontrol.Status{State: bridgecontrol.StateConnected, InstallationID: "machine-a", UpdatedAt: time.Now()}
	if err := bridgecontrol.WriteStatus(statusPath, connected); err != nil {
		t.Fatal(err)
	}
	if err := s.requireBridgeControl(); err != nil {
		t.Fatalf("connected execution host: %v", err)
	}
	if err := s.requireBridgeControl("https://bridge.example/"); err != nil {
		t.Fatalf("matching Bridge origin: %v", err)
	}
	if err := s.requireBridgeControl("https://other.example"); err == nil {
		t.Fatal("wrong Bridge origin was accepted")
	}
	connected.InstallationID = "other-machine"
	if err := bridgecontrol.WriteStatus(statusPath, connected); err != nil {
		t.Fatal(err)
	}
	if err := s.requireBridgeControl(); err == nil {
		t.Fatal("wrong installation was accepted")
	}
	connected.InstallationID = "machine-a"
	connected.UpdatedAt = time.Now().Add(-bridgecontrol.StatusStaleAfter - time.Second)
	if err := bridgecontrol.WriteStatus(statusPath, connected); err != nil {
		t.Fatal(err)
	}
	if err := s.requireBridgeControl(); err == nil {
		t.Fatal("stale control heartbeat was accepted")
	}
}

type bridgeSetupFunc func(context.Context, string, []string) ([]string, error)

func (f bridgeSetupFunc) Prepare(ctx context.Context, repo string, env []string) ([]string, error) {
	return f(ctx, repo, env)
}

func TestStartSessionRechecksBridgeAfterSetup(t *testing.T) {
	for _, change := range []string{"disconnect", "switch origin", "switch origin optional"} {
		t.Run(change, func(t *testing.T) {
			stateDir := t.TempDir()
			metadata := []byte(`{"installation_id":"machine-a","control_endpoint":"wss://bridge.example/control","bridge_url":"https://bridge.example"}`)
			if err := os.WriteFile(filepath.Join(stateDir, "bridge-enrollment.json"), metadata, 0o600); err != nil {
				t.Fatal(err)
			}
			statusPath := filepath.Join(stateDir, bridgecontrol.StatusFileName)
			connected := bridgecontrol.Status{State: bridgecontrol.StateConnected, InstallationID: "machine-a", UpdatedAt: time.Now()}
			if err := bridgecontrol.WriteStatus(statusPath, connected); err != nil {
				t.Fatal(err)
			}
			setup := bridgeSetupFunc(func(_ context.Context, _ string, env []string) ([]string, error) {
				if change == "disconnect" {
					disconnected := connected
					disconnected.State = bridgecontrol.StateDisconnected
					return env, bridgecontrol.WriteStatus(statusPath, disconnected)
				}
				other := []byte(`{"installation_id":"machine-b","control_endpoint":"wss://other.example/control","bridge_url":"https://other.example"}`)
				if err := os.WriteFile(filepath.Join(stateDir, "bridge-enrollment.json"), other, 0o600); err != nil {
					return nil, err
				}
				connected.InstallationID = "machine-b"
				return env, bridgecontrol.WriteStatus(statusPath, connected)
			})
			registry := bridge.NewRegistry()
			if err := registry.Register(&serverTestProvider{id: "cat", version: "1"}); err != nil {
				t.Fatal(err)
			}
			supervisor := bridge.NewSupervisor(registry, bridge.DefaultPolicy(), 1024, time.Minute, bridge.WithRepoSetupRunner(setup))
			defer supervisor.Close()
			s := New(supervisor, registry, nil, RateLimitConfig{}, "test", nil, nil, "", "")
			s.SetDiagnoseStateDir(stateDir)
			ctx := auth.ContextWithClaims(context.Background(), &auth.BridgeClaims{ProjectID: "project"})
			_, err := s.StartSession(ctx, &bridgev1.StartSessionRequest{ProjectId: "project", SessionId: uuid.NewString(), RepoPath: t.TempDir(), Provider: "cat", RequireBridgeControl: change != "switch origin optional", ExpectedBridgeUrl: "https://bridge.example"})
			if status.Code(err) != codes.FailedPrecondition {
				t.Fatalf("Bridge %s during setup: %v", change, err)
			}
		})
	}
}
