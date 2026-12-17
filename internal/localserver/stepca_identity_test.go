package localserver

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/smallstep/certificates/ca"
	"github.com/smallstep/certificates/ca/identity"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/orchael/bridgectl/internal/pki"
)

// withDefaultStepIdentity points the Step SDK at a valid default client
// identity, as `step ca bootstrap` / `step ssh login` leave in
// ~/.step/config/identity.json on an operator machine.
func withDefaultStepIdentity(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	caCertPath, caKeyPath, err := pki.InitCA("identity", dir)
	require.NoError(t, err)
	caCert, caKey, err := pki.LoadCA(caCertPath, caKeyPath)
	require.NoError(t, err)
	crt, key, err := pki.IssueCert(caCert, caKey, pki.CertTypeServer, "operator", []string{"operator"}, dir, time.Hour)
	require.NoError(t, err)
	data, err := json.Marshal(identity.Identity{Type: "mTLS", Certificate: crt, Key: key})
	require.NoError(t, err)
	idFile := filepath.Join(dir, "identity.json")
	require.NoError(t, os.WriteFile(idFile, data, 0o600))

	orig := identity.IdentityFile
	identity.IdentityFile = func() string { return idFile }
	t.Cleanup(func() { identity.IdentityFile = orig })
}

// TestStepCAClientOptionsWithDefaultIdentity guards context-bound Step CA
// requests (startup bound, background retry, renewal) on machines with a
// default Step identity: the SDK rejects a wrapped transport there, so the
// cancellation wrapper must be applied as a decorator instead.
func TestStepCAClientOptionsWithDefaultIdentity(t *testing.T) {
	withDefaultStepIdentity(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	step := &StepCAConfig{URL: "https://ca.example.invalid", requestContext: ctx}

	// The previous construction fails under a default identity.
	_, err := ca.NewClient(step.URL, ca.WithTransport(renewalTransport(step, &http.Transport{})))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported transport type")

	_, err = ca.NewClient(step.URL, stepCAClientOptions(step, &http.Transport{})...)
	require.NoError(t, err, "bounded Step CA requests must work with a default Step identity")
}
