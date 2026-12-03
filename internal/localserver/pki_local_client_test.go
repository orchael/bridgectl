package localserver

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/orchael/bridgectl/internal/pki"
)

// localClientFixture creates a local CA and returns PKIMaterial whose
// local-client paths live in the same certs dir.
func localClientFixture(t *testing.T) (*PKIMaterial, *x509.Certificate) {
	t.Helper()
	stateDir := t.TempDir()
	mat := LoadPKIMaterial(stateDir)
	certsDir := CertsDir(stateDir)
	caCertPath, caKeyPath, err := pki.InitCA("bridgectl-local", certsDir)
	require.NoError(t, err)
	require.Equal(t, mat.CACertPath, caCertPath)
	require.Equal(t, mat.CAKeyPath, caKeyPath)
	caCert, _, err := pki.LoadCA(caCertPath, caKeyPath)
	require.NoError(t, err)
	return mat, caCert
}

// installLocalClient writes a local-client cert/key signed by the fixture CA
// with the given validity, waiting for it to lapse when validity is tiny.
func installLocalClient(t *testing.T, mat *PKIMaterial, validity time.Duration) *x509.Certificate {
	t.Helper()
	caCert, caKey, err := pki.LoadCA(mat.CACertPath, mat.CAKeyPath)
	require.NoError(t, err)
	certPath, keyPath, err := pki.IssueCert(caCert, caKey, pki.CertTypeClient, "local-client", nil, t.TempDir(), validity)
	require.NoError(t, err)
	if validity < time.Second {
		time.Sleep(10 * time.Millisecond)
	}
	require.NoError(t, os.Rename(certPath, mat.LocalClientCert))
	require.NoError(t, os.Rename(keyPath, mat.LocalClientKey))
	cert, err := pki.LoadCert(mat.LocalClientCert)
	require.NoError(t, err)
	return cert
}

func TestEnsureLocalClientCertFresh(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(t *testing.T, mat *PKIMaterial)
		wantRenewed bool
		wantErr     string
	}{
		{
			name:        "fresh cert is kept",
			setup:       func(t *testing.T, mat *PKIMaterial) { installLocalClient(t, mat, 90*24*time.Hour) },
			wantRenewed: false,
		},
		{
			name:        "expired cert is reissued",
			setup:       func(t *testing.T, mat *PKIMaterial) { installLocalClient(t, mat, time.Nanosecond) },
			wantRenewed: true,
		},
		{
			name: "cert inside final third of lifetime is reissued",
			setup: func(t *testing.T, mat *PKIMaterial) {
				installLocalClient(t, mat, 3*time.Second)
				time.Sleep(2100 * time.Millisecond)
			},
			wantRenewed: true,
		},
		{
			name:        "missing cert is issued",
			setup:       func(t *testing.T, mat *PKIMaterial) {},
			wantRenewed: true,
		},
		{
			name: "unreadable cert is reissued",
			setup: func(t *testing.T, mat *PKIMaterial) {
				require.NoError(t, os.WriteFile(mat.LocalClientCert, []byte("garbage"), 0o644))
				require.NoError(t, os.WriteFile(mat.LocalClientKey, []byte("garbage"), 0o600))
			},
			wantRenewed: true,
		},
		{
			name: "expired cert without local CA key fails",
			setup: func(t *testing.T, mat *PKIMaterial) {
				installLocalClient(t, mat, time.Nanosecond)
				require.NoError(t, os.Remove(mat.CAKeyPath))
			},
			wantErr: "load local CA",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mat, caCert := localClientFixture(t)
			tt.setup(t, mat)

			renewed, err := EnsureLocalClientCertFresh(mat, testLogger())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.False(t, renewed)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantRenewed, renewed)

			cert, err := pki.LoadCert(mat.LocalClientCert)
			require.NoError(t, err)
			assert.Equal(t, "local-client", cert.Subject.CommonName)
			assert.Greater(t, time.Until(cert.NotAfter), 24*time.Hour, "local-client cert should be valid after the check")
			require.NoError(t, cert.CheckSignatureFrom(caCert), "local-client cert must stay signed by the local CA")
			assert.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, cert.ExtKeyUsage)

			entries, err := os.ReadDir(filepath.Dir(mat.LocalClientCert))
			require.NoError(t, err)
			for _, e := range entries {
				assert.NotContains(t, e.Name(), ".local-client-", "scratch dir should be removed")
			}
		})
	}
}

func TestEnsureLocalClientCertFreshEmptyPathsIsNoop(t *testing.T) {
	renewed, err := EnsureLocalClientCertFresh(&PKIMaterial{}, testLogger())
	require.NoError(t, err)
	assert.False(t, renewed)
}

