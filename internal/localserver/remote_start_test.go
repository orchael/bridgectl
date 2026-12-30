package localserver

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/google/uuid"
	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/bridgecontrol"
	"github.com/orchael/bridgectl/internal/server"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRemoteStartUsesSessionRPCOnIsolatedServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "project")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "bridge.yaml")
	if err := os.WriteFile(config, []byte("providers:\n  testprovider:\n    binary: cat\n    startup_probe: none\n"), 0600); err != nil {
		t.Fatal(err)
	}
	srv, err := Start(Config{StateDir: t.TempDir(), ConfigPath: config, Logger: testLogger()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	start := newRemoteStartFunc(srv.supervisor, srv.stateDir, testLogger(), "test", server.RateLimitConfig{}, nil, nil)
	id := uuid.NewString()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := start(ctx, bridgecontrol.StartRequest{SessionID: id, Directory: repo, Provider: "testprovider", ProjectID: "project"}); err != nil {
		t.Fatalf("start: %v", err)
	}
	info, err := srv.supervisor.Get(id)
	if err != nil || info.SessionID != id {
		t.Fatalf("session missing: %+v %v", info, err)
	}
	stop := newRemoteStopFunc(srv.supervisor, testLogger(), "test", server.RateLimitConfig{}, nil, nil)
	if code := status.Code(stop(ctx, bridgecontrol.StopRequest{SessionID: uuid.NewString(), UserID: uuid.NewString()})); code != codes.NotFound {
		t.Fatalf("missing remote stop code = %s, want NotFound", code)
	}
	if err := stop(ctx, bridgecontrol.StopRequest{SessionID: id, UserID: uuid.NewString()}); err != nil {
		t.Fatalf("remote stop: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".bridgectl.yaml"), []byte("version: 1\nbridge:\n  required: true\n  url: https://bridge.example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srv.stateDir, "bridge-enrollment.json"), []byte(`{"installation_id":"machine-a","control_endpoint":"wss://bridge.example/control","bridge_url":"https://bridge.example"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := bridgecontrol.WriteStatus(filepath.Join(srv.stateDir, bridgecontrol.StatusFileName), bridgecontrol.Status{State: bridgecontrol.StateConnected, InstallationID: "machine-a", UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	requiredID := uuid.NewString()
	if err := start(ctx, bridgecontrol.StartRequest{SessionID: requiredID, Directory: repo, Provider: "testprovider", ProjectID: "project"}); err != nil {
		t.Fatalf("required Bridge control launch: %v", err)
	}
	if err := srv.supervisor.Stop(requiredID, true); err != nil {
		t.Fatal(err)
	}

	limited := newRemoteStartFunc(srv.supervisor, srv.stateDir, testLogger(), "test", server.RateLimitConfig{StartSessionPerClientRPS: 0.0001, StartSessionPerClientBurst: 1}, nil, nil)
	firstUser, secondUser := uuid.NewString(), uuid.NewString()
	request := bridgecontrol.StartRequest{UserID: firstUser, SessionID: uuid.NewString(), Directory: filepath.Join(home, "missing"), Provider: "testprovider", ProjectID: "project-a"}
	if code := status.Code(limited(ctx, request)); code != codes.PermissionDenied {
		t.Fatalf("first user: %s", code)
	}
	request.ProjectID = "project-b"
	if code := status.Code(limited(ctx, request)); code != codes.ResourceExhausted {
		t.Fatalf("same user across projects: %s", code)
	}
	request.UserID, request.ProjectID = secondUser, "project-a"
	if code := status.Code(limited(ctx, request)); code != codes.PermissionDenied {
		t.Fatalf("second user in same project: %s", code)
	}

	global := server.RateLimitConfig{GlobalRPS: 0.0001, GlobalBurst: 1}
	shared := server.NewRateLimiters(global)
	localRPC := server.New(srv.supervisor, nil, testLogger(), global, "", nil, nil, "", "test")
	localRPC.SetRateLimiters(shared)
	_, _ = localRPC.StartSession(context.Background(), &bridgev1.StartSessionRequest{})
	remote := newRemoteStartFunc(srv.supervisor, srv.stateDir, testLogger(), "test", global, nil, shared)
	if code := status.Code(remote(ctx, request)); code != codes.ResourceExhausted {
		t.Fatalf("shared global budget: %s", code)
	}
}

func TestRemoteDesktopWorkspaceRequiresRealDirectory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux desktop policy")
	}
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if code := status.Code(checkDesktopWorkspace(workspace, workspace)); code != codes.PermissionDenied {
		t.Fatalf("missing directory: %s", code)
	}
	if err := os.Symlink(t.TempDir(), workspace); err != nil {
		t.Fatal(err)
	}
	if code := status.Code(checkDesktopWorkspace(workspace, workspace)); code != codes.PermissionDenied {
		t.Fatalf("redirected directory: %s", code)
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := checkDesktopWorkspace(dir, dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if code := status.Code(checkDesktopWorkspace(dir, dir)); code != codes.PermissionDenied {
		t.Fatalf("publicly writable directory: %s", code)
	}
}

func TestRemoteWorkspaceBoundaries(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux desktop policy")
	}
	parent := t.TempDir()
	root := filepath.Join(parent, "workspace")
	other := filepath.Join(parent, "workspace-other")
	target := t.TempDir()
	for _, path := range []string{other, filepath.Join(target, "repo")} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{root + "/", root + "/.", root + "//repo", parent + "/./workspace", target, target + "/repo"} {
		if code := status.Code(checkDesktopWorkspace(root, path)); code != codes.PermissionDenied {
			t.Fatalf("redirected root accepted %q: %s", path, code)
		}
	}
	if err := checkDesktopWorkspace(root, other); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	if code := status.Code(checkDesktopWorkspace(root, root+"/escape")); code != codes.PermissionDenied {
		t.Fatalf("escaped root: %s", code)
	}
	if err := os.Mkdir(filepath.Join(root, "repo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkDesktopWorkspace(root, root+"/./repo"); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink("workspace", alias); err != nil {
		t.Fatal(err)
	}
	indirect := filepath.Join(parent, "indirect")
	if err := os.Symlink(alias+"/escape", indirect); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{alias + "/escape", indirect} {
		if code := status.Code(checkDesktopWorkspace(root, path)); code != codes.PermissionDenied {
			t.Fatalf("workspace escape via %q: %s", path, code)
		}
	}
	for _, path := range []string{alias + "/repo", other} {
		if err := checkDesktopWorkspace(root, path); err != nil {
			t.Fatalf("valid path %q: %v", path, err)
		}
	}
	if err := os.Chmod(root, 0o777); err != nil {
		t.Fatal(err)
	}
	if code := status.Code(checkDesktopWorkspace(root, root+"/repo")); code != codes.PermissionDenied {
		t.Fatalf("publicly writable root: %s", code)
	}
}
