package bridgeclient

import "time"

// MTLSConfig holds paths for mTLS client credentials.
type MTLSConfig struct {
	CABundlePath string // Trust bundle (own CA + cross-signed CAs)
	CertPath     string // Client certificate
	KeyPath      string // Client private key
	ServerName   string // Expected server name for verification
}

// TLSOnlyConfig holds trust settings for server-authenticated TLS without a
// client certificate. JWT remains available for RPC authorization.
type TLSOnlyConfig struct {
	CABundlePath string
	ServerName   string
}

// JWTConfig holds configuration for automatic JWT minting.
type JWTConfig struct {
	PrivateKeyPath string // Ed25519 private key for signing
	Issuer         string // JWT issuer claim
	Audience       string // JWT audience claim
	TTL            time.Duration
}

// Option configures a Client.
type Option func(*clientConfig)

// RetryConfig controls retry behavior for unary RPC methods.
type RetryConfig struct {
	MaxAttempts    int
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

type clientConfig struct {
	target      string
	mtls        *MTLSConfig
	tlsOnly     *TLSOnlyConfig
	jwt         *JWTConfig
	timeout     time.Duration
	retry       RetryConfig
	cursorStore CursorStore
}

// WithTarget sets the bridge daemon address (host:port).
func WithTarget(addr string) Option {
	return func(c *clientConfig) { c.target = addr }
}

// WithMTLS configures mTLS credentials for the connection.
func WithMTLS(cfg MTLSConfig) Option {
	return func(c *clientConfig) { c.mtls = &cfg }
}

// WithTLSOnly configures server-authenticated TLS without a client
// certificate. Pair it with WithJWT when the server requires JWT auth.
func WithTLSOnly(cfg TLSOnlyConfig) Option {
	return func(c *clientConfig) { c.tlsOnly = &cfg }
}

// WithJWT configures automatic JWT minting for each RPC call.
func WithJWT(cfg JWTConfig) Option {
	return func(c *clientConfig) { c.jwt = &cfg }
}

// WithTimeout sets the default per-call timeout.
func WithTimeout(d time.Duration) Option {
	return func(c *clientConfig) { c.timeout = d }
}

// WithRetry sets retry behavior for unary operations.
func WithRetry(cfg RetryConfig) Option {
	return func(c *clientConfig) { c.retry = cfg }
}

// WithCursorStore sets persistent storage for stream cursor checkpoints.
func WithCursorStore(store CursorStore) Option {
	return func(c *clientConfig) { c.cursorStore = store }
}
