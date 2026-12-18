package localserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/orchael/bridgectl/internal/pki"
)

// privateStateDir returns an owner-only state directory, as bridgectl
// creates it; degraded mode refuses anything more permissive.
func privateStateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	return dir
}

// writeControlConfig writes a daemon config whose Bridge control client is
// valid but points at an endpoint nothing listens on, so control is active
// (started) without any network dependency.
func writeControlConfig(t *testing.T, stateDir string) string {
	t.Helper()
	credPath := filepath.Join(stateDir, "bridge-credentials.json")
	require.NoError(t, os.WriteFile(credPath, []byte(`{"control_credential":"`+testValidControlCredential+`"}`), 0o600))
	configPath := filepath.Join(t.TempDir(), "bridge.yaml")
	yaml := "control:\n  endpoint: wss://127.0.0.1:1/v1/control\n  credential_file: " + credPath + "\n"
	require.NoError(t, os.WriteFile(configPath, []byte(yaml), 0o600))
	return configPath
}

// unavailableStepCAConfig returns a secure-mode Config whose Step CA root
// file does not exist yet, so issuance fails until the test creates it.
func unavailableStepCAConfig(t *testing.T, stateDir, configPath string) (Config, string) {
	t.Helper()
	rootPath := filepath.Join(t.TempDir(), "step-ca-root.crt")
	passwordFile := filepath.Join(t.TempDir(), "provisioner.password")
	require.NoError(t, os.WriteFile(passwordFile, []byte("unused"), 0o600))
	return Config{
		StateDir:                      stateDir,
		ConfigPath:                    configPath,
		Logger:                        testLogger(),
		ListenAddr:                    "127.0.0.1:0",
		StepCAURL:                     "https://ca.example.internal:443",
		StepCARootPath:                rootPath,
		StepCAProvisioner:             "admin",
		StepCAProvisionerPasswordFile: passwordFile,
		DirectListenerRetryInterval:   20 * time.Millisecond,
	}, rootPath
}

func TestStart_StepCAUnavailableWithBridgeControl_StartsWithoutDirectListener(t *testing.T) {
	stateDir := privateStateDir(t)
	cfg, _ := unavailableStepCAConfig(t, stateDir, writeControlConfig(t, stateDir))
	cfg.DirectListenerRetryInterval = time.Hour // keep the status stable for assertions

	srv, err := Start(cfg)
	require.NoError(t, err, "Bridge control must keep the daemon up when Step CA is unavailable")

	assert.Equal(t, ModeLocal, DiscoverMode(stateDir), "local commands must use the unix socket")
	assert.Equal(t, "unix", srv.listener.Addr().Network())
	assert.Empty(t, srv.DirectAddr())

	st, err := ReadDirectListenerStatus(stateDir)
	require.NoError(t, err)
	assert.Equal(t, DirectListenerDegraded, st.State)
	assert.Equal(t, "127.0.0.1:0", st.Listen)
	assert.Contains(t, st.Reason, "step-ca-root")
	assert.True(t, st.Retrying)
	assert.False(t, st.Since.IsZero())

	info, err := os.Stat(DirectListenerStatusPath(stateDir))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	srv.Stop()
	_, err = ReadDirectListenerStatus(stateDir)
	assert.True(t, errors.Is(err, os.ErrNotExist), "Stop must remove the status file, got %v", err)
}

func TestStart_StepCAUnavailableWithoutBridgeControl_Fails(t *testing.T) {
	stateDir := privateStateDir(t)
	cfg, _ := unavailableStepCAConfig(t, stateDir, "")

	srv, err := Start(cfg)
	if err == nil {
		srv.Stop()
		t.Fatal("standalone direct-listener daemon must still fail when Step CA is unavailable")
	}
	assert.Contains(t, err.Error(), "ensure PKI")
	_, statErr := ReadDirectListenerStatus(stateDir)
	assert.True(t, errors.Is(statErr, os.ErrNotExist))
}

