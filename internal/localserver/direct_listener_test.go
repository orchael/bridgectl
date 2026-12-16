package localserver

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
	stateDir := t.TempDir()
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
	stateDir := t.TempDir()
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
	stateDir := t.TempDir()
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

	st, err := ReadDirectListenerStatus(stateDir)
	require.NoError(t, err)
	assert.Equal(t, DirectListenerActive, st.State)
	assert.False(t, st.Retrying)
	assert.Empty(t, st.Reason)

	// Local discovery keeps using the unix socket for this daemon's life.
	assert.Equal(t, ModeLocal, DiscoverMode(stateDir))

	out := logs.String()
	assert.Contains(t, out, "Step CA unavailable; starting without the direct listener")
	assert.Contains(t, out, "Step CA recovered: server certificate issued and direct listener started")
	assert.Contains(t, out, "expires=")
	assert.False(t, strings.Contains(out, "before startup"), "retry logs must not claim to run before startup:\n%s", out)

	srv.Stop()
	assert.Positive(t, *issued)
}

func TestStepCARetryNeedsPrompt(t *testing.T) {
	tests := []struct {
		name string
		cfg  *StepCAConfig
		want bool
	}{
		{"nil", nil, false},
		{"password file", &StepCAConfig{Provisioner: "admin", ProvisionerPasswordFile: "/pw"}, false},
		{"oidc", &StepCAConfig{OIDCProviderURL: "https://idp.example"}, false},
		{"acme", &StepCAConfig{Provisioner: "ACME"}, false},
		{"jwk without password file", &StepCAConfig{Provisioner: "admin"}, true},
		{"default provisioner without password file", &StepCAConfig{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, stepCARetryNeedsPrompt(tt.cfg))
		})
	}
}

func TestCanDegradeDirectListener(t *testing.T) {
	step := &StepCAConfig{URL: "https://ca.example"}
	assert.True(t, canDegradeDirectListener(step, true))
	assert.False(t, canDegradeDirectListener(step, false))
	assert.False(t, canDegradeDirectListener(nil, true))
	assert.False(t, canDegradeDirectListener(&StepCAConfig{}, true))
}

func TestStartDirectListenerRecovery_PromptingProvisionerDoesNotRetry(t *testing.T) {
	stateDir := t.TempDir()
	s := &Server{stateDir: stateDir, logger: testLogger()}
	s.startDirectListenerRecovery(&directListenerPlan{
		listenAddr: "127.0.0.1:9445",
		stepCA:     &StepCAConfig{URL: "https://ca.example", Provisioner: "admin"},
		initialErr: errors.New("step ca down"),
	})
	assert.Nil(t, s.directDone, "no background retry may prompt for a password")
	st, err := ReadDirectListenerStatus(stateDir)
	require.NoError(t, err)
	assert.False(t, st.Retrying)
	assert.Equal(t, "step ca down", st.Reason)
}
