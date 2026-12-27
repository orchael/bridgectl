package localserver

import (
	"errors"
	"fmt"
	"time"

	"github.com/orchael/bridgectl/pkg/bridgeclient"
)

// ErrNoServerRunning indicates that no local daemon target was discovered.
var ErrNoServerRunning = errors.New("no bridgectl server running")

// Connect discovers the local server and returns a connected
// bridgeclient.Client. It auto-detects whether the server is running in
// local (insecure) or secure (mTLS+JWT) mode and configures credentials
// accordingly.
func Connect(stateDir string, timeout time.Duration) (*bridgeclient.Client, error) {
	if stateDir == "" {
		stateDir = StateDir()
	}

	target, mode := DiscoverTarget(stateDir)
	if target == "" {
		return nil, ErrNoServerRunning
	}

	return dialClient(target, mode, stateDir, timeout)
}

// dialClient creates a bridgeclient for the given target and mode.
func dialClient(target string, mode ServerMode, stateDir string, timeout time.Duration) (*bridgeclient.Client, error) {
	var opts []bridgeclient.Option
	opts = append(opts, bridgeclient.WithTarget(target))
	if timeout > 0 {
		opts = append(opts, bridgeclient.WithTimeout(timeout))
	}

	if IsMutualTLS(mode) {
		mat := LoadPKIMaterial(stateDir)
		opts = append(opts,
			bridgeclient.WithMTLS(bridgeclient.MTLSConfig{
				CABundlePath: mat.CABundlePath,
				CertPath:     mat.LocalClientCert,
				KeyPath:      mat.LocalClientKey,
				ServerName:   DiscoverServerName(stateDir),
			}),
			bridgeclient.WithJWT(bridgeclient.JWTConfig{
				PrivateKeyPath: mat.JWTSigningKey,
				Issuer:         "local",
				Audience:       "bridge",
				TTL:            5 * time.Minute,
			}),
		)
	} else if mode == ModeTLS {
		mat := LoadPKIMaterial(stateDir)
		opts = append(opts,
			bridgeclient.WithTLSOnly(bridgeclient.TLSOnlyConfig{
				CABundlePath: mat.CABundlePath,
				ServerName:   DiscoverServerName(stateDir),
			}),
			bridgeclient.WithJWT(bridgeclient.JWTConfig{
				PrivateKeyPath: mat.JWTSigningKey,
				Issuer:         "local",
				Audience:       "bridge",
				TTL:            5 * time.Minute,
			}),
		)
	}

	client, err := bridgeclient.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("connect to server (%s mode): %w", mode, err)
	}
	return client, nil
}