// TestEnsurePKI_ExpiredLocalClientRenewsAtStartup covers the reuse path:
// restarting a secure server must replace an expired local-client cert, or
// every same-machine command (including the health probe) fails mTLS.
func TestEnsurePKI_ExpiredLocalClientRenewsAtStartup(t *testing.T) {
	stateDir := t.TempDir()
	sans := []string{"10.0.0.1"}

	mat, err := EnsurePKI(stateDir, sans, testLogger(), nil, 0)
	require.NoError(t, err)
	expired := installLocalClient(t, mat, time.Nanosecond)

	mat2, err := EnsurePKI(stateDir, sans, testLogger(), nil, 0)
	require.NoError(t, err)

	cert, err := pki.LoadCert(mat2.LocalClientCert)
	require.NoError(t, err)
	assert.NotEqual(t, expired.SerialNumber, cert.SerialNumber, "expired local-client cert should be reissued")
	assert.Greater(t, time.Until(cert.NotAfter), 24*time.Hour)
}

func TestEnsureLocalManagementPKI_ExpiredLocalClientRenews(t *testing.T) {
	stateDir := t.TempDir()
	externalCAPath, _, err := pki.InitCA("external", filepath.Join(stateDir, "external"))
	require.NoError(t, err)

	mat, err := EnsureLocalManagementPKI(stateDir, externalCAPath, testLogger())
	require.NoError(t, err)
	expired := installLocalClient(t, mat, time.Nanosecond)

	mat2, err := EnsureLocalManagementPKI(stateDir, externalCAPath, testLogger())
	require.NoError(t, err)

	cert, err := pki.LoadCert(mat2.LocalClientCert)
	require.NoError(t, err)
	assert.NotEqual(t, expired.SerialNumber, cert.SerialNumber)
	assert.Greater(t, time.Until(cert.NotAfter), 24*time.Hour)
}

func TestCheckAndRenewRenewsExpiredLocalClient(t *testing.T) {
	mat, _ := localClientFixture(t)
	expired := installLocalClient(t, mat, time.Nanosecond)

	// manageServerCert makes server renewal run and fail on the missing
	// server cert; that failure must not block local-client renewal.
	srv := &Server{logger: testLogger(), pkiMat: mat, manageServerCert: true}
	srv.checkAndRenew()

	cert, err := pki.LoadCert(mat.LocalClientCert)
	require.NoError(t, err)
	assert.NotEqual(t, expired.SerialNumber, cert.SerialNumber)
	assert.Greater(t, time.Until(cert.NotAfter), 24*time.Hour)
}

func TestLocalClientCertExpired(t *testing.T) {
	tests := []struct {
		name     string
		validity time.Duration // 0 means no cert installed
		want     bool
	}{
		{name: "missing", validity: 0, want: false},
		{name: "valid", validity: time.Hour, want: false},
		{name: "expired", validity: time.Nanosecond, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mat, _ := localClientFixture(t)
			if tt.validity > 0 {
				installLocalClient(t, mat, tt.validity)
			}
			stateDir := filepath.Dir(filepath.Dir(mat.LocalClientCert))
			got, notAfter := LocalClientCertExpired(stateDir)
			assert.Equal(t, tt.want, got)
			if tt.want {
				assert.False(t, notAfter.IsZero())
			}
		})
	}
}

// TestStartExplicitTLSWithoutStepCARenewsOnlyLocalClient covers servers whose
// server cert comes from an external issuer: bridgectl must not touch that
// cert, but it must still keep the local-client cert fresh in the background.
func TestStartExplicitTLSWithoutStepCARenewsOnlyLocalClient(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("secure-mode server start is not supported on Windows")
	}
	dir := t.TempDir()
	tlsDir := filepath.Join(dir, "external-tls")
	caCertPath, caKeyPath, err := pki.InitCA("external", tlsDir)
	require.NoError(t, err)
	caCert, caKey, err := pki.LoadCA(caCertPath, caKeyPath)
	require.NoError(t, err)
	serverCertPath, serverKeyPath, err := pki.IssueCert(caCert, caKey, pki.CertTypeServer, "bridge-host", []string{"bridge-host", "127.0.0.1"}, tlsDir, 0)
	require.NoError(t, err)

	srv, err := Start(Config{
		StateDir:     dir,
		ListenAddr:   "127.0.0.1:0",
		CABundlePath: caCertPath,
		TLSCertPath:  serverCertPath,
		TLSKeyPath:   serverKeyPath,
	})
	require.NoError(t, err)
	t.Cleanup(func() { srv.Stop() })

	require.NotNil(t, srv.renewCancel, "renewal loop must run for explicit certs")
	assert.False(t, srv.manageServerCert, "explicit certs without Step CA are not bridgectl's to renew")

	// Age the server cert into its renewal window and expire the local-client.
	nearExpiry, _, err := pki.IssueCert(caCert, caKey, pki.CertTypeServer, "bridge-host", []string{"bridge-host"}, t.TempDir(), time.Nanosecond)
	require.NoError(t, err)
	time.Sleep(10 * time.Millisecond)
	nearData, err := os.ReadFile(nearExpiry)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(serverCertPath, nearData, 0o644))
	expired := installLocalClient(t, srv.pkiMat, time.Nanosecond)

	srv.checkAndRenew()

	after, err := os.ReadFile(serverCertPath)
	require.NoError(t, err)
	assert.Equal(t, nearData, after, "externally issued server cert must not be replaced")
	cert, err := pki.LoadCert(srv.pkiMat.LocalClientCert)
	require.NoError(t, err)
	assert.NotEqual(t, expired.SerialNumber, cert.SerialNumber, "local-client cert should be reissued")
}

