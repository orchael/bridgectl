package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/localserver"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestManagedAutoStartAvailable(t *testing.T) {
	tests := []struct {
		name, unitState string
		want            bool
	}{
		{"enabled inactive", "LoadState=loaded\nActiveState=inactive\nUnitFileState=enabled\n", true},
		{"active disabled", "LoadState=loaded\nActiveState=active\nUnitFileState=disabled\n", true},
		{"disabled inactive", "LoadState=loaded\nActiveState=inactive\nUnitFileState=disabled\n", false},
		{"masked", "LoadState=masked\nActiveState=inactive\nUnitFileState=masked\n", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			oldOS, oldCommand := currentGOOS, serverServiceCommand
			currentGOOS = "linux"
			t.Setenv("BRIDGECTL_STATE_DIR", "")
			t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
			serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
				if args[2] == "bridgectl.service" {
					return []byte(tc.unitState), nil
				}
				return []byte("LoadState=not-found\nActiveState=inactive\nUnitFileState=\n"), nil
			}
			got, err := managedAutoStartAvailable()
			if err != nil || got != tc.want {
				t.Fatalf("managedAutoStartAvailable() = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestEnsureServerWithoutUserBus(t *testing.T) {
	for _, existing := range []bool{true, false} {
		name := "starts direct"
		if existing {
			name = "uses existing direct"
		}
		t.Run(name, func(t *testing.T) {
			oldOS, oldCommand, oldDiscover, oldDirect, oldSleep, oldSecure := currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartDirectCommand, autoStartSleep, autoStartSecureDiscoveryError
			currentGOOS = "linux"
			t.Setenv("BRIDGECTL_STATE_DIR", "")
			t.Cleanup(func() {
				currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartDirectCommand, autoStartSleep, autoStartSecureDiscoveryError = oldOS, oldCommand, oldDiscover, oldDirect, oldSleep, oldSecure
			})
			autoStartSecureDiscoveryError = func(error) error { return nil }
			serverServiceCommand = func(time.Duration, string, ...string) ([]byte, error) {
				return []byte("Failed to connect to bus: No medium found"), errors.New("exit status 1")
			}
			started := false
			autoStartDirectCommand = func(string) *exec.Cmd {
				started = true
				return exec.Command("true")
			}
			autoStartSleep = func(time.Duration) {}
			probes := 0
			autoStartDiscoverTarget = func(string, time.Time) (string, error) {
				probes++
				if existing || probes > 1 {
					return "local-server", nil
				}
				return "", errors.New("no server")
			}
			if err := ensureServer(); err != nil || started == existing {
				t.Fatalf("ensureServer() = %v; direct start = %v, existing = %v", err, started, existing)
			}
		})
	}
}

func TestEnsureServerStartsEnabledService(t *testing.T) {
	oldOS, oldCommand, oldDiscover, oldReadPID, oldSleep, oldRunning := currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartSleep, systemdServerRunning
	currentGOOS = "linux"
	t.Setenv("BRIDGECTL_STATE_DIR", "")
	t.Cleanup(func() {
		currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartSleep, systemdServerRunning = oldOS, oldCommand, oldDiscover, oldReadPID, oldSleep, oldRunning
	})
	systemdServerRunning = func(string) bool { return false }
	autoStartReadServerPID = func() int { return 0 }
	autoStartSleep = func(time.Duration) {}
	probes := 0
	autoStartDiscoverTarget = func(string, time.Time) (string, error) {
		probes++
		if probes == 1 {
			return "", errors.New("no server")
		}
		return "local-server", nil
	}
	started := false
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] == "show" {
			if args[2] == "bridgectl.service" {
				return []byte("LoadState=loaded\nActiveState=inactive\nUnitFileState=enabled\nFragmentPath=/usr/lib/systemd/user/bridgectl.service\n"), nil
			}
			return []byte("LoadState=masked\nActiveState=inactive\nUnitFileState=masked\n"), nil
		}
		if strings.Join(args, " ") != "--user start bridgectl.service" {
			t.Fatalf("unexpected service command: %v", args)
		}
		started = true
		return nil, nil
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStdout := os.Stdout
	os.Stdout = writer
	t.Cleanup(func() { os.Stdout = oldStdout; _ = reader.Close(); _ = writer.Close() })
	if err := ensureServer(); err != nil || !started {
		t.Fatalf("ensureServer() error = %v, started = %v", err, started)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	if err != nil || len(output) != 0 {
		t.Fatalf("session stdout = %q, err = %v", output, err)
	}
}

func TestEnsureServerWaitsForManagedProcessStartingConcurrently(t *testing.T) {
	oldOS, oldCommand, oldDiscover, oldReadPID, oldServiceForPID, oldSleep := currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartServiceForPID, autoStartSleep
	currentGOOS = "linux"
	t.Setenv("BRIDGECTL_STATE_DIR", "")
	t.Cleanup(func() {
		currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartServiceForPID, autoStartSleep = oldOS, oldCommand, oldDiscover, oldReadPID, oldServiceForPID, oldSleep
	})
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] != "show" {
			t.Fatalf("must not start a second service: %v", args)
		}
		return []byte("LoadState=loaded\nActiveState=activating\nUnitFileState=enabled\n"), nil
	}
	autoStartReadServerPID = os.Getpid
	autoStartServiceForPID = func(context.Context, int) (serverService, error) {
		return serverService{kind: "systemd", name: "bridgectl.service"}, nil
	}
	autoStartSleep = func(time.Duration) {}
	probes := 0
	autoStartDiscoverTarget = func(string, time.Time) (string, error) {
		probes++
		if probes > 1 {
			return "local-server", nil
		}
		return "", errors.New("no server")
	}
	if err := ensureServer(); err != nil {
		t.Fatalf("ensureServer() = %v", err)
	}
}