// lockedLog is a goroutine-safe log sink for asserting on daemon output.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func TestStart_StepCARecovers_DirectListenerStarts(t *testing.T) {
	issued := stubStepCAIssuer(t)
	stateDir := privateStateDir(t)
	cfg, rootPath := unavailableStepCAConfig(t, stateDir, writeControlConfig(t, stateDir))
	// The daemon's default level is WARN: the recovery must be visible there,
	// not only the outage that preceded it.
	logs := &lockedLog{}
	cfg.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn}))

	srv, err := Start(cfg)
	require.NoError(t, err)
	defer srv.Stop()
	require.Empty(t, srv.DirectAddr())

	// Step CA comes back: the root becomes available and issuance succeeds.
	require.NoError(t, os.WriteFile(rootPath, stepCARootPEM(t), 0o644))

	require.Eventually(t, func() bool { return srv.DirectAddr() != "" }, 5*time.Second, 10*time.Millisecond,
		"direct listener must start once Step CA recovers")
	// DirectAddr is published before the status file and the recovery log
	// line are written, so wait for each of them independently.
	require.Eventually(t, func() bool {
		st, err := ReadDirectListenerStatus(stateDir)
		return err == nil && st.State == DirectListenerActive
	}, 5*time.Second, 10*time.Millisecond, "status must record the recovery")
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "Step CA recovered: server certificate issued and direct listener started")
	}, 5*time.Second, 10*time.Millisecond, "recovery must be logged at WARN")

	st, err := ReadDirectListenerStatus(stateDir)
	require.NoError(t, err)
	assert.False(t, st.Retrying)
	assert.Empty(t, st.Reason)
	assert.Equal(t, srv.DirectAddr(), st.Listen, "status must record the bound address, not the configured :0")

	// Local discovery keeps using the unix socket for this daemon's life.
	assert.Equal(t, ModeLocal, DiscoverMode(stateDir))

	out := logs.String()
	assert.Contains(t, out, "Step CA unavailable; starting without the direct listener")
	assert.Contains(t, out, "expires=")
	assert.False(t, strings.Contains(out, "before startup"), "retry logs must not claim to run before startup:\n%s", out)

	srv.Stop()
	assert.Positive(t, *issued)
}

func TestCanDegradeDirectListener(t *testing.T) {
	step := &StepCAConfig{URL: "https://ca.example"}
	assert.True(t, canDegradeDirectListener(step, true))
	assert.False(t, canDegradeDirectListener(step, false))
	assert.False(t, canDegradeDirectListener(nil, true))
	assert.False(t, canDegradeDirectListener(&StepCAConfig{}, true))
}

func TestDirectListenerAction(t *testing.T) {
	assert.Empty(t, directListenerAction(errors.New("step ca down")))
	wrapped := fmt.Errorf("renew server cert (JWK fallback after mTLS failure): %w", errProvisionerPasswordRequired)
	assert.Contains(t, directListenerAction(wrapped), "step_ca.provisioner_password_file")
}

// TestRenewServerCertMaterialHonorsRetryContext guards the retry path: a
// freshness-driven renewal inside EnsurePKI must observe the bounded
// request context instead of replacing it with context.Background().
func TestRenewServerCertMaterialHonorsRetryContext(t *testing.T) {
	called := false
	oldJWK := requestCertJWKFn
	requestCertJWKFn = func(*StepCAConfig, []string, string, string, *slog.Logger) error {
		called = true
		return nil
	}
	t.Cleanup(func() { requestCertJWKFn = oldJWK })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	step := &StepCAConfig{URL: "https://ca.example", ProvisionerPasswordFile: "/pw", requestContext: ctx}
	err := RenewServerCertMaterial(&PKIMaterial{}, []string{"server"}, testLogger(), step, 0)
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, called, "a cancelled retry must not reach Step CA")
}