// TestEnsureLocalClientCertFreshReplacesMismatchedPair: a cert that is in date
// but does not match its key cannot be used for mTLS, so it must be reissued.
func TestEnsureLocalClientCertFreshReplacesMismatchedPair(t *testing.T) {
	mat, _ := localClientFixture(t)
	installLocalClient(t, mat, 90*24*time.Hour)
	otherKey := filepath.Join(t.TempDir(), "other.key")
	caCert, caKey, err := pki.LoadCA(mat.CACertPath, mat.CAKeyPath)
	require.NoError(t, err)
	_, otherKeyPath, err := pki.IssueCert(caCert, caKey, pki.CertTypeClient, "local-client", nil, filepath.Dir(otherKey), 0)
	require.NoError(t, err)
	otherKeyData, err := os.ReadFile(otherKeyPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(mat.LocalClientKey, otherKeyData, 0o600))

	renewed, err := EnsureLocalClientCertFresh(mat, testLogger())
	require.NoError(t, err)
	assert.True(t, renewed, "mismatched pair should be reissued")
	_, err = tls.LoadX509KeyPair(mat.LocalClientCert, mat.LocalClientKey)
	require.NoError(t, err)
}

// TestEnsureLocalClientCertFreshConcurrent: renewers that race (the server's
// loop and `identity renew`) must leave one matching pair, issued once.
func TestEnsureLocalClientCertFreshConcurrent(t *testing.T) {
	mat, _ := localClientFixture(t)
	installLocalClient(t, mat, time.Nanosecond)

	const workers = 8
	var wg sync.WaitGroup
	var renewedCount atomic.Int32
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := *mat // each renewer has its own material, as separate processes do
			renewed, err := EnsureLocalClientCertFresh(&m, testLogger())
			if renewed {
				renewedCount.Add(1)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), renewedCount.Load(), "the lock should let exactly one renewer reissue")
	_, err := tls.LoadX509KeyPair(mat.LocalClientCert, mat.LocalClientKey)
	require.NoError(t, err, "cert and key must still match")
}

// TestReissueLocalClientCertRestoresKeyWhenCertInstallFails: with an unusable
// key a new pair is installed key first; if the cert then fails to install,
// the previous key file must be put back.
func TestReissueLocalClientCertRestoresKeyWhenCertInstallFails(t *testing.T) {
	mat, _ := localClientFixture(t)
	installLocalClient(t, mat, 90*24*time.Hour)
	// An unusable key forces the new-pair path, where rollback applies.
	require.NoError(t, os.WriteFile(mat.LocalClientKey, []byte("not a key"), 0o600))
	oldKey, err := os.ReadFile(mat.LocalClientKey)
	require.NoError(t, err)

	// A non-empty directory at the cert path makes the cert rename fail.
	require.NoError(t, os.Remove(mat.LocalClientCert))
	require.NoError(t, os.MkdirAll(filepath.Join(mat.LocalClientCert, "block"), 0o700))

	err = reissueLocalClientCert(mat)
	require.ErrorContains(t, err, "install cert")
	gotKey, err := os.ReadFile(mat.LocalClientKey)
	require.NoError(t, err)
	assert.Equal(t, oldKey, gotKey, "previous key should be restored")
}

// TestReissueLocalClientCertKeepsUsableKey: with a usable key, renewal must
// replace only the certificate, so the key file never changes under readers.
func TestReissueLocalClientCertKeepsUsableKey(t *testing.T) {
	mat, _ := localClientFixture(t)
	old := installLocalClient(t, mat, time.Nanosecond)
	keyBefore, err := os.ReadFile(mat.LocalClientKey)
	require.NoError(t, err)

	renewed, err := EnsureLocalClientCertFresh(mat, testLogger())
	require.NoError(t, err)
	require.True(t, renewed)

	keyAfter, err := os.ReadFile(mat.LocalClientKey)
	require.NoError(t, err)
	assert.Equal(t, keyBefore, keyAfter, "usable key should be kept")
	pair, err := tls.LoadX509KeyPair(mat.LocalClientCert, mat.LocalClientKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(pair.Certificate[0])
	require.NoError(t, err)
	assert.NotEqual(t, old.SerialNumber, cert.SerialNumber)
}

// TestLocalClientReadersNeverSeeMismatchedPair loads the pair without the
// renewal lock, as local commands and the health probe do, while renewals
// run, and requires every load to succeed.
func TestLocalClientReadersNeverSeeMismatchedPair(t *testing.T) {
	mat, _ := localClientFixture(t)
	installLocalClient(t, mat, time.Nanosecond)

	stop := make(chan struct{})
	readErr := make(chan error, 1)
	go func() {
		defer close(readErr)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := tls.LoadX509KeyPair(mat.LocalClientCert, mat.LocalClientKey); err != nil {
				readErr <- err
				return
			}
		}
	}()
	for i := 0; i < 20; i++ {
		require.NoError(t, reissueLocalClientCert(mat))
	}
	close(stop)
	require.NoError(t, <-readErr, "a reader saw a mismatched or partial pair")
}