func TestEnsureServerPreservesManagedSecureCredentialError(t *testing.T) {
	oldOS, oldCommand, oldDiscover, oldReadPID, oldServiceForPID, oldSleep, oldSecure := currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartServiceForPID, autoStartSleep, autoStartSecureDiscoveryError
	currentGOOS = "linux"
	t.Setenv("BRIDGECTL_STATE_DIR", "")
	t.Cleanup(func() {
		currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartServiceForPID, autoStartSleep, autoStartSecureDiscoveryError = oldOS, oldCommand, oldDiscover, oldReadPID, oldServiceForPID, oldSleep, oldSecure
	})
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] != "show" {
			t.Fatalf("must not restart a running service: %v", args)
		}
		return []byte("LoadState=loaded\nActiveState=active\nUnitFileState=enabled\n"), nil
	}
	autoStartReadServerPID = os.Getpid
	autoStartServiceForPID = func(context.Context, int) (serverService, error) {
		return serverService{kind: "systemd", name: "bridgectl.service"}, nil
	}
	autoStartDiscoverTarget = func(string, time.Time) (string, error) { return "", errors.New("no server") }
	autoStartSleep = func(time.Duration) {}
	autoStartSecureDiscoveryError = func(error) error { return errors.New("local-client certificate expired") }
	if err := ensureServer(); err == nil || !strings.Contains(err.Error(), "local-client certificate expired") {
		t.Fatalf("ensureServer() error = %v", err)
	}
}