// TestStart_ExplicitStepCACertUnavailableWithBridgeControl covers explicit
// TLS paths renewed through Step CA: the same outage must keep Bridge
// control running and recover the configured certificate in place.
func TestStart_ExplicitStepCACertUnavailableWithBridgeControl(t *testing.T) {
	stateDir := privateStateDir(t)
	tlsDir := filepath.Join(t.TempDir(), "external-tls")
	caCertPath, caKeyPath, err := pki.InitCA("external", tlsDir)
	require.NoError(t, err)
	caCert, caKey, err := pki.LoadCA(caCertPath, caKeyPath)
	require.NoError(t, err)
	serverCertPath, serverKeyPath, err := pki.IssueCert(caCert, caKey, pki.CertTypeServer, "bridge-host", []string{"bridge-host", "127.0.0.1"}, tlsDir, time.Nanosecond)
	require.NoError(t, err)
	time.Sleep(10 * time.Millisecond) // let the explicit certificate expire

	var caUp atomic.Bool
	oldMTLS := renewCertMTLSFn
	renewCertMTLSFn = func(*StepCAConfig, string, string, *slog.Logger) error { return assert.AnError }
	oldJWK := requestCertJWKFn
	requestCertJWKFn = func(_ *StepCAConfig, sans []string, certPath, keyPath string, _ *slog.Logger) error {
		if !caUp.Load() {
			return errors.New("step ca unreachable")
		}
		issuedCert, issuedKey, err := pki.IssueCert(caCert, caKey, pki.CertTypeServer, "replacement", sans, t.TempDir(), 0)
		if err != nil {
			return err
		}
		for src, dst := range map[string]string{issuedCert: certPath, issuedKey: keyPath} {
			data, err := os.ReadFile(src)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dst, data, 0o600); err != nil {
				return err
			}
		}
		return nil
	}
	t.Cleanup(func() {
		renewCertMTLSFn = oldMTLS
		requestCertJWKFn = oldJWK
	})

	passwordFile := filepath.Join(t.TempDir(), "step-password")
	require.NoError(t, os.WriteFile(passwordFile, []byte("unused"), 0o600))
	logs := &lockedLog{}
	srv, err := Start(Config{
		StateDir:                      stateDir,
		ConfigPath:                    writeControlConfig(t, stateDir),
		Logger:                        slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
		ListenAddr:                    "127.0.0.1:0",
		CABundlePath:                  caCertPath,
		TLSCertPath:                   serverCertPath,
		TLSKeyPath:                    serverKeyPath,
		StepCAURL:                     "https://ca.example.internal",
		StepCARootPath:                caCertPath,
		StepCAProvisioner:             "admin",
		StepCAProvisionerPasswordFile: passwordFile,
		DirectListenerRetryInterval:   20 * time.Millisecond,
	})
	require.NoError(t, err, "Bridge control must keep the daemon up when Step CA cannot renew an explicit certificate")
	defer srv.Stop()
	assert.Equal(t, ModeLocal, DiscoverMode(stateDir))
	st, err := ReadDirectListenerStatus(stateDir)
	require.NoError(t, err)
	assert.Equal(t, DirectListenerDegraded, st.State)

	caUp.Store(true)
	require.Eventually(t, func() bool { return srv.DirectAddr() != "" }, 5*time.Second, 10*time.Millisecond,
		"explicit certificate must be renewed and the direct listener started once Step CA recovers")
	_, notAfter, err := ServerCertExpiry(serverCertPath)
	require.NoError(t, err)
	assert.Greater(t, time.Until(notAfter), 24*time.Hour, "the configured certificate path must hold the renewed cert")
	assert.Contains(t, logs.String(), "explicit TLS certificate has expired, renewing before serving")
	assert.NotContains(t, logs.String(), "before startup", "explicit-certificate retries must not claim to run before startup")
}

