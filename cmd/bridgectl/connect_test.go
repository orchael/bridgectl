package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/localserver"
	"github.com/orchael/bridgectl/pkg/bridgeclient"
)

func TestConnectClientSupportsTLSOnlyServer(t *testing.T) {
	stateDir := t.TempDir()
	srv, err := localserver.Start(localserver.Config{
		StateDir:     stateDir,
		ListenAddr:   "127.0.0.1:0",
		SecurityMode: localserver.ModeTLS,
	})
	if err != nil {
		t.Fatalf("start TLS-only server: %v", err)
	}
	t.Cleanup(func() { srv.Stop() })

	client, err := connectClient(stateDir, 5*time.Second)
	if err != nil {
		t.Fatalf("connect to TLS-only server: %v", err)
	}
	defer func() { _ = client.Close() }()
	if _, err := client.Health(context.Background()); err != nil {
		t.Fatalf("TLS-only health check: %v", err)
	}
	if _, err := client.ListSessions(context.Background(), &bridgev1.ListSessionsRequest{}); err != nil {
		t.Fatalf("TLS-only session listing: %v", err)
	}
}

func TestDiscoverClientCertForHostnamePrefersLocalHostname(t *testing.T) {
	certsDir := t.TempDir()
	touchFile(t, filepath.Join(certsDir, "other.crt"))
	touchFile(t, filepath.Join(certsDir, "other.key"))
	touchFile(t, filepath.Join(certsDir, "do-dev2.crt"))
	touchFile(t, filepath.Join(certsDir, "do-dev2.key"))

	cert, key, err := discoverClientCertForHostname(certsDir, "do-dev2")
	if err != nil {
		t.Fatalf("discoverClientCertForHostname() error = %v", err)
	}

	if cert != filepath.Join(certsDir, "do-dev2.crt") {
		t.Fatalf("cert = %q, want hostname cert", cert)
	}
	if key != filepath.Join(certsDir, "do-dev2.key") {
		t.Fatalf("key = %q, want hostname key", key)
	}
}

func TestDiscoverClientCertForHostnameUsesShortHostname(t *testing.T) {
	certsDir := t.TempDir()
	touchFile(t, filepath.Join(certsDir, "do-dev2.crt"))
	touchFile(t, filepath.Join(certsDir, "do-dev2.key"))

	cert, key, err := discoverClientCertForHostname(certsDir, "do-dev2.example.com")
	if err != nil {
		t.Fatalf("discoverClientCertForHostname() error = %v", err)
	}

	if cert != filepath.Join(certsDir, "do-dev2.crt") {
		t.Fatalf("cert = %q, want short hostname cert", cert)
	}
	if key != filepath.Join(certsDir, "do-dev2.key") {
		t.Fatalf("key = %q, want short hostname key", key)
	}
}

func TestDiscoverClientCertForHostnameMissingHostnameKey(t *testing.T) {
	certsDir := t.TempDir()
	touchFile(t, filepath.Join(certsDir, "do-dev2.crt"))
	touchFile(t, filepath.Join(certsDir, "fallback.crt"))
	touchFile(t, filepath.Join(certsDir, "fallback.key"))

	_, _, err := discoverClientCertForHostname(certsDir, "do-dev2")
	if err == nil {
		t.Fatal("discoverClientCertForHostname() error = nil, want missing key error")
	}
	if !strings.Contains(err.Error(), "do-dev2.key") {
		t.Fatalf("error = %v, want missing hostname key path", err)
	}
}

func TestDiscoverClientCertForHostnameFallsBackToSingleCandidate(t *testing.T) {
	certsDir := t.TempDir()
	touchFile(t, filepath.Join(certsDir, "step-ca-root.crt"))
	touchFile(t, filepath.Join(certsDir, "fallback.crt"))
	touchFile(t, filepath.Join(certsDir, "fallback.key"))

	cert, key, err := discoverClientCertForHostname(certsDir, "missing-host")
	if err != nil {
		t.Fatalf("discoverClientCertForHostname() error = %v", err)
	}

	if cert != filepath.Join(certsDir, "fallback.crt") {
		t.Fatalf("cert = %q, want fallback cert", cert)
	}
	if key != filepath.Join(certsDir, "fallback.key") {
		t.Fatalf("key = %q, want fallback key", key)
	}
}

func TestDiscoverCABundleFallsBackToStateBundle(t *testing.T) {
	certsDir := t.TempDir()
	bundle := filepath.Join(certsDir, "ca-bundle.crt")
	touchFile(t, bundle)

	if got := discoverCABundle(certsDir); got != bundle {
		t.Fatalf("discoverCABundle() = %q, want %q", got, bundle)
	}
}

func TestDiscoverCABundlePrefersStepCARoot(t *testing.T) {
	certsDir := t.TempDir()
	stepRoot := filepath.Join(certsDir, "step-ca-root.crt")
	touchFile(t, stepRoot)
	touchFile(t, filepath.Join(certsDir, "ca-bundle.crt"))

	if got := discoverCABundle(certsDir); got != stepRoot {
		t.Fatalf("discoverCABundle() = %q, want %q", got, stepRoot)
	}
}

func TestRemoteAuthHintSuggestsLocalJWTKey(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	touchFile(t, filepath.Join(dir, "jwt-signing.key"))

	hint := remoteAuthHint(bridgeclient.ErrUnauthorized, "example.ts.net", "")
	if !strings.Contains(hint, "bridgectl session list --remote example.ts.net --jwt-key") {
		t.Fatalf("hint = %q, want retry command", hint)
	}
	if !strings.Contains(hint, "Remote commands use JWT keys from ~/.config/bridgectl/certs/ or ~/.config/bridgectl unless --jwt-key is set") {
		t.Fatalf("hint = %q, want credential discovery explanation", hint)
	}
	if !strings.Contains(hint, filepath.Join(dir, "jwt-signing.key")) {
		t.Fatalf("hint = %q, want absolute local key path", hint)
	}
}

func TestRemoteAuthHintSkippedWhenNotApplicable(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	touchFile(t, filepath.Join(dir, "jwt-signing.key"))

	tests := []struct {
		name   string
		err    error
		remote string
		jwtKey string
	}{
		{
			name:   "local command",
			err:    bridgeclient.ErrUnauthorized,
			remote: "",
		},
		{
			name:   "explicit jwt key",
			err:    bridgeclient.ErrUnauthorized,
			remote: "example.ts.net",
			jwtKey: "/tmp/jwt-signing.key",
		},
		{
			name:   "different error",
			err:    errors.New("connection refused"),
			remote: "example.ts.net",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if hint := remoteAuthHint(tt.err, tt.remote, tt.jwtKey); hint != "" {
				t.Fatalf("remoteAuthHint() = %q, want empty", hint)
			}
		})
	}
}

func touchFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("test"), 0o600); err != nil {
		t.Fatal(err)
	}
}