func TestEnsureServerDistinguishesStalePIDFromLiveDirectServer(t *testing.T) {
	for _, listening := range []bool{false, true} {
		name := "stale PID"
		if listening {
			name = "live direct server"
		}
		t.Run(name, func(t *testing.T) {
			oldOS, oldCommand, oldDiscover, oldReadPID, oldServiceForPID, oldListening, oldSleep, oldRunning := currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartServiceForPID, autoStartServerListening, autoStartSleep, systemdServerRunning
			currentGOOS = "linux"
			t.Setenv("BRIDGECTL_STATE_DIR", "")
			t.Cleanup(func() {
				currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartServiceForPID, autoStartServerListening, autoStartSleep, systemdServerRunning = oldOS, oldCommand, oldDiscover, oldReadPID, oldServiceForPID, oldListening, oldSleep, oldRunning
			})
			autoStartReadServerPID = os.Getpid // A live process unrelated to the server.
			autoStartServiceForPID = func(context.Context, int) (serverService, error) { return serverService{}, nil }
			autoStartServerListening = func(string) bool { return listening }
			autoStartSleep = func(time.Duration) {}
			systemdServerRunning = func(string) bool { return false }
			probes := 0
			autoStartDiscoverTarget = func(string, time.Time) (string, error) {
				probes++
				if probes > 1 {
					return "local-server", nil
				}
				return "", errors.New("no server")
			}
			started := false
			serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
				if args[1] == "show" {
					if args[2] == "bridgectl.service" {
						return []byte("LoadState=loaded\nActiveState=inactive\nUnitFileState=enabled\n"), nil
					}
					return []byte("LoadState=masked\nActiveState=inactive\nUnitFileState=masked\n"), nil
				}
				started = true
				return nil, nil
			}
			err := ensureServer()
			if listening && (err == nil || started) {
				t.Fatalf("live direct server: err=%v, started=%v", err, started)
			}
			if !listening && (err != nil || !started) {
				t.Fatalf("stale PID: err=%v, started=%v", err, started)
			}
		})
	}
}

func TestEnsureServerRejectsDirectServerWhenServiceEnabled(t *testing.T) {
	oldOS, oldCommand, oldDiscover, oldReadPID, oldServiceForPID := currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartServiceForPID
	currentGOOS = "linux"
	t.Setenv("BRIDGECTL_STATE_DIR", "")
	t.Cleanup(func() {
		currentGOOS, serverServiceCommand, autoStartDiscoverTarget, autoStartReadServerPID, autoStartServiceForPID = oldOS, oldCommand, oldDiscover, oldReadPID, oldServiceForPID
	})
	autoStartReadServerPID = func() int { return 123 }
	autoStartDiscoverTarget = func(string, time.Time) (string, error) { return "local-server", nil }
	autoStartServiceForPID = func(context.Context, int) (serverService, error) { return serverService{}, nil }
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] != "show" {
			t.Fatalf("unexpected service command: %v", args)
		}
		return []byte("LoadState=loaded\nActiveState=inactive\nUnitFileState=enabled\n"), nil
	}
	if err := ensureServer(); err == nil || !strings.Contains(err.Error(), "direct bridgectl server") {
		t.Fatalf("ensureServer() error = %v", err)
	}
}

func TestLocalServerStartCommandUsesDirectModeAndIsolatedState(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	t.Setenv(envClientPass, "test-secret")
	t.Setenv(envEnrollKey, "test-secret")
	cmd := localServerStartCommand("/tmp/bridgectl-test")
	if got := strings.Join(cmd.Args, " "); got != "/tmp/bridgectl-test server start --direct" {
		t.Fatalf("automatic server command = %q", got)
	}
	joinedEnv := "\n" + strings.Join(cmd.Env, "\n") + "\n"
	if !strings.Contains(joinedEnv, "\nBRIDGECTL_STATE_DIR="+stateDir+"\n") {
		t.Fatal("automatic server command lost the isolated state directory")
	}
	if strings.Contains(joinedEnv, "\n"+envClientPass+"=") || strings.Contains(joinedEnv, "\n"+envEnrollKey+"=") {
		t.Fatal("automatic server command retained machine credentials")
	}
}

func TestFormatStartSessionError_SetupCommandFailed(t *testing.T) {
	grpcErr := status.Errorf(codes.FailedPrecondition,
		"start session: repo setup failed: command failed: exit status 254; output: line one\nline two\nline three")

	got := formatStartSessionError(grpcErr)
	msg := got.Error()

	if !strings.HasPrefix(msg, "repo setup failed") {
		t.Fatalf("expected prefix 'repo setup failed', got: %s", msg)
	}
	if !strings.Contains(msg, "exit status 254") {
		t.Fatalf("expected exit status, got: %s", msg)
	}
	if !strings.Contains(msg, "    line one") {
		t.Fatalf("expected indented output, got: %s", msg)
	}
	if strings.Contains(msg, "rpc error") {
		t.Fatalf("should not contain gRPC framing, got: %s", msg)
	}
	if strings.Count(msg, "start session") > 0 {
		t.Fatalf("should not contain 'start session', got: %s", msg)
	}
}