func TestStart_DegradedFallbackSocketIsOwnerOnly(t *testing.T) {
	stateDir := privateStateDir(t)
	cfg, _ := unavailableStepCAConfig(t, stateDir, writeControlConfig(t, stateDir))
	cfg.DirectListenerRetryInterval = time.Hour

	srv, err := Start(cfg)
	require.NoError(t, err)
	defer srv.Stop()

	info, err := os.Stat(filepath.Join(stateDir, "server.sock"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the anonymous fallback socket must be owner-only")
}

// TestStart_PermissiveStateDirDoesNotDegrade guards the unauthenticated
// fallback: a state directory other users can traverse must not host it
// (another user could connect between bind and chmod), so startup fails as
// it did before degraded mode existed.
func TestStart_PermissiveStateDirDoesNotDegrade(t *testing.T) {
	stateDir := privateStateDir(t)
	cfg, _ := unavailableStepCAConfig(t, stateDir, writeControlConfig(t, stateDir))
	require.NoError(t, os.Chmod(stateDir, 0o755))
	t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

	srv, err := Start(cfg)
	if err == nil {
		srv.Stop()
		t.Fatal("a permissive state directory must not host the unauthenticated fallback socket")
	}
	assert.Contains(t, err.Error(), "ensure PKI")
	_, statErr := ReadDirectListenerStatus(stateDir)
	assert.True(t, errors.Is(statErr, os.ErrNotExist))
}

// TestStart_StalledStepCADegradesWithinStartupBudget guards login
// activation: a CA that accepts the request and never answers must not hold
// the local socket back past the CLI's auto-start wait.
func TestStart_StalledStepCADegradesWithinStartupBudget(t *testing.T) {
	orig := startupStepCATimeout
	startupStepCATimeout = 200 * time.Millisecond
	oldJWK := requestCertJWKFn
	requestCertJWKFn = func(stepCA *StepCAConfig, _ []string, _, _ string, _ *slog.Logger) error {
		if stepCA.requestContext == nil {
			// An unbounded request against a stalled CA: hold startup well
			// past the CLI's auto-start wait.
			time.Sleep(6 * time.Second)
			return errors.New("stalled Step CA")
		}
		<-stepCA.requestContext.Done()
		return stepCA.requestContext.Err()
	}
	t.Cleanup(func() {
		startupStepCATimeout = orig
		requestCertJWKFn = oldJWK
	})

	stateDir := privateStateDir(t)
	cfg, rootPath := unavailableStepCAConfig(t, stateDir, writeControlConfig(t, stateDir))
	cfg.DirectListenerRetryInterval = time.Hour
	require.NoError(t, os.WriteFile(rootPath, stepCARootPEM(t), 0o644))

	start := time.Now()
	srv, err := Start(cfg)
	require.NoError(t, err)
	defer srv.Stop()
	assert.Less(t, time.Since(start), 3*time.Second, "a stalled CA must not delay the local socket")
	assert.Equal(t, ModeLocal, DiscoverMode(stateDir))
	st, err := ReadDirectListenerStatus(stateDir)
	require.NoError(t, err)
	assert.Contains(t, st.Reason, "deadline exceeded")
}

func TestStateDirPrivate(t *testing.T) {
	for _, tc := range []struct {
		mode os.FileMode
		ok   bool
	}{{0o700, true}, {0o750, false}, {0o755, false}, {0o775, false}} {
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, tc.mode))
		err := stateDirPrivate(dir)
		assert.Equal(t, tc.ok, err == nil, "mode %04o: %v", tc.mode, err)
		_ = os.Chmod(dir, 0o700)
	}
	assert.Error(t, stateDirPrivate(filepath.Join(t.TempDir(), "missing")))
}

// TestStart_PasswordPromptDoesNotBlockDegradedStartup guards a JWK
// provisioner without a password file: bounded startup must fail fast
// instead of reading stdin, degrade, and wait for a restart.
func TestStart_PasswordPromptDoesNotBlockDegradedStartup(t *testing.T) {
	stateDir := privateStateDir(t)
	cfg, rootPath := unavailableStepCAConfig(t, stateDir, writeControlConfig(t, stateDir))
	cfg.StepCAProvisionerPasswordFile = ""
	require.NoError(t, os.WriteFile(rootPath, stepCARootPEM(t), 0o644))

	start := time.Now()
	srv, err := Start(cfg)
	require.NoError(t, err)
	defer srv.Stop()
	assert.Less(t, time.Since(start), 3*time.Second)

	st, err := ReadDirectListenerStatus(stateDir)
	require.NoError(t, err)
	assert.Equal(t, DirectListenerDegraded, st.State)
	assert.True(t, st.Retrying, "non-interactive retries are always safe")
	assert.Contains(t, st.Reason, "provisioner password required")
	assert.Contains(t, st.Action, "step_ca.provisioner_password_file", "the status must say what to configure, not just to restart")
}

func TestRequestCertJWKNonInteractiveWithoutPasswordFile(t *testing.T) {
	err := requestCertJWK(&StepCAConfig{URL: "https://ca.example", nonInteractive: true}, []string{"server"}, "", "", testLogger())
	require.ErrorIs(t, err, errProvisionerPasswordRequired)
}