func TestFormatStartSessionError_SetupTimeout(t *testing.T) {
	grpcErr := status.Errorf(codes.FailedPrecondition,
		"start session: repo setup failed: setup timed out after 2m0s")

	got := formatStartSessionError(grpcErr)
	msg := got.Error()

	if !strings.Contains(msg, "setup timed out after 2m0s") {
		t.Fatalf("expected timeout message, got: %s", msg)
	}
}

func TestFormatStartSessionError_NonSetupError(t *testing.T) {
	grpcErr := status.Errorf(codes.Unavailable, "provider unavailable")
	got := formatStartSessionError(grpcErr)
	msg := got.Error()

	if !strings.Contains(msg, "start session") {
		t.Fatalf("non-setup errors should keep 'start session' prefix, got: %s", msg)
	}
	if !strings.Contains(msg, "provider unavailable") {
		t.Fatalf("should preserve original message, got: %s", msg)
	}
}

func TestFormatStartSessionError_NonGRPC(t *testing.T) {
	plainErr := errors.New("connection refused")
	got := formatStartSessionError(plainErr)
	msg := got.Error()

	if !strings.HasPrefix(msg, "start session:") {
		t.Fatalf("non-gRPC errors should keep prefix, got: %s", msg)
	}
}

func TestCodexAuthExpiredError(t *testing.T) {
	err := codexAuthExpiredError("codex", `{"code":"token_expired","message":"Provided authentication token is expired."}`)
	if err == nil {
		t.Fatal("expected expired auth error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "account auth is expired") {
		t.Fatalf("message should mention account auth expiry, got: %s", msg)
	}
	if !strings.Contains(msg, "auth.json") {
		t.Fatalf("message should mention auth.json refresh, got: %s", msg)
	}
	if !strings.Contains(msg, "reload credentials") || strings.Contains(msg, "remove CODEX_AUTH") {
		t.Fatalf("message should explain rotation of cached credentials, got: %s", msg)
	}
}

func TestReusedSessionReplayDoesNotTriggerAuthExpiry(t *testing.T) {
	var tail strings.Builder
	replay := &bridgev1.AttachSessionEvent{Replay: true, Payload: []byte("token_")}
	if err := codexAttachOutputAuthExpiredError("codex", &tail, replay, true); err != nil {
		t.Fatal(err)
	}
	live := &bridgev1.AttachSessionEvent{Payload: []byte("expired")}
	if err := codexAttachOutputAuthExpiredError("codex", &tail, live, true); err != nil {
		t.Fatalf("replay contaminated live tail: %v", err)
	}
	if tail.String() != "expired" {
		t.Fatalf("live tail = %q", tail.String())
	}
	replay.Payload = []byte("token_expired")
	if err := codexAttachOutputAuthExpiredError("codex", &tail, replay, true); err != nil {
		t.Fatalf("historical auth error aborted resume: %v", err)
	}
	if err := codexAttachOutputAuthExpiredError("codex", &tail, replay, false); err == nil {
		t.Fatal("new session replay auth error was ignored")
	}
}

func TestCodexAuthExpiredErrorNonCodex(t *testing.T) {
	if err := codexAuthExpiredError("claude", "token_expired"); err != nil {
		t.Fatalf("non-codex provider should not get codex auth error: %v", err)
	}
}

func TestSecureServerDiscoveryError(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	if err := os.WriteFile(filepath.Join(stateDir, "server.mode"), []byte(string(localserver.ModeSecure)+"\n"), 0o644); err != nil {
		t.Fatalf("write server.mode: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "server.addr"), []byte("100.64.0.1:9445\n"), 0o644); err != nil {
		t.Fatalf("write server.addr: %v", err)
	}

	_, probeErr := localserver.ProbeTarget(stateDir, time.Time{})
	err := secureServerDiscoveryError(probeErr)
	if err == nil {
		t.Fatal("expected secure discovery error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "100.64.0.1:9445") {
		t.Fatalf("message should include recorded addr, got: %s", msg)
	}
	if strings.Contains(msg, "5s") {
		t.Fatalf("message should not be generic 5s timeout, got: %s", msg)
	}
	if !strings.Contains(msg, "ca bundle") {
		t.Fatalf("message should include the probe failure, got: %s", msg)
	}
}

func TestSecureServerDiscoveryErrorTimeoutDoesNotBlameCredentials(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	for name, content := range map[string]string{"server.mode": string(localserver.ModeSecure), "server.addr": "[::1]:9445"} {
		if err := os.WriteFile(filepath.Join(stateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	err := secureServerDiscoveryError(localserver.ErrHealthTimeout)
	if err == nil || !strings.Contains(err.Error(), "overloaded") || strings.Contains(err.Error(), "credentials") {
		t.Fatalf("timeout error = %v", err)
	}
}

func TestWaitForAutoStartedServerSharesOneDeadline(t *testing.T) {
	oldDiscover, oldSecure, oldSleep, oldLimit := autoStartDiscoverTarget, autoStartSecureDiscoveryError, autoStartSleep, autoStartWaitLimit
	t.Cleanup(func() {
		autoStartDiscoverTarget, autoStartSecureDiscoveryError, autoStartSleep, autoStartWaitLimit = oldDiscover, oldSecure, oldSleep, oldLimit
	})
	autoStartSleep = func(time.Duration) {}
	autoStartSecureDiscoveryError = func(error) error { return nil }
	autoStartWaitLimit = 300 * time.Millisecond
	latest := time.Now().Add(5 * time.Second)
	probes := 0
	autoStartDiscoverTarget = func(_ string, deadline time.Time) (string, error) {
		probes++
		if deadline.IsZero() || deadline.After(latest) {
			t.Fatalf("probe deadline = %v, want the wait limit", deadline)
		}
		time.Sleep(time.Until(deadline)) // A slow probe that uses all it is given.
		return "", errors.New("no server")
	}
	err := waitForAutoStartedServer()
	if err == nil || !strings.Contains(err.Error(), "did not start within") {
		t.Fatalf("waitForAutoStartedServer() = %v", err)
	}
	if probes != 1 {
		t.Fatalf("probes = %d, want no attempts after the deadline", probes)
	}
}

// The final probe is cut short by the wait limit; the certificate error from the
// first one must survive into the message, without another probe.
func TestWaitForAutoStartedServerKeepsProbeCause(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	for name, content := range map[string]string{"server.mode": string(localserver.ModeSecure), "server.addr": "[::1]:9445"} {
		if err := os.WriteFile(filepath.Join(stateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldDiscover, oldSleep, oldLimit := autoStartDiscoverTarget, autoStartSleep, autoStartWaitLimit
	t.Cleanup(func() { autoStartDiscoverTarget, autoStartSleep, autoStartWaitLimit = oldDiscover, oldSleep, oldLimit })
	autoStartSleep = func(time.Duration) {}
	autoStartWaitLimit = time.Second
	probes := 0
	autoStartDiscoverTarget = func(_ string, deadline time.Time) (string, error) {
		probes++
		if probes == 1 {
			return "", errors.New("certificate is not valid for server")
		}
		time.Sleep(time.Until(deadline))
		return "", localserver.ErrHealthTimeout
	}
	err := waitForAutoStartedServer()
	if err == nil || !strings.Contains(err.Error(), "certificate is not valid for server") || probes != 2 {
		t.Fatalf("waitForAutoStartedServer() = %v after %d probes", err, probes)
	}
}

func TestCodexPresetAuthExpiry(t *testing.T) {
	for _, id := range []string{"codex-review", "codex-edit"} {
		var tail strings.Builder
		if err := codexOutputAuthExpiredError(id, &tail, []byte("token_expired")); err == nil {
			t.Errorf("%s: expected expired authentication error", id)
		}
	}
}