// TestStart_ExistingCertRecoversWithoutPasswordFile guards mTLS recovery: an
// existing certificate can be renewed without a provisioner password, so a
// daemon with no password file must keep retrying and recover once Step CA
// accepts the renewal.
func TestStart_ExistingCertRecoversWithoutPasswordFile(t *testing.T) {
	stateDir := privateStateDir(t)
	tlsDir := filepath.Join(t.TempDir(), "external-tls")
	caCertPath, caKeyPath, err := pki.InitCA("external", tlsDir)
	require.NoError(t, err)
	caCert, caKey, err := pki.LoadCA(caCertPath, caKeyPath)
	require.NoError(t, err)
	serverCertPath, serverKeyPath, err := pki.IssueCert(caCert, caKey, pki.CertTypeServer, "bridge-host", []string{"bridge-host", "127.0.0.1"}, tlsDir, time.Nanosecond)
	require.NoError(t, err)
	time.Sleep(10 * time.Millisecond) // let the certificate expire

	var caUp atomic.Bool
	oldMTLS := renewCertMTLSFn
	renewCertMTLSFn = func(_ *StepCAConfig, certPath, keyPath string, _ *slog.Logger) error {
		if !caUp.Load() {
			return errors.New("step ca unreachable")
		}
		issuedCert, issuedKey, err := pki.IssueCert(caCert, caKey, pki.CertTypeServer, "renewed", []string{"bridge-host", "127.0.0.1"}, t.TempDir(), 0)
		if err != nil {
			return err
		}
		for src, dst := range map[string]string{issuedCert: certPath, issuedKey: keyPath} {
			data, err := os.ReadFile(src)
			if err != nil {
				return err
			}
			if err := os.WriteFile(dst, data, 0o600); err != nil {
				return err
			}
		}
		return nil
	}
	t.Cleanup(func() { renewCertMTLSFn = oldMTLS })

	srv, err := Start(Config{
		StateDir:                    stateDir,
		ConfigPath:                  writeControlConfig(t, stateDir),
		Logger:                      testLogger(),
		ListenAddr:                  "127.0.0.1:0",
		CABundlePath:                caCertPath,
		TLSCertPath:                 serverCertPath,
		TLSKeyPath:                  serverKeyPath,
		StepCAURL:                   "https://ca.example.internal",
		StepCARootPath:              caCertPath,
		StepCAProvisioner:           "admin",
		DirectListenerRetryInterval: 20 * time.Millisecond,
	})
	require.NoError(t, err)
	defer srv.Stop()
	st, err := ReadDirectListenerStatus(stateDir)
	require.NoError(t, err)
	assert.True(t, st.Retrying, "no password file must not stop mTLS renewal retries")

	caUp.Store(true)
	require.Eventually(t, func() bool { return srv.DirectAddr() != "" }, 5*time.Second, 10*time.Millisecond,
		"mTLS renewal must recover the direct listener without a provisioner password")
	require.Eventually(t, func() bool {
		st, err := ReadDirectListenerStatus(stateDir)
		return err == nil && st.State == DirectListenerActive && st.Action == ""
	}, 5*time.Second, 10*time.Millisecond)
}

func TestStartupStepCAWindow(t *testing.T) {
	origTimeout, origBudget := startupStepCATimeout, startupBudget
	startupStepCATimeout, startupBudget = 4*time.Second, 4500*time.Millisecond
	t.Cleanup(func() { startupStepCATimeout, startupBudget = origTimeout, origBudget })

	now := time.Now()
	tests := []struct {
		name    string
		elapsed time.Duration
		want    time.Duration
	}{
		{"fresh start keeps the CA timeout", 0, 4 * time.Second},
		{"probes used part of the budget", 2 * time.Second, 2500 * time.Millisecond},
		{"budget nearly spent keeps a minimum window", 4400 * time.Millisecond, minStartupStepCAWindow},
		{"budget overrun keeps a minimum window", 10 * time.Second, minStartupStepCAWindow},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := startupStepCAWindow(now.Add(-tt.elapsed))
			assert.InDelta(t, float64(tt.want), float64(got), float64(50*time.Millisecond))
		})
	}
	startupStepCATimeout = 200 * time.Millisecond
	assert.Equal(t, 200*time.Millisecond, startupStepCAWindow(now), "the floor must not raise a smaller CA timeout")
}
