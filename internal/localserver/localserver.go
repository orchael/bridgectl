// Package localserver provides an embeddable gRPC bridge server for local
// and remote use. In local mode it runs without TLS on a unix-domain socket.
// In secure mode (--listen flag) it binds to a TCP address with mTLS + JWT.
package localserver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/auth"
	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/bridgecontrol"
	"github.com/orchael/bridgectl/internal/certprovider"
	"github.com/orchael/bridgectl/internal/config"
	"github.com/orchael/bridgectl/internal/pki"
	"github.com/orchael/bridgectl/internal/provider"
	"github.com/orchael/bridgectl/internal/redact"
	"github.com/orchael/bridgectl/internal/reposetup"
	"github.com/orchael/bridgectl/internal/server"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// StateDir returns the bridgectl state directory. It respects the
// BRIDGECTL_STATE_DIR environment variable for testing; otherwise
// defaults to ~/.config/bridgectl.
func StateDir() string {
	if dir := os.Getenv("BRIDGECTL_STATE_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.TempDir()
	}
	return filepath.Join(home, ".config/bridgectl")
}

// CollectorCredentialPattern matches Bridge's documented brc_ telemetry-only
// credential format (brc_ followed by base64url(32 random bytes), 43
// characters). Shared between the enrollment write path (cmd/bridgectl) and
// the server-start read path here so a malformed credential file is
// rejected the same way regardless of how it got there.
var CollectorCredentialPattern = regexp.MustCompile(`^brc_[A-Za-z0-9_-]{43}$`)

// ControlCredentialPattern matches Bridge's documented bri_ control-only
// credential format (bri_ followed by base64url(32 random bytes), 43
// characters). It must never match a brc_ telemetry credential and vice
// versa; the two are never interchangeable. Shared between the enrollment
// write path (cmd/bridgectl) and this server-start read path.
var ControlCredentialPattern = regexp.MustCompile(`^bri_[A-Za-z0-9_-]{43}$`)

// SecureReadFile reads path only if it is a regular, non-symlink file with
// no group/world permission bits set, restoring 0600 afterward. A permissive
// or replaced credential file (e.g. bridge-credentials.json) must not be
// silently trusted just because it happens to exist at the expected path.
func SecureReadFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("file %q is not regular", path)
	}
	if info.Mode().Perm()&0077 != 0 {
		return nil, fmt.Errorf("file %q has insecure permissions", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	// Only chmod when permissions actually need correcting: this is called
	// on a tight poll (every 100ms, for the server's entire lifetime, by
	// startEnrollmentReload) and an unconditional chmod syscall on every
	// call was pure overhead in the overwhelmingly common already-0600 case.
	if info.Mode().Perm() != 0600 {
		_ = os.Chmod(path, 0600)
	}
	return b, nil
}

// TelemetrySpoolDir resolves a configured segmented telemetry spool directory.
func TelemetrySpoolDir(path, stateDir string) string {
	if strings.TrimSpace(path) == "" {
		return filepath.Join(stateDir, "telemetry", "segments")
	}
	return expandTelemetryPath(path)
}

func expandTelemetryPath(path string) string {
	path = os.ExpandEnv(path)
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	return filepath.Clean(path)
}

// SocketPath returns the default unix socket path.
func SocketPath() string {
	return filepath.Join(StateDir(), "server.sock")
}

// PIDPath returns the path to the server PID file.
func PIDPath() string {
	return filepath.Join(StateDir(), "server.pid")
}

// AddrPath returns the path to the server address file (TCP fallback on Windows).
func AddrPath() string {
	return filepath.Join(StateDir(), "server.addr")
}

// ServerNamePath returns the path to the file recording the TLS name local
// clients should use when probing or dialing a secure server.
func ServerNamePath() string {
	return filepath.Join(StateDir(), "server.name")
}

// Server wraps all the components needed for a local bridge server.
type Server struct {
	grpcServer   *grpc.Server
	supervisor   *bridge.Supervisor
	store        bridge.SessionStore // non-nil when persistence is enabled
	registry     *bridge.Registry
	listener     net.Listener
	logger       *slog.Logger
	stateDir     string
	mu           sync.Mutex
	stopped      bool
	reloadCancel context.CancelFunc
	reloadDone   <-chan struct{}

	// providerFallbacks is the resolved fallback map passed to the bridge
	// server. Nil when the feature flag is disabled.
	providerFallbacks map[string][]string
	rateLimits        server.RateLimitConfig
	sharedRateLimits  *server.RateLimiters

	// Certificate renewal (secure mode only).
	renewCancel              context.CancelFunc               // cancels the renewal goroutine
	renewDone                chan struct{}                    // closed when renewal stops touching PKI files
	serverSANs               []string                         // SANs for cert re-issuance
	stepCA                   *StepCAConfig                    // nil for auto-PKI mode (legacy)
	certProvider             certprovider.CertificateProvider // v1.1 provider (may be nil during transition)
	pkiMat                   *PKIMaterial                     // paths to cert/key files
	manageServerCert         bool                             // false for explicit certs bridgectl cannot renew
	certValidity             time.Duration                    // server cert validity for auto-PKI renewal
	certRenewalCheckInterval time.Duration                    // how often to check cert expiry

	// Direct-listener recovery: set when Step CA was unavailable at startup
	// while Bridge control was active, so the daemon started without its
	// TCP listener and retries Step CA in the background.
	directMu       sync.Mutex
	directCancel   context.CancelFunc
	directDone     chan struct{}
	directGRPC     *grpc.Server
	directListener net.Listener
}

// ServerMode represents how the server is running.
type ServerMode string

const (
	// ModeLocal is the default mode: unix socket, no auth.
	ModeLocal ServerMode = "local"
	// ModeTLS uses TCP + server TLS + JWT for remote access on trusted networks.
	ModeTLS ServerMode = "tls"
	// ModeMTLS uses TCP + mutual TLS + JWT for production/zero-trust access.
	ModeMTLS ServerMode = "mtls"
	// ModeSecure is a deprecated alias for ModeMTLS. It is recognized for
	// backward compatibility with existing server.mode files and tests.
	ModeSecure ServerMode = "secure"

	sessionDrainShutdownTimeout = 30 * time.Second
)

// IsSecureMode reports whether the given mode requires TLS (either
// server-only TLS or mutual TLS).
func IsSecureMode(mode ServerMode) bool {
	return mode == ModeSecure || mode == ModeMTLS || mode == ModeTLS
}

// IsMutualTLS reports whether the given mode requires client certificates.
func IsMutualTLS(mode ServerMode) bool {
	return mode == ModeSecure || mode == ModeMTLS
}

// ModePath returns the path to the server mode file.
func ModePath() string {
	return filepath.Join(StateDir(), "server.mode")
}

// DiscoverMode reads the server.mode file to determine how to connect.
// Returns ModeLocal if the file is missing or unreadable. Recognizes
// "mtls" and "tls" as new v1.1 mode values alongside the legacy "secure".
func DiscoverMode(stateDir string) ServerMode {
	if stateDir == "" {
		stateDir = StateDir()
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "server.mode"))
	if err != nil {
		return ModeLocal
	}
	mode := ServerMode(strings.TrimSpace(string(data)))
	switch mode {
	case ModeSecure, ModeMTLS:
		return ModeSecure
	case ModeTLS:
		return ModeTLS
	case ModeLocal:
		return ModeLocal
	default:
		return ModeLocal
	}
}

// DiscoverServerName reads the TLS server name recorded by secure startup.
// Older state directories do not have this file, so auto-PKI's historical
// "server" name remains the fallback.
func DiscoverServerName(stateDir string) string {
	if stateDir == "" {
		stateDir = StateDir()
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "server.name"))
	if err != nil {
		return "server"
	}
	name := strings.TrimSpace(string(data))
	if name == "" {
		return "server"
	}
	return name
}

func serverNameFromCert(certPath string) string {
	cert, err := pki.LoadCert(certPath)
	if err != nil {
		return "server"
	}
	for _, name := range cert.DNSNames {
		if strings.TrimSpace(name) != "" && !strings.HasPrefix(name, "*.") {
			return name
		}
	}
	for _, ip := range cert.IPAddresses {
		if ip != nil {
			return ip.String()
		}
	}
	return "server"
}

// Config controls local server behaviour.
type Config struct {
	// StateDir overrides the default ~/.config/bridgectl directory.
	StateDir string
	// Version is the running bridgectl build version, reported as the
	// collector version in telemetry segments sent to Bridge. Empty means
	// unknown ("dev"), which is expected for local builds but should never
	// appear in released binaries' delivered telemetry.
	Version string
	// Logger overrides the default logger. Nil uses a default logger at
	// Warn level; set Verbose to lower it to Info.
	Logger *slog.Logger
	// Verbose enables Info-level logging (session lifecycle events).
	// Ignored when Logger is explicitly provided.
	Verbose bool
	// AllowedPaths restricts which repo paths sessions may use.
	// Empty means allow all.
	AllowedPaths []string

	// SecurityMode overrides the security mode determined from ListenAddr.
	// When set to ModeTLS, the server uses server-only TLS + JWT.
	// When set to ModeMTLS or ModeSecure, the server uses mTLS + JWT.
	// When empty, the mode is determined from ListenAddr: non-empty
	// ListenAddr → ModeSecure (mTLS), empty → ModeLocal.
	SecurityMode ServerMode

	// ListenAddr, when set, enables secure mode: the server binds to this
	// TCP address with mTLS + JWT instead of a unix socket. Example:
	// "10.0.0.1:9445" or "0.0.0.0:9445".
	ListenAddr string
	// ServerSANs are additional DNS names or IP addresses for the server
	// certificate. The host from ListenAddr is added automatically.
	ServerSANs []string

	// ConfigPath is an optional path to a YAML config file (same schema as
	// the former daemon bridge.yaml). Values from the file are merged into
	// Config; explicit fields in Config take precedence over file values.
	ConfigPath string

	// DBPath enables BoltDB session persistence. When set, the supervisor
	// writes session metadata and PTY chunks to the file and rehydrates
	// them on startup via LoadHistory.
	DBPath string
	// ReviewConsole is an in-process foreground CLI option only.
	ReviewConsole bool

	// ProviderFallbacks maps each provider ID to an ordered list of
	// fallback provider IDs to try when the primary is unavailable.
	// Fallbacks are only used when ProviderFallbacksEnabled is true or
	// when the config file sets feature_flags.provider_fallbacks: true.
	ProviderFallbacks map[string][]string

	// ProviderFallbacksEnabled gates whether provider fallback logic is
	// active. When false (the default), fallback lists are ignored even if
	// configured. Set by feature_flags.provider_fallbacks in the config
	// file or programmatically for tests.
	ProviderFallbacksEnabled bool

	// RedactPatterns are compiled into a Redactor that scrubs sensitive
	// values from log output.
	RedactPatterns []string

	// RepoSetup controls repo-local pre-agent setup files. Nil means enabled
	// with built-in defaults.
	RepoSetupEnabled        *bool
	RepoSetupConfigPath     string
	RepoSetupDefaultTimeout time.Duration
	RepoSetupMaxTimeout     time.Duration

	// RateLimits overrides the default rate-limit config. Zero values keep
	// the built-in defaults.
	RateLimits server.RateLimitConfig

	// EventBufferSize overrides the per-session output ring-buffer size in
	// bytes. Zero uses the default (8 MiB).
	EventBufferSize int

	// IdleTimeout overrides the session idle-timeout. Zero uses the
	// default (24 hours).
	IdleTimeout time.Duration

	// Explicit TLS cert paths. When set, these override auto-PKI generation
	// so pre-issued certificates (e.g. from a CI/CD pipeline) can be used.
	// All three (CABundlePath, TLSCertPath, TLSKeyPath) must be provided
	// together; mixed partial configuration is not supported.
	CABundlePath string
	TLSCertPath  string
	TLSKeyPath   string

	// JWTPublicKeys maps issuer name to public key file path for JWT
	// verification in explicit-cert mode. Populated from auth.jwt_public_keys
	// in the config file.
	JWTPublicKeys map[string]string
	// StepCAClients declares Step CA-authenticated clients whose JWT public
	// keys should be loaded at startup if present. Missing optional clients are
	// logged and skipped; missing required clients fail secure startup.
	StepCAClients []ConfiguredJWTClient

	// StepCAURL enables Step CA integration. When set, auto-PKI generation is
	// skipped and server certificates are obtained from the Step CA instance
	// instead. The `step` CLI must be on PATH.
	StepCAURL string
	// StepCARootPath is the path to the Step CA root certificate. Required
	// when StepCAURL is set.
	StepCARootPath string
	// StepCAOIDCProvider is the OIDC issuer URL configured as a Step CA
	// provisioner. Used by `bridgectl server issue-client --oidc-provider`.
	StepCAOIDCProvider string
	// StepCAProvisioner is the name of the Step CA provisioner to use
	// (e.g. "acme", "bridge-jwk"). When empty, the step CLI selects the
	// default provisioner.
	StepCAProvisioner string
	// StepCAProvisionerPasswordFile is the path to a file containing the
	// JWK provisioner password. When set, `step ca certificate` runs
	// non-interactively (required in Docker/headless environments).
	StepCAProvisionerPasswordFile string

	// securityConfig is the resolved v1.1 SecurityConfig. It is set
	// internally during config merging when the YAML file contains a
	// security: block. It is unexported because callers use the
	// individual fields above; this field exists to construct a
	// CertificateProvider when the new config model is active.
	securityConfig *config.SecurityConfig

	// CertValidity overrides the server certificate validity duration.
	// Zero uses the default (90 days). Useful for testing renewal flows.
	CertValidity time.Duration
	// CertRenewalCheckInterval overrides how often the renewal loop checks
	// certificate expiry. Zero uses the default (1 hour).
	CertRenewalCheckInterval time.Duration
	// DirectListenerRetryInterval overrides how often a daemon that started
	// without its direct listener (Step CA unavailable, Bridge control
	// active) retries Step CA. Zero uses the default (1 minute).
	DirectListenerRetryInterval time.Duration
}

// Start launches a local bridge gRPC server. In local mode (default) it
// listens on a unix socket (or TCP localhost on Windows) without auth.
// In secure mode (ListenAddr set) it binds to TCP with mTLS + JWT.
func Start(cfg Config) (*Server, error) {
	startupBegan := time.Now()
	// Merge YAML config file values into cfg. Explicit fields in cfg take
	// precedence: we only apply file values when the cfg field is still at
	// its zero value.
	var configProviderDefs map[string]config.ProviderConfig
	var providerRoot string
	providerFallbacksEnabled := cfg.ProviderFallbacksEnabled
	repoSetupEnabled := true
	repoSetupConfigPath := ".bridgectl.yaml"
	repoSetupDefaultTimeout := 2 * time.Minute
	repoSetupMaxTimeout := 15 * time.Minute
	telemetryCfg := config.TelemetryConfig{}
	controlCfg := config.ControlConfig{}
	configHasServerListen := false
	if cfg.ConfigPath != "" {
		var err error
		configHasServerListen, err = config.HasExplicitServerListen(cfg.ConfigPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect config %q: %w", cfg.ConfigPath, err)
		}
		fileCfg, err := config.Load(cfg.ConfigPath)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("load config %q: %w", cfg.ConfigPath, err)
		}
		if fileCfg != nil {
			telemetryCfg = fileCfg.Telemetry
			controlCfg = fileCfg.Control
			if len(fileCfg.Providers) > 0 {
				configProviderDefs = fileCfg.Providers
			}
			providerRoot = fileCfg.Runtime.ProviderRoot
			providerFallbacksEnabled = providerFallbacksEnabled || fileCfg.FeatureFlags.ProviderFallbacks
			repoSetupEnabled = fileCfg.RepoSetup.IsEnabled()
			repoSetupConfigPath = fileCfg.RepoSetup.ConfigPath
			repoSetupDefaultTimeout = config.ParseDuration(fileCfg.RepoSetup.DefaultTimeout, repoSetupDefaultTimeout)
			repoSetupMaxTimeout = config.ParseDuration(fileCfg.RepoSetup.MaxTimeout, repoSetupMaxTimeout)
			if cfg.DBPath == "" && fileCfg.Persistence.DBPath != "" {
				cfg.DBPath = fileCfg.Persistence.DBPath
			}
			if cfg.RedactPatterns == nil && len(fileCfg.Logging.RedactPatterns) > 0 {
				cfg.RedactPatterns = fileCfg.Logging.RedactPatterns
			}
			if cfg.RateLimits.GlobalRPS == 0 && fileCfg.RateLimits.GlobalRPS > 0 {
				cfg.RateLimits.GlobalRPS = fileCfg.RateLimits.GlobalRPS
			}
			if cfg.RateLimits.GlobalBurst == 0 && fileCfg.RateLimits.GlobalBurst > 0 {
				cfg.RateLimits.GlobalBurst = fileCfg.RateLimits.GlobalBurst
			}
			if cfg.RateLimits.StartSessionPerClientRPS == 0 && fileCfg.RateLimits.StartSessionPerClientRPS > 0 {
				cfg.RateLimits.StartSessionPerClientRPS = fileCfg.RateLimits.StartSessionPerClientRPS
			}
			if cfg.RateLimits.StartSessionPerClientBurst == 0 && fileCfg.RateLimits.StartSessionPerClientBurst > 0 {
				cfg.RateLimits.StartSessionPerClientBurst = fileCfg.RateLimits.StartSessionPerClientBurst
			}
			if cfg.RateLimits.SendInputPerSessionRPS == 0 && fileCfg.RateLimits.SendInputPerSessionRPS > 0 {
				cfg.RateLimits.SendInputPerSessionRPS = fileCfg.RateLimits.SendInputPerSessionRPS
			}
			if cfg.RateLimits.SendInputPerSessionBurst == 0 && fileCfg.RateLimits.SendInputPerSessionBurst > 0 {
				cfg.RateLimits.SendInputPerSessionBurst = fileCfg.RateLimits.SendInputPerSessionBurst
			}
			if cfg.EventBufferSize == 0 && fileCfg.Sessions.EventBufferSize > 0 {
				cfg.EventBufferSize = fileCfg.Sessions.EventBufferSize
			}
			if cfg.IdleTimeout == 0 && fileCfg.Sessions.IdleTimeout != "" {
				cfg.IdleTimeout = config.ParseDuration(fileCfg.Sessions.IdleTimeout, 0)
			}
			if cfg.AllowedPaths == nil && len(fileCfg.AllowedPaths) > 0 {
				cfg.AllowedPaths = fileCfg.AllowedPaths
			}
			if cfg.ListenAddr == "" && configHasServerListen && fileCfg.Server.Listen != "" {
				cfg.ListenAddr = fileCfg.Server.Listen
			}
			if cfg.CABundlePath == "" && fileCfg.TLS.CABundle != "" {
				cfg.CABundlePath = fileCfg.TLS.CABundle
				cfg.TLSCertPath = fileCfg.TLS.Cert
				cfg.TLSKeyPath = fileCfg.TLS.Key
			}
			if cfg.JWTPublicKeys == nil && len(fileCfg.Auth.JWTPublicKeys) > 0 {
				cfg.JWTPublicKeys = make(map[string]string, len(fileCfg.Auth.JWTPublicKeys))
				for _, k := range fileCfg.Auth.JWTPublicKeys {
					cfg.JWTPublicKeys[k.Issuer] = k.KeyPath
				}
			}
			if cfg.StepCAClients == nil && len(fileCfg.StepCA.Clients) > 0 {
				cfg.StepCAClients = make([]ConfiguredJWTClient, 0, len(fileCfg.StepCA.Clients))
				for _, c := range fileCfg.StepCA.Clients {
					cfg.StepCAClients = append(cfg.StepCAClients, ConfiguredJWTClient{
						Issuer:   c.Issuer,
						KeyPath:  c.KeyPath,
						Required: c.Required,
					})
				}
			}
			if len(cfg.ServerSANs) == 0 && len(fileCfg.Server.SANs) > 0 {
				cfg.ServerSANs = fileCfg.Server.SANs
			}
			if cfg.CertValidity == 0 && fileCfg.Server.CertValidity != "" {
				cfg.CertValidity = config.ParseDuration(fileCfg.Server.CertValidity, 0)
			}
			if cfg.CertRenewalCheckInterval == 0 && fileCfg.Server.CertRenewalCheckInterval != "" {
				cfg.CertRenewalCheckInterval = config.ParseDuration(fileCfg.Server.CertRenewalCheckInterval, 0)
			}
			if cfg.StepCAURL == "" && fileCfg.StepCA.URL != "" {
				cfg.StepCAURL = strings.TrimRight(fileCfg.StepCA.URL, "/")
			}
			if cfg.StepCARootPath == "" && fileCfg.StepCA.Root != "" {
				cfg.StepCARootPath = fileCfg.StepCA.Root
			}
			if cfg.StepCAProvisioner == "" && fileCfg.StepCA.Provisioner != "" {
				cfg.StepCAProvisioner = fileCfg.StepCA.Provisioner
			}
			if cfg.StepCAProvisionerPasswordFile == "" && fileCfg.StepCA.ProvisionerPasswordFile != "" {
				cfg.StepCAProvisionerPasswordFile = fileCfg.StepCA.ProvisionerPasswordFile
			}
			// Capture the resolved security config for provider construction.
			if fileCfg.Security.IsSecurityConfigured() {
				cfg.securityConfig = &fileCfg.Security
			}
		}
	}

	// Check after YAML merging and before opening state or starting workers.
	// Login starts a detached child with the same launcher environment.
	if os.Getenv("BRIDGECTL_DEV_UNIX_ONLY") == "1" &&
		(cfg.ListenAddr != "" || (cfg.SecurityMode != "" && cfg.SecurityMode != ModeLocal)) {
		return nil, errors.New("DEV server requires the private Unix socket")
	}

	// Apply built-in defaults for any fields still at zero.
	if cfg.RateLimits.GlobalRPS == 0 {
		cfg.RateLimits.GlobalRPS = 100
	}
	if cfg.RateLimits.GlobalBurst == 0 {
		cfg.RateLimits.GlobalBurst = 200
	}
	if cfg.RateLimits.StartSessionPerClientRPS == 0 {
		cfg.RateLimits.StartSessionPerClientRPS = 5
	}
	if cfg.RateLimits.StartSessionPerClientBurst == 0 {
		cfg.RateLimits.StartSessionPerClientBurst = 10
	}
	if cfg.RateLimits.SendInputPerSessionRPS == 0 {
		cfg.RateLimits.SendInputPerSessionRPS = 50
	}
	if cfg.RateLimits.SendInputPerSessionBurst == 0 {
		cfg.RateLimits.SendInputPerSessionBurst = 100
	}
	if cfg.EventBufferSize <= 0 {
		cfg.EventBufferSize = 8 << 20
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = 24 * time.Hour
	}
	if cfg.RepoSetupEnabled != nil {
		repoSetupEnabled = *cfg.RepoSetupEnabled
	}
	if cfg.RepoSetupConfigPath != "" {
		repoSetupConfigPath = cfg.RepoSetupConfigPath
	}
	if cfg.RepoSetupDefaultTimeout > 0 {
		repoSetupDefaultTimeout = cfg.RepoSetupDefaultTimeout
	}
	if cfg.RepoSetupMaxTimeout > 0 {
		repoSetupMaxTimeout = cfg.RepoSetupMaxTimeout
	}

	stateDir := cfg.StateDir
	if stateDir == "" {
		stateDir = StateDir()
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir %q: %w", stateDir, err)
	}

	logger := cfg.Logger
	if logger == nil {
		level := slog.LevelWarn
		if cfg.Verbose {
			level = slog.LevelInfo
		}
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	}

	var logRedactor *redact.Redactor
	// Apply log redaction when patterns are configured.
	if len(cfg.RedactPatterns) > 0 {
		redactor, err := redact.New(cfg.RedactPatterns)
		if err != nil {
			return nil, fmt.Errorf("compile redact patterns: %w", err)
		}
		logRedactor = redactor
		logger = slog.New(&redactingHandler{inner: logger.Handler(), redactor: redactor})
	}

	// Install as the default so internal packages that call slog.Warn etc.
	// (e.g. supervisor's slow-observer warning) use the same configured logger.
	slog.SetDefault(logger)

	// Build provider registry. Config-file providers take precedence; the
	// auto-detect path fills in any providers not explicitly configured.
	registry := bridge.NewRegistry()
	var redactFunc func(string) string
	if logRedactor != nil {
		redactFunc = logRedactor.Redact
	}
	repoSetupRunner := reposetup.NewCoordinator(reposetup.Options{
		Enabled:        repoSetupEnabled,
		ConfigPath:     repoSetupConfigPath,
		DefaultTimeout: repoSetupDefaultTimeout,
		MaxTimeout:     repoSetupMaxTimeout,
		Logger:         logger,
		Redact:         redactFunc,
		BaseEnv: func() []string {
			return provider.FilterEnv(os.Environ())
		},
	})

	// Prefer working CLIs from the managed provider runtime over PATH for
	// bare binary names, so `bridgectl update agents` installs are launched
	// even when the daemon inherited a PATH without them.
	binaryResolver := newProviderBinaryResolver(runtimeProviderRoot(providerRoot), logger)
	binaryResolver.warm(context.Background(), providerBinaries(configProviderDefs))
	if len(configProviderDefs) > 0 {
		resolvedDefs := make(map[string]config.ProviderConfig, len(configProviderDefs))
		for id, pc := range configProviderDefs {
			pc.Binary = binaryResolver.resolve(context.Background(), pc.Binary)
			resolvedDefs[id] = pc
		}
		configProviderDefs = resolvedDefs
	}

	// Register providers explicitly declared in the config file.
	for id, pc := range configProviderDefs {
		timeout := config.ParseDuration(pc.StartupTimeout, 60*time.Second)
		sc := provider.StdioConfig{
			ProviderID:     id,
			Binary:         pc.Binary,
			DefaultArgs:    pc.Args,
			StartupTimeout: timeout,
			StopGrace:      10 * time.Second,
			StartupProbe:   pc.StartupProbe,
			PromptPattern:  pc.PromptPattern,
			RequiredEnv:    pc.RequiredEnv,
			StreamJSON:     pc.StreamJSON,
			StripANSI:      pc.StripANSI,
			ProviderRoot:   providerRoot,
		}
		var p bridge.Provider
		switch pc.Transport {
		case "opencode_server":
			osCfg := provider.OpenCodeServerConfig{
				ProviderID:     id,
				Binary:         pc.Binary,
				DefaultArgs:    pc.Args,
				StartupTimeout: timeout,
				StopGrace:      10 * time.Second,
				RequiredEnv:    pc.RequiredEnv,
				Hostname:       pc.Hostname,
				ProviderRoot:   providerRoot,
			}
			if pc.PortRange != "" {
				start, end, parseErr := config.ParsePortRange(pc.PortRange)
				if parseErr != nil {
					logger.Warn("skip config provider: invalid port_range", "provider", id, "error", parseErr)
					continue
				}
				osCfg.PortRangeStart = start
				osCfg.PortRangeEnd = end
			}
			p = provider.NewOpenCodeServerProvider(osCfg)
		default:
			if pc.PermissionPreset != "" {
				p = presetSessionProvider(sc, pc.Transport, pc.Agent, pc.PermissionPreset)
			} else {
				p = sessionProvider(sc, pc.Transport)
			}
		}
		if err := registry.Register(p); err != nil {
			logger.Warn("skip config provider", "provider", id, "error", err)
			continue
		}
		logger.Info("registered config provider", "provider", id, "binary", pc.Binary, "transport", pc.Transport)
	}

	// Build fallbacks map from config providers (merged with any set on cfg)
	// only when the provider_fallbacks feature flag is enabled.
	if providerFallbacksEnabled {
		logger.Info("provider fallbacks enabled")
		if cfg.ProviderFallbacks == nil && len(configProviderDefs) > 0 {
			cfg.ProviderFallbacks = make(map[string][]string)
		}
		for id, pc := range configProviderDefs {
			if len(pc.Fallbacks) > 0 {
				if _, already := cfg.ProviderFallbacks[id]; !already {
					cfg.ProviderFallbacks[id] = pc.Fallbacks
					logger.Info("registered provider fallbacks", "provider", id, "fallbacks", pc.Fallbacks)
				}
			}
		}
	} else {
		// Feature flag disabled: clear any fallbacks so the server does not
		// attempt provider failover.
		cfg.ProviderFallbacks = nil
	}

	// Auto-detect additional providers not already registered via config.
	detectedProviders := detectProviders(binaryResolver)
	for _, pd := range detectedProviders {
		if _, err := registry.Get(pd.ID); err == nil {
			continue // already registered from config
		}
		sc := provider.StdioConfig{
			ProviderID:     pd.ID,
			Binary:         pd.Binary,
			DefaultArgs:    pd.Args,
			StartupTimeout: pd.StartupTimeout,
			StopGrace:      10 * time.Second,
			StartupProbe:   pd.StartupProbe,
			PromptPattern:  pd.PromptPattern,
			RequiredEnv:    pd.RequiredEnv,
			StreamJSON:     pd.StreamJSON,
		}
		p := sessionProvider(sc, "")
		if err := registry.Register(p); err != nil {
			logger.Warn("skip provider", "provider", pd.ID, "error", err)
			continue
		}
		logger.Info("registered provider", "provider", pd.ID, "binary", pd.Binary)
	}

	// Add the supported presets without changing the user's configuration.
	// Explicitly configured variants always take precedence.
	for _, agent := range []string{"codex", "claude"} {
		var sc provider.StdioConfig
		var transport string
		resolvedAgent := agent
		if pc, ok := configProviderDefs[agent]; ok {
			if pc.Agent != "" {
				resolvedAgent = pc.Agent
			}
			if pc.StreamJSON || pc.Transport == "opencode_server" {
				continue
			}
			sc = provider.StdioConfig{Binary: pc.Binary, DefaultArgs: pc.Args,
				StartupTimeout: config.ParseDuration(pc.StartupTimeout, 60*time.Second),
				StopGrace:      10 * time.Second, StartupProbe: pc.StartupProbe,
				PromptPattern: pc.PromptPattern, RequiredEnv: pc.RequiredEnv,
				StripANSI: pc.StripANSI, ProviderRoot: providerRoot}
			transport = pc.Transport
		} else {
			for _, pd := range detectedProviders {
				if pd.ID == agent {
					sc = provider.StdioConfig{Binary: pd.Binary, DefaultArgs: pd.Args,
						StartupTimeout: pd.StartupTimeout, StopGrace: 10 * time.Second,
						StartupProbe: pd.StartupProbe, PromptPattern: pd.PromptPattern,
						RequiredEnv: pd.RequiredEnv}
					break
				}
			}
		}
		if sc.Binary == "" {
			continue
		}
		for _, preset := range []string{"review", "edit"} {
			sc.ProviderID = agent + "-" + preset
			if _, err := registry.Get(sc.ProviderID); err == nil {
				continue
			}
			if err := registry.Register(presetSessionProvider(sc, transport, resolvedAgent, preset)); err != nil {
				logger.Warn("skip preset provider", "provider", sc.ProviderID, "error", err)
			}
		}
	}

	// Always register the echo provider for testing.
	echoProv := provider.NewStdioProvider(provider.StdioConfig{
		ProviderID:     "echo",
		Binary:         "cat",
		StartupTimeout: 5 * time.Second,
		StopGrace:      2 * time.Second,
		StartupProbe:   "none",
	})
	if err := registry.Register(echoProv); err != nil {
		logger.Debug("echo provider already registered", "error", err)
	}

	if cfg.ReviewConsole {
		for _, id := range registry.List() {
			p, _ := registry.Get(id)
			if modes, ok := p.(*provider.ExecutionModeProvider); ok {
				modes.EnableConsoleVerification()
			}
		}
	}
	// Policy
	effectiveAllowedPaths, allowedPathsErr := EffectiveAllowedPaths(cfg.AllowedPaths)
	if allowedPathsErr != nil {
		return nil, fmt.Errorf("determine session allowed paths: %w", allowedPathsErr)
	}
	policy := bridge.Policy{
		MaxPerProject: 10,
		MaxGlobal:     20,
		MaxInputBytes: 65536,
		AllowedPaths:  effectiveAllowedPaths,
	}

	// Supervisor options: persistence store when DBPath is set.
	var supOpts []bridge.SupervisorOption
	supOpts = append(supOpts, bridge.WithRepoSetupRunner(repoSetupRunner))
	supOpts = append(supOpts, bridge.WithStartGate(func() error {
		active, err := UpdateLeaseActive(stateDir)
		if err != nil {
			return fmt.Errorf("check update lease: %w", err)
		}
		if active {
			return bridge.ErrServerUpdating
		}
		return nil
	}))
	var store bridge.SessionStore
	if cfg.DBPath != "" {
		var err error
		store, err = bridge.NewBoltSessionStore(cfg.DBPath)
		if err != nil {
			return nil, fmt.Errorf("open session store %q: %w", cfg.DBPath, err)
		}
		supOpts = append(supOpts, bridge.WithStore(store))
	}
	reporting := &reportingObservers{}
	observer, telemetryErr := newTelemetryObserver(telemetryCfg, stateDir, cfg.Version, logger)
	if telemetryErr != nil {
		if store != nil {
			_ = store.Close()
		}
		return nil, telemetryErr
	}
	reporting.telemetry = observer
	supOpts = append(supOpts, bridge.WithTelemetry(reporting), bridge.WithControlObserver(reporting))
	sup := bridge.NewSupervisor(registry, policy, cfg.EventBufferSize, cfg.IdleTimeout, supOpts...)
	sharedRateLimits := server.NewRateLimiters(cfg.RateLimits)
	historyLoaded := true
	if store != nil {
		if err := sup.LoadHistory(); err != nil {
			logger.Warn("failed to load session history", "error", err)
			historyLoaded = false
		}
	}
	// Never publish an authoritative snapshot of incomplete recovered state.
	controlActive := false
	if historyLoaded {
		controlClient, err := newControlClient(controlCfg, stateDir, cfg.Version, logger, sup, cfg.RateLimits, cfg.ProviderFallbacks, sharedRateLimits, store != nil)
		if err != nil {
			logger.Warn("bridge control disabled", "error", err)
		} else if controlClient != nil {
			reporting.mu.Lock()
			reporting.control = bridgecontrol.NewSupervisorObserver(controlClient)
			reporting.mu.Unlock()
			controlClient.Start(context.Background())
			controlActive = true
		}
	}

	// Server instance ID
	instanceID := generateInstanceID()

	// Determine server mode and build gRPC options accordingly.
	mode := ModeLocal
	var grpcOpts []grpc.ServerOption
	var jwtVerifier *auth.JWTVerifier

	// Renewal-related state; populated when secure mode is using managed PKI.
	var serverSANs []string
	var stepCAConfig *StepCAConfig
	var pkiMat *PKIMaterial
	explicitCerts := false
	renewExplicitCerts := false
	var directPlan *directListenerPlan
	tlsServerName := "server"

	// Determine the effective security mode. SecurityMode takes
	// precedence; otherwise fall back to the legacy ListenAddr heuristic.
	switch cfg.SecurityMode {
	case ModeSecure, ModeMTLS, ModeTLS:
		mode = cfg.SecurityMode
	case ModeLocal:
		mode = ModeLocal
		// Explicit local mode: do not promote to secure even if ListenAddr is set.
	case "":
		// Legacy: determine from ListenAddr.
		if cfg.ListenAddr != "" {
			mode = ModeSecure
		}
	default:
		sup.Close()
		if store != nil {
			_ = store.Close()
		}
		return nil, fmt.Errorf("unknown security mode %q (valid: local, tls, mtls)", cfg.SecurityMode)
	}

	// newDirectPlan describes how a daemon that starts without its direct
	// listener brings it back once Step CA recovers.
	newDirectPlan := func(initialErr error, ensure func(context.Context) (*PKIMaterial, error)) *directListenerPlan {
		return &directListenerPlan{
			mode:          mode,
			listenAddr:    cfg.ListenAddr,
			serverSANs:    serverSANs,
			stepCA:        stepCAConfig,
			certValidity:  cfg.CertValidity,
			checkInterval: cfg.CertRenewalCheckInterval,
			retryInterval: cfg.DirectListenerRetryInterval,
			jwtPublicKeys: cfg.JWTPublicKeys,
			stepCAClients: cfg.StepCAClients,
			initialErr:    initialErr,
			ensurePKI:     ensure,
		}
	}

	// degradable is computed once the Step CA config is known (below).
	degradable := false
	var secureMat *PKIMaterial
	if IsSecureMode(mode) {
		// Secure mode: TCP + TLS or mTLS + JWT.
		// TODO(windows): Secure mode (mTLS+JWT) is not yet supported on Windows.
		// Windows support requires named-pipe ACLs or equivalent transport security.
		if runtime.GOOS == "windows" {
			sup.Close()
			if store != nil {
				_ = store.Close()
			}
			return nil, fmt.Errorf("secure mode (--listen) is not yet supported on Windows")
		}

		var mat *PKIMaterial

		serverSANs = BuildServerSANs(cfg.ListenAddr, cfg.ServerSANs)
		if cfg.StepCAURL != "" {
			stepCAConfig = &StepCAConfig{
				URL:                     cfg.StepCAURL,
				RootPath:                cfg.StepCARootPath,
				OIDCProviderURL:         cfg.StepCAOIDCProvider,
				Provisioner:             cfg.StepCAProvisioner,
				ProvisionerPasswordFile: cfg.StepCAProvisionerPasswordFile,
			}
		}

		// When the daemon can fall back to Bridge control, bound the first
		// Step CA attempt so a stalled CA cannot delay the local socket, and
		// only fall back where the unauthenticated socket stays owner-only.
		startupStepCA := stepCAConfig
		if canDegradeDirectListener(stepCAConfig, controlActive) {
			if err := stateDirPrivate(stateDir); err != nil {
				logger.Warn("Step CA failures will stop startup: cannot fall back to the local socket", "error", err)
			} else {
				degradable = true
				bounded := *stepCAConfig
				// Runtime probes ran first; the CA gets what is left of the
				// shared startup budget.
				startupCtx, cancelStartup := context.WithTimeout(context.Background(), startupStepCAWindow(startupBegan))
				defer cancelStartup()
				bounded.requestContext = startupCtx
				bounded.nonInteractive = true
				startupStepCA = &bounded
			}
		}

		if cfg.CABundlePath != "" {
			// Use pre-issued certificates from Config (e.g. provided via config file).
			explicitCerts = true
			if cfg.TLSCertPath == "" || cfg.TLSKeyPath == "" {
				sup.Close()
				if store != nil {
					_ = store.Close()
				}
				return nil, fmt.Errorf("CABundlePath requires TLSCertPath and TLSKeyPath to also be set")
			}
			var pkiErr error
			mat, pkiErr = EnsureLocalManagementPKI(stateDir, cfg.CABundlePath, logger)
			if pkiErr != nil {
				sup.Close()
				if store != nil {
					_ = store.Close()
				}
				return nil, fmt.Errorf("ensure local management PKI: %w", pkiErr)
			}
			mat.ServerCertPath = cfg.TLSCertPath
			mat.ServerKeyPath = cfg.TLSKeyPath
			if stepCAConfig != nil {
				renewExplicitCerts = true
			}
			switch err := ensureExplicitServerCertFresh(mat, serverSANs, logger, startupStepCA); {
			case err != nil && degradable:
				// Same outage as the managed path below: Step CA cannot
				// renew the explicit certificate, so keep Bridge control
				// and retry renewal of the configured cert in place.
				logger.Warn("Step CA unavailable; starting without the direct listener while Bridge control stays active",
					"listen", cfg.ListenAddr, "step_ca", stepCAConfig.URL, "cert", cfg.TLSCertPath, "error", err)
				explicitMat := *mat
				directPlan = newDirectPlan(err, func(ctx context.Context) (*PKIMaterial, error) {
					sc := *stepCAConfig
					sc.requestContext = ctx
					sc.nonInteractive = true
					m := explicitMat
					if err := ensureExplicitServerCertFresh(&m, serverSANs, logger, &sc); err != nil {
						return nil, err
					}
					return &m, nil
				})
				mode = ModeLocal
			case err != nil:
				sup.Close()
				if store != nil {
					_ = store.Close()
				}
				return nil, err
			default:
				tlsServerName = serverNameFromCert(cfg.TLSCertPath)
			}
		} else {
			// Auto-generate PKI material if not present, or delegate to Step CA.
			var pkiErr error
			mat, pkiErr = EnsurePKI(stateDir, serverSANs, logger, startupStepCA, cfg.CertValidity)
			switch {
			case pkiErr != nil && degradable:
				// Bridge control does not need Step CA. Keep the daemon
				// reachable through Bridge and the local socket, and bring
				// the direct listener up once Step CA recovers.
				logger.Warn("Step CA unavailable; starting without the direct listener while Bridge control stays active",
					"listen", cfg.ListenAddr, "step_ca", stepCAConfig.URL, "error", pkiErr)
				directPlan = newDirectPlan(pkiErr, func(ctx context.Context) (*PKIMaterial, error) {
					sc := *stepCAConfig
					sc.requestContext = ctx
					sc.nonInteractive = true
					return EnsurePKI(stateDir, serverSANs, logger, &sc, cfg.CertValidity)
				})
				mode = ModeLocal
			case pkiErr != nil:
				sup.Close()
				if store != nil {
					_ = store.Close()
				}
				return nil, fmt.Errorf("ensure PKI: %w", pkiErr)
			default:
				// Derive the TLS server name from the actual certificate SANs.
				// Step CA renewal or ACME provisioners may drop bare-hostname
				// SANs like "server", so we must use whatever the cert contains.
				tlsServerName = serverNameFromCert(mat.ServerCertPath)
			}
		}
		secureMat = mat
	}

	if IsSecureMode(mode) {
		mat := secureMat
		pkiMat = mat

		var secureOpts []grpc.ServerOption
		var verifier *auth.JWTVerifier
		var buildErr error
		if mode == ModeTLS {
			secureOpts, verifier, buildErr = buildTLSOnlyGRPCOpts(mat, stateDir, logger, cfg.JWTPublicKeys, cfg.StepCAClients)
		} else {
			secureOpts, verifier, buildErr = buildSecureGRPCOpts(mat, stateDir, logger, cfg.JWTPublicKeys, cfg.StepCAClients)
		}
		if buildErr != nil {
			sup.Close()
			if store != nil {
				_ = store.Close()
			}
			return nil, fmt.Errorf("build gRPC options (%s): %w", mode, buildErr)
		}
		grpcOpts = secureOpts
		jwtVerifier = verifier
	} else {
		// Local mode: unix socket, anonymous passthrough auth.
		grpcOpts = []grpc.ServerOption{
			grpc.ChainUnaryInterceptor(auth.UnaryPassthroughInterceptor()),
			grpc.ChainStreamInterceptor(auth.StreamPassthroughInterceptor()),
		}
	}

	grpcServer := grpc.NewServer(grpcOpts...)

	providerFallbacks := cfg.ProviderFallbacks

	newBridgeServer := func(verifier *auth.JWTVerifier) *server.BridgeServer {
		bs := server.New(sup, registry, logger, cfg.RateLimits, instanceID, providerFallbacks, verifier, CertsDir(stateDir), cfg.Version)
		bs.SetRateLimiters(sharedRateLimits)
		bs.SetDiagnoseStateDir(stateDir)
		return bs
	}
	bridgeServer := newBridgeServer(jwtVerifier)
	bridgev1.RegisterBridgeServiceServer(grpcServer, bridgeServer)

	// Listen: TCP for secure mode, unix socket for local mode.
	var ln net.Listener
	var listenAddr string
	var err error
	if IsSecureMode(mode) {
		ln, err = net.Listen("tcp", cfg.ListenAddr)
		if err != nil {
			sup.Close()
			return nil, fmt.Errorf("listen tcp %s: %w", cfg.ListenAddr, err)
		}
		listenAddr = localDialAddr(ln.Addr().String())
	} else {
		ln, listenAddr, err = listen(stateDir)
		if err != nil {
			sup.Close()
			return nil, fmt.Errorf("listen: %w", err)
		}
		if directPlan != nil && ln.Addr().Network() == "unix" {
			// A secure configuration running degraded must not widen access:
			// the anonymous socket is owner-only regardless of umask.
			if err := os.Chmod(listenAddr, 0o600); err != nil {
				_ = ln.Close()
				sup.Close()
				return nil, fmt.Errorf("restrict fallback socket: %w", err)
			}
		}
	}

	// Write PID file.
	pidFile := filepath.Join(stateDir, "server.pid")
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		_ = ln.Close()
		sup.Close()
		return nil, fmt.Errorf("write pid file: %w", err)
	}

	// Write address file.
	addrFile := filepath.Join(stateDir, "server.addr")
	if err := publishServerAddress(addrFile, listenAddr, os.Rename); err != nil {
		_ = ln.Close()
		sup.Close()
		return nil, fmt.Errorf("write addr file: %w", err)
	}

	// Write mode file so discovery knows how to connect.
	modeFile := filepath.Join(stateDir, "server.mode")
	if err := os.WriteFile(modeFile, []byte(string(mode)), 0o644); err != nil {
		_ = ln.Close()
		sup.Close()
		return nil, fmt.Errorf("write mode file: %w", err)
	}
	if IsSecureMode(mode) {
		nameFile := filepath.Join(stateDir, "server.name")
		if err := os.WriteFile(nameFile, []byte(tlsServerName), 0o644); err != nil {
			_ = ln.Close()
			sup.Close()
			return nil, fmt.Errorf("write server name file: %w", err)
		}
	}

	logger.Info("server starting", "mode", mode, "addr", listenAddr, "pid", os.Getpid())

	s := &Server{
		grpcServer:        grpcServer,
		supervisor:        sup,
		store:             store,
		registry:          registry,
		listener:          ln,
		logger:            logger,
		stateDir:          stateDir,
		providerFallbacks: providerFallbacks,
		rateLimits:        cfg.RateLimits,
		sharedRateLimits:  sharedRateLimits,
	}

	// Construct a CertificateProvider from the security config when the
	// new config model is explicitly used. This is stored for future use
	// by the enrollment system and identity commands.
	if cfg.securityConfig != nil && cfg.securityConfig.IsSecurityConfigured() {
		cp, cpErr := CertProviderFromConfig(*cfg.securityConfig, stateDir, logger)
		if cpErr != nil {
			logger.Warn("failed to construct certificate provider from security config", "error", cpErr)
		} else {
			s.certProvider = cp
		}
	}

	// Start background certificate renewal in every secure mode: the
	// local-client cert always comes from the local CA and must stay fresh.
	// Explicit server certs are normally externally managed, so the loop
	// renews them only when Step CA settings are also present.
	if IsSecureMode(mode) && pkiMat != nil {
		s.manageServerCert = !explicitCerts || renewExplicitCerts
		s.serverSANs = serverSANs
		s.stepCA = stepCAConfig
		s.pkiMat = pkiMat
		s.certValidity = cfg.CertValidity
		s.certRenewalCheckInterval = cfg.CertRenewalCheckInterval
		renewCtx, renewCancel := context.WithCancel(context.Background())
		s.renewCancel = renewCancel
		s.renewDone = make(chan struct{})
		go func() {
			defer close(s.renewDone)
			s.certRenewalLoop(renewCtx)
		}()
	}

	if directPlan != nil {
		directPlan.newBridgeServer = newBridgeServer
		s.startDirectListenerRecovery(directPlan)
	} else {
		// A previous run's degraded status no longer describes this daemon.
		removeDirectListenerStatus(stateDir)
	}

	// Install the reload listener before advertising gRPC health: login may
	// submit its request as soon as ensureServer observes the daemon.
	s.reloadCancel, s.reloadDone = s.startEnrollmentReload(reporting, cfg.Version, historyLoaded)

	go func() {
		if err := grpcServer.Serve(ln); err != nil {
			logger.Error("grpc serve", "error", err)
		}
	}()

	return s, nil
}

// buildSecureGRPCOpts returns gRPC server options for mTLS + JWT mode.
// extraKeys maps issuer name to public key file path for JWT verification
// when using pre-issued certificates instead of auto-PKI.
func buildSecureGRPCOpts(mat *PKIMaterial, stateDir string, logger *slog.Logger, extraKeys map[string]string, stepCAClients []ConfiguredJWTClient) ([]grpc.ServerOption, *auth.JWTVerifier, error) {
	// TLS credentials with client cert verification.
	tlsCfg, err := auth.ServerTLSConfig(auth.TLSConfig{
		CABundlePath: mat.CABundlePath,
		CertPath:     mat.ServerCertPath,
		KeyPath:      mat.ServerKeyPath,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("server TLS config: %w", err)
	}

	// JWT verifier: load the local key plus any per-client keys.
	keys := make(map[string]ed25519.PublicKey)

	if len(extraKeys) > 0 {
		// Load explicit issuer→key mappings from config (explicit cert mode).
		for issuer, keyPath := range extraKeys {
			pub, keyErr := pki.LoadEd25519PublicKey(keyPath)
			if keyErr != nil {
				return nil, nil, fmt.Errorf("load JWT public key for issuer %q: %w", issuer, keyErr)
			}
			keys[issuer] = pub
		}
	} else if mat.JWTSigningPub != "" {
		// Auto-PKI mode: load the locally generated key as the "local" verifier.
		localPub, keyErr := pki.LoadEd25519PublicKey(mat.JWTSigningPub)
		if keyErr != nil {
			return nil, nil, fmt.Errorf("load JWT public key: %w", keyErr)
		}
		keys["local"] = localPub
	}

	// Load per-client JWT public keys from certs/jwt-clients/*.pub.
	clientKeysDir := filepath.Join(CertsDir(stateDir), "jwt-clients")
	entries, _ := os.ReadDir(clientKeysDir)
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".pub" {
			continue
		}
		issuer := strings.TrimSuffix(e.Name(), ".pub")
		pub, err := pki.LoadEd25519PublicKey(filepath.Join(clientKeysDir, e.Name()))
		if err != nil {
			logger.Warn("skip client JWT key", "file", e.Name(), "error", err)
			continue
		}
		keys[issuer] = pub
		logger.Info("loaded client JWT key", "issuer", issuer)
	}

	verifier := &auth.JWTVerifier{
		Keys:     keys,
		Audience: "bridge",
		MaxTTL:   10 * time.Minute,
	}
	if err := loadConfiguredJWTClients(verifier, stateDir, logger, stepCAClients); err != nil {
		return nil, nil, err
	}

	return []grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.ChainUnaryInterceptor(
			auth.UnaryJWTInterceptor(verifier, logger),
			auth.UnaryAuditInterceptor(logger),
		),
		grpc.ChainStreamInterceptor(
			auth.StreamJWTInterceptor(verifier, logger),
			auth.StreamAuditInterceptor(logger),
		),
	}, verifier, nil
}

// buildTLSOnlyGRPCOpts creates gRPC server options for TLS-only mode
// (server certificate presented, no client certificate required).
// JWT is still used for authorization.
func buildTLSOnlyGRPCOpts(mat *PKIMaterial, stateDir string, logger *slog.Logger, extraKeys map[string]string, stepCAClients []ConfiguredJWTClient) ([]grpc.ServerOption, *auth.JWTVerifier, error) {
	// TLS credentials without client cert verification.
	tlsCfg, err := auth.ServerTLSOnlyConfig(auth.TLSConfig{
		CABundlePath: mat.CABundlePath,
		CertPath:     mat.ServerCertPath,
		KeyPath:      mat.ServerKeyPath,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("server TLS-only config: %w", err)
	}

	// JWT verifier: same key loading logic as mTLS mode.
	keys := make(map[string]ed25519.PublicKey)

	if len(extraKeys) > 0 {
		for issuer, keyPath := range extraKeys {
			pub, keyErr := pki.LoadEd25519PublicKey(keyPath)
			if keyErr != nil {
				return nil, nil, fmt.Errorf("load JWT public key for issuer %q: %w", issuer, keyErr)
			}
			keys[issuer] = pub
		}
	} else if mat.JWTSigningPub != "" {
		localPub, keyErr := pki.LoadEd25519PublicKey(mat.JWTSigningPub)
		if keyErr != nil {
			return nil, nil, fmt.Errorf("load JWT public key: %w", keyErr)
		}
		keys["local"] = localPub
	}

	clientKeysDir := filepath.Join(CertsDir(stateDir), "jwt-clients")
	entries, _ := os.ReadDir(clientKeysDir)
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".pub" {
			continue
		}
		issuer := strings.TrimSuffix(e.Name(), ".pub")
		pub, loadErr := pki.LoadEd25519PublicKey(filepath.Join(clientKeysDir, e.Name()))
		if loadErr != nil {
			logger.Warn("skip client JWT key", "file", e.Name(), "error", loadErr)
			continue
		}
		keys[issuer] = pub
		logger.Info("loaded client JWT key", "issuer", issuer)
	}

	verifier := &auth.JWTVerifier{
		Keys:     keys,
		Audience: "bridge",
		MaxTTL:   10 * time.Minute,
	}
	if err := loadConfiguredJWTClients(verifier, stateDir, logger, stepCAClients); err != nil {
		return nil, nil, err
	}

	return []grpc.ServerOption{
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.ChainUnaryInterceptor(
			auth.UnaryJWTInterceptor(verifier, logger),
			auth.UnaryAuditInterceptor(logger),
		),
		grpc.ChainStreamInterceptor(
			auth.StreamJWTInterceptor(verifier, logger),
			auth.StreamAuditInterceptor(logger),
		),
	}, verifier, nil
}

// BuildServerSANs extracts the host from listenAddr and merges it with
// any additional SANs. Deduplicates entries.
func BuildServerSANs(listenAddr string, extra []string) []string {
	seen := make(map[string]bool)
	var sans []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !seen[s] {
			seen[s] = true
			sans = append(sans, s)
		}
	}

	// Extract host from listenAddr (e.g. "10.0.0.1:9445" → "10.0.0.1").
	host, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		// Might be just a host without port.
		host = listenAddr
	}
	// Don't add wildcard addresses as SANs.
	if host != "" && host != "0.0.0.0" && host != "::" {
		add(host)
	}
	// Always include localhost and the CN "server" so TLS ServerName
	// verification works (Go ignores CN when SANs are present).
	add("server")
	add("127.0.0.1")
	add("localhost")

	for _, s := range extra {
		add(s)
	}
	return sans
}

// EffectiveAllowedPaths returns the allowed-path list the session policy
// should enforce: the resolved $HOME directory is always included so agent
// startup is safe-by-default even with no allowed_paths configured, and any
// explicitly configured entries extend rather than replace it. Without this,
// an empty configured list means bridge.Policy.ValidateRepoPath allows every
// path on the filesystem (see its own "no patterns configured" fast path),
// which is the opposite of what a safe default should be for a tool that
// hands an AI agent a working directory to operate in.
//
// It errors rather than silently falling back to an unrestricted policy if
// $HOME cannot be resolved: a caller that ignored the error and used only
// `configured` would, with no configured paths either, pass an empty slice
// to bridge.Policy and end up installing exactly the unrestricted policy
// this function exists to prevent. Callers must fail startup on error.
func EffectiveAllowedPaths(configured []string) ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve $HOME for the default session allow-list: %w", err)
	}
	if home == "" {
		return nil, errors.New("resolve $HOME for the default session allow-list: empty result")
	}
	paths := make([]string, 0, len(configured)+1)
	paths = append(paths, home)
	paths = append(paths, configured...)
	return paths, nil
}

func localDialAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "0.0.0.0", "":
		return net.JoinHostPort("127.0.0.1", port)
	case "::":
		return net.JoinHostPort("::1", port)
	default:
		return addr
	}
}

// Addr returns the listener address (unix socket path or TCP address).
func (s *Server) Addr() string {
	return s.listener.Addr().String()
}

// Target returns the gRPC dial target for this server.
func (s *Server) Target() string {
	addr := s.listener.Addr()
	if addr.Network() == "unix" {
		return "unix://" + addr.String()
	}
	return addr.String()
}

// CertProvider returns the v1.1 CertificateProvider, if one was constructed
// during startup. Returns nil when the server is running with legacy config
// or in local mode.
func (s *Server) CertProvider() certprovider.CertificateProvider {
	return s.certProvider
}

// Stop gracefully shuts down the server and cleans up state files.
func (s *Server) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true

	s.logger.Info("stopping local server")
	if s.reloadCancel != nil {
		s.reloadCancel()
		<-s.reloadDone
	}

	// Cancel the background cert renewal goroutine if running.
	if s.renewCancel != nil {
		s.renewCancel()
	}
	directGRPC := s.stopDirectListener()

	// Stop accepting new RPCs, then gracefully drain provider sessions so
	// long-lived AttachSession streams can finish before the gRPC server exits.
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		if directGRPC != nil {
			wg.Go(directGRPC.GracefulStop)
		}
		s.grpcServer.GracefulStop()
		wg.Wait()
		close(done)
	}()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), sessionDrainShutdownTimeout)
	if err := s.supervisor.Shutdown(shutdownCtx); err != nil {
		s.logger.Warn("graceful session shutdown timed out, forced remaining sessions", "error", err)
	}
	cancel()
	// Session draining must not wait behind a stalled certificate authority.
	// Renewal HTTP requests observe the canceled lifetime; bound the join as a
	// safeguard against an SDK operation that does not promptly return.
	if s.renewDone != nil {
		select {
		case <-s.renewDone:
		case <-time.After(5 * time.Second):
			s.logger.Warn("certificate renewal did not stop within shutdown budget")
		}
	}
	s.directMu.Lock()
	directDone := s.directDone
	s.directMu.Unlock()
	if directDone != nil {
		select {
		case <-directDone:
		case <-time.After(5 * time.Second):
			s.logger.Warn("direct listener recovery did not stop within shutdown budget")
		}
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		s.logger.Warn("grpc graceful shutdown timed out, forcing stop")
		if directGRPC != nil {
			directGRPC.Stop()
		}
		s.grpcServer.Stop()
	}

	s.supervisor.Close()
	_ = s.listener.Close()
	if s.store != nil {
		if err := s.store.Close(); err != nil {
			s.logger.Warn("close session store", "error", err)
		}
	}

	// Clean up state files.
	_ = os.Remove(filepath.Join(s.stateDir, "server.pid"))
	_ = os.Remove(filepath.Join(s.stateDir, "server.addr"))
	_ = os.Remove(filepath.Join(s.stateDir, "server.mode"))
	_ = os.Remove(filepath.Join(s.stateDir, "server.name"))
	removeDirectListenerStatus(s.stateDir)
	_ = os.Remove(filepath.Join(s.stateDir, "server.sock"))
	_ = os.Remove(filepath.Join(s.stateDir, "server.lock"))
}

// ensureExplicitServerCertFresh checks whether an externally-managed TLS
// certificate (CABundlePath/TLSCertPath/TLSKeyPath) is expired or approaching
// expiry. Unlike the auto-generated and Step CA-issued server certificates,
// an explicit certificate's SAN set is not compared against serverSANs: it
// is owned and issued by an external party, bridgectl's own `--san` flag has
// no bearing on its content, and the caller derives tlsServerName from the
// certificate itself (see serverNameFromCert) rather than from serverSANs.
func ensureExplicitServerCertFresh(mat *PKIMaterial, serverSANs []string, logger *slog.Logger, stepCA *StepCAConfig) error {
	notBefore, notAfter, err := ServerCertExpiry(mat.ServerCertPath)
	if err != nil {
		if stepCA == nil || stepCA.URL == "" {
			return fmt.Errorf("read explicit TLS certificate %q: %w", mat.ServerCertPath, err)
		}
		logger.Warn("explicit TLS certificate unreadable, requesting replacement from Step CA",
			"cert", mat.ServerCertPath,
			"error", err,
		)
		if err := RenewServerCertMaterial(mat, serverSANs, logger, stepCA, 0); err != nil {
			return fmt.Errorf("renew explicit TLS certificate %q: %w", mat.ServerCertPath, err)
		}
		return nil
	}

	lifetime := notAfter.Sub(notBefore)
	remaining := time.Until(notAfter)
	renewThreshold := lifetime / 3

	if remaining > renewThreshold {
		return nil
	}

	if stepCA == nil || stepCA.URL == "" {
		if remaining <= 0 {
			return fmt.Errorf("explicit TLS certificate %q expired at %s; configure step_ca.url and step_ca.provisioner_password_file or replace the certificate",
				mat.ServerCertPath,
				notAfter.Format(time.RFC3339),
			)
		}
		logger.Warn("explicit TLS certificate is approaching expiry but no Step CA renewal config is available",
			"cert", mat.ServerCertPath,
			"expires", notAfter.Format(time.RFC3339),
			"remaining", remaining.Round(time.Second),
		)
		return nil
	}

	if remaining <= 0 {
		logger.Warn("explicit TLS certificate has expired, renewing before serving",
			"cert", mat.ServerCertPath,
			"expired", notAfter.Format(time.RFC3339),
		)
		if err := RenewServerCertMaterial(mat, serverSANs, logger, stepCA, 0); err != nil {
			return fmt.Errorf("renew expired explicit TLS certificate %q: %w", mat.ServerCertPath, err)
		}
		return nil
	}

	logger.Info("explicit TLS certificate approaching expiry, renewing before serving",
		"cert", mat.ServerCertPath,
		"expires", notAfter.Format(time.RFC3339),
		"remaining", remaining.Round(time.Second),
	)
	if err := RenewServerCertMaterial(mat, serverSANs, logger, stepCA, 0); err != nil {
		logger.Warn("explicit TLS certificate renewal failed; continuing with current valid certificate",
			"cert", mat.ServerCertPath,
			"error", err,
		)
	}
	return nil
}

// defaultCertRenewalCheckInterval is how often the renewal loop checks cert expiry.
const defaultCertRenewalCheckInterval = 1 * time.Hour
const certRenewalRequestTimeout = 20 * time.Second

// certRenewalLoop periodically checks the server and local-client
// certificates' expiry and renews each when less than 1/3 of its total
// lifetime remains.
// Renewed certs are written to the same file paths; the CertReloader in the
// TLS config picks them up on the next handshake. Existing gRPC connections
// are unaffected — only new TLS handshakes use the renewed cert.
func (s *Server) certRenewalLoop(ctx context.Context) {
	// Check once at startup to handle already-expired certs.
	s.checkAndRenewContext(ctx)

	interval := s.certRenewalCheckInterval
	if interval <= 0 {
		interval = defaultCertRenewalCheckInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.checkAndRenewContext(ctx)
		}
	}
}

func (s *Server) checkAndRenew() {
	s.checkAndRenewContext(context.Background())
}

func (s *Server) checkAndRenewContext(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	s.renewServerCertIfNeeded(ctx)
	if ctx.Err() == nil {
		s.renewLocalClientCertIfNeeded()
	}
}

// renewLocalClientCertIfNeeded keeps the local-client cert (used by
// same-machine bridgectl commands) fresh for long-running servers.
func (s *Server) renewLocalClientCertIfNeeded() {
	if _, err := EnsureLocalClientCertFresh(s.pkiMat, s.logger); err != nil {
		s.logger.Error("cert renewal: failed to renew local-client certificate", "error", err)
	}
}

func (s *Server) renewServerCertIfNeeded(ctx context.Context) {
	if !s.manageServerCert {
		return
	}
	notBefore, notAfter, err := ServerCertExpiry(s.pkiMat.ServerCertPath)
	if err != nil {
		s.logger.Warn("cert renewal: failed to read server cert", "error", err)
		return
	}

	lifetime := notAfter.Sub(notBefore)
	remaining := time.Until(notAfter)
	renewThreshold := lifetime / 3

	if remaining > renewThreshold {
		s.logger.Debug("cert renewal: certificate still valid",
			"expires", notAfter.Format(time.RFC3339),
			"remaining", remaining.Round(time.Minute),
			"renew_at", time.Now().Add(remaining-renewThreshold).Format(time.RFC3339),
		)
		return
	}

	if remaining <= 0 {
		s.logger.Warn("cert renewal: server certificate has EXPIRED, renewing now",
			"expired", notAfter.Format(time.RFC3339),
		)
	} else {
		s.logger.Info("cert renewal: server certificate approaching expiry, renewing",
			"expires", notAfter.Format(time.RFC3339),
			"remaining", remaining.Round(time.Minute),
		)
	}

	requestCtx, cancel := context.WithTimeout(ctx, certRenewalRequestTimeout)
	defer cancel()
	if err := renewServerCertMaterialContext(requestCtx, s.pkiMat, s.serverSANs, s.logger, s.stepCA, s.certValidity); err != nil {
		s.logger.Error("cert renewal: failed to renew server certificate", "error", err)
		return
	}

	s.logger.Info("cert renewal: server certificate renewed successfully — new connections will use the new cert")
}

// listen creates the appropriate listener for the platform.
// On unix, it acquires an exclusive lockfile before replacing the socket
// to prevent a concurrent start from unlinking an active listener.
func listen(stateDir string) (net.Listener, string, error) {
	if runtime.GOOS == "windows" {
		// Windows: use TCP on localhost with a random port.
		// NOTE: local mode disables TLS/JWT, so any local process that
		// discovers the port can call RPCs. This is a known limitation;
		// consider a named pipe with ACLs for hardened Windows support.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, "", err
		}
		return ln, ln.Addr().String(), nil
	}

	// Unix socket for macOS and Linux.
	sockPath := filepath.Join(stateDir, "server.sock")
	lockPath := filepath.Join(stateDir, "server.lock")

	// Acquire an exclusive lockfile so concurrent starts don't race on
	// socket removal. The lock is released when the file is closed (on
	// process exit or when Stop removes the socket).
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, "", fmt.Errorf("open lockfile: %w", err)
	}
	if err := acquireLock(lockFile); err != nil {
		_ = lockFile.Close()
		return nil, "", fmt.Errorf("acquire lock (another server starting?): %w", err)
	}

	// Safe to remove a stale socket now that we hold the lock.
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = lockFile.Close()
		return nil, "", err
	}
	// Wrap the listener so it holds a reference to the lockfile. The flock
	// is released when Close() is called (via Server.Stop or process exit).
	return &lockedListener{Listener: ln, lockFile: lockFile}, sockPath, nil
}

// lockedListener wraps a net.Listener and holds a reference to a lockfile.
// Closing the listener also closes the lockfile, releasing the flock.
type lockedListener struct {
	net.Listener
	lockFile *os.File
}

func (l *lockedListener) Close() error {
	listenerErr := l.Listener.Close()
	lockErr := l.lockFile.Close()
	if listenerErr != nil {
		return listenerErr
	}
	return lockErr
}

// IsServerRunning checks if a local server is already running by probing
// the socket/address file.
func IsServerRunning(stateDir string) bool {
	if stateDir == "" {
		stateDir = StateDir()
	}
	target := discoverTarget(stateDir, time.Time{})
	if target == "" {
		return false
	}
	mode := DiscoverMode(stateDir)
	return probeHealth(target, mode, stateDir, time.Time{})
}

// DiscoverTarget returns the gRPC dial target and mode for an existing
// local server. Returns empty target if none is found/reachable.
func DiscoverTarget(stateDir string) (target string, mode ServerMode) {
	return DiscoverTargetBefore(stateDir, time.Time{})
}

// DiscoverTargetBefore is DiscoverTarget with a deadline shared by every probe
// it makes. A zero deadline leaves each probe with only its own timeout.
func DiscoverTargetBefore(stateDir string, deadline time.Time) (target string, mode ServerMode) {
	if stateDir == "" {
		stateDir = StateDir()
	}
	target = discoverTarget(stateDir, deadline)
	if target == "" {
		return "", ModeLocal
	}
	mode = DiscoverMode(stateDir)
	if !probeHealth(target, mode, stateDir, deadline) {
		return "", ModeLocal
	}
	return target, mode
}

// IsServerListening checks whether a recorded local endpoint accepts a
// connection, without requiring gRPC health or valid client credentials.
func IsServerListening(stateDir string) bool {
	if stateDir == "" {
		stateDir = StateDir()
	}
	mode := DiscoverMode(stateDir)
	if !IsSecureMode(mode) {
		if conn, err := net.DialTimeout("unix", filepath.Join(stateDir, "server.sock"), 500*time.Millisecond); err == nil {
			_ = conn.Close()
			return true
		}
	}
	addrData, err := os.ReadFile(filepath.Join(stateDir, "server.addr"))
	if err != nil {
		return false
	}
	addr := strings.TrimSpace(string(addrData))
	if addr == "" {
		return false
	}
	network := "tcp"
	if strings.HasPrefix(addr, "/") {
		network = "unix"
	}
	conn, err := net.DialTimeout(network, addr, 500*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func discoverTarget(stateDir string, deadline time.Time) string {
	// Check the mode file first to avoid a stale unix socket from a
	// previous crashed local-mode server masking a running secure server.
	mode := DiscoverMode(stateDir)

	if IsSecureMode(mode) {
		// Secure mode (TLS or mTLS) uses TCP — read the addr file directly.
		addrData, err := os.ReadFile(filepath.Join(stateDir, "server.addr"))
		if err != nil {
			return ""
		}
		addr := strings.TrimSpace(string(addrData))
		if addr != "" {
			return addr
		}
	}

	// Local mode: try unix socket first, but only if the server is healthy.
	sockPath := filepath.Join(stateDir, "server.sock")
	if _, err := os.Stat(sockPath); err == nil {
		target := "unix://" + sockPath
		if probeHealth(target, mode, stateDir, deadline) {
			return target
		}
	}
	// Fall back to TCP address file (Windows local mode), probing for health.
	addrData, err := os.ReadFile(filepath.Join(stateDir, "server.addr"))
	if err == nil {
		if addr := strings.TrimSpace(string(addrData)); addr != "" {
			if strings.HasPrefix(addr, "/") {
				addr = "unix://" + addr
			}
			if probeHealth(addr, mode, stateDir, deadline) {
				return addr
			}
		}
	}

	return ""
}

// healthProbeTimeout bounds one health probe. A stopped server refuses the
// connection at once, so only a live but slow server uses the full time.
const healthProbeTimeout = 10 * time.Second

// ErrHealthTimeout reports that the recorded server did not answer in time.
// It says nothing about whether the credentials are valid.
var ErrHealthTimeout = errors.New("health probe timed out")

// SecureHealthError probes the recorded secure server once, within timeout, and
// returns why it failed. Local mode is rejected because its discovery probes
// several endpoints with their own timeouts.
func SecureHealthError(stateDir string, timeout time.Duration) error {
	if stateDir == "" {
		stateDir = StateDir()
	}
	mode := DiscoverMode(stateDir)
	if !IsSecureMode(mode) {
		return errors.New("no secure server is recorded")
	}
	addr, err := os.ReadFile(filepath.Join(stateDir, "server.addr"))
	if err != nil {
		return fmt.Errorf("read secure server address: %w", err)
	}
	target := strings.TrimSpace(string(addr))
	if target == "" {
		return errors.New("no secure server address is recorded")
	}
	return checkHealth(target, mode, stateDir, timeout)
}

func probeHealth(target string, mode ServerMode, stateDir string, deadline time.Time) bool {
	timeout := healthProbeTimeout
	if !deadline.IsZero() {
		timeout = min(timeout, time.Until(deadline))
	}
	return timeout > 0 && checkHealth(target, mode, stateDir, timeout) == nil
}

func checkHealth(target string, mode ServerMode, stateDir string, timeout time.Duration) error {
	var dialOpts []grpc.DialOption

	switch {
	case IsMutualTLS(mode):
		mat := LoadPKIMaterial(stateDir)
		tlsCfg, err := auth.ClientTLSConfig(auth.TLSConfig{
			CABundlePath: mat.CABundlePath,
			CertPath:     mat.LocalClientCert,
			KeyPath:      mat.LocalClientKey,
			ServerName:   DiscoverServerName(stateDir),
		})
		if err != nil {
			return err
		}
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	case mode == ModeTLS:
		mat := LoadPKIMaterial(stateDir)
		tlsCfg, err := auth.ClientTLSOnlyConfig(auth.TLSConfig{
			CABundlePath: mat.CABundlePath,
			ServerName:   DiscoverServerName(stateDir),
		})
		if err != nil {
			return err
		}
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	default:
		dialOpts = append(dialOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	conn, err := grpc.NewClient(target, dialOpts...)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	client := bridgev1.NewBridgeServiceClient(conn)
	_, err = client.Health(ctx, &bridgev1.HealthRequest{})
	if status.Code(err) == codes.DeadlineExceeded {
		return fmt.Errorf("%w after %s", ErrHealthTimeout, timeout)
	}
	return err
}

// providerDef describes a provider that can be auto-detected.
type providerDef struct {
	ID             string
	Binary         string
	Args           []string
	StartupTimeout time.Duration
	StartupProbe   string
	PromptPattern  string
	RequiredEnv    []string
	StreamJSON     bool
}

// providerBinaries lists the distinct binaries of the configured and known
// providers, for resolving them all in parallel.
func providerBinaries(configured map[string]config.ProviderConfig) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(b string) {
		if b != "" && !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	for _, pc := range configured {
		add(pc.Binary)
	}
	for _, pd := range knownProviders() {
		add(pd.Binary)
	}
	return out
}

// detectProviders returns the known providers whose binary is available,
// preferring a working copy in the provider runtime over PATH.
func detectProviders(resolver *providerBinaryResolver) []providerDef {
	var found []providerDef
	for _, pd := range knownProviders() {
		pd.Binary = resolver.resolve(context.Background(), pd.Binary)
		if _, err := exec.LookPath(pd.Binary); err != nil {
			continue
		}
		found = append(found, pd)
	}
	return found
}

func knownProviders() []providerDef {
	return []providerDef{
		{
			ID:             "claude",
			Binary:         "claude",
			Args:           []string{"--verbose"},
			StartupTimeout: 60 * time.Second,
			StartupProbe:   "prompt",
			PromptPattern:  `(?m)(❯|>\s*$)`,
			// No RequiredEnv: local-server mode relies on native CLI auth
			// (e.g. claude auth login). Env vars are still forwarded to the
			// subprocess if present in the environment.
		},
		{
			ID:             "codex",
			Binary:         "codex",
			Args:           nil,
			StartupTimeout: 60 * time.Second,
			StartupProbe:   "prompt",
			PromptPattern:  `(?m)(>\s*$|›)`,
		},
		{
			// Compatibility alias: ordinary codex also uses structured
			// app-server reporting. transport: stdio explicitly opts out.
			ID:             "codex-app-server",
			Binary:         "codex",
			Args:           nil,
			StartupTimeout: 60 * time.Second,
			StartupProbe:   "prompt",
			PromptPattern:  `(?m)(>\s*$|›)`,
		},
		{
			ID:             "opencode",
			Binary:         "opencode",
			Args:           []string{"--standalone"},
			StartupTimeout: 60 * time.Second,
			StartupProbe:   "output",
			PromptPattern:  `❯`,
		},
		{
			ID:             "gemini",
			Binary:         "agy",
			Args:           nil,
			StartupTimeout: 60 * time.Second,
			StartupProbe:   "prompt",
			PromptPattern:  `^\s*>\s*$`,
		},
	}
}

// KnownProviderIDs returns the built-in provider IDs eligible for a
// top-level CLI shortcut (`bridgectl <provider>`, issue #238) — the full
// knownProviders() catalog, unfiltered by exec.LookPath so a shortcut is
// available before the provider CLI is even installed, minus internal
// compatibility aliases such as "codex-app-server" that share a real
// provider's binary and would be a confusing duplicate shortcut.
func KnownProviderIDs() []string {
	seenBinary := make(map[string]bool)
	var ids []string
	for _, pd := range knownProviders() {
		if strings.Contains(pd.ID, "-app-server") {
			continue
		}
		if seenBinary[pd.Binary] {
			continue
		}
		seenBinary[pd.Binary] = true
		ids = append(ids, pd.ID)
	}
	return ids
}

// DiscoverProviderIDs reports the provider IDs a local server would register
// from the given config, the provider runtime, and the caller's PATH, without
// starting a server or running provider health checks. Runtime binaries get
// the same --version check the server uses to choose them. An empty
// configPath uses auto-detection alone.
func DiscoverProviderIDs(configPath string) ([]string, error) {
	var configured map[string]config.ProviderConfig
	var providerRoot string
	if configPath != "" {
		cfg, err := config.Load(configPath)
		if err != nil {
			return nil, fmt.Errorf("load config %q: %w", configPath, err)
		}
		configured = cfg.Providers
		providerRoot = cfg.Runtime.ProviderRoot
	}

	seen := make(map[string]bool)
	for id := range configured {
		seen[id] = true
	}
	resolver := newProviderBinaryResolver(runtimeProviderRoot(providerRoot), nil)
	resolver.warm(context.Background(), providerBinaries(configured))
	for _, pd := range detectProviders(resolver) {
		seen[pd.ID] = true
	}
	for _, agent := range []string{"codex", "claude"} {
		if pc, explicit := configured[agent]; explicit {
			if pc.StreamJSON || pc.Transport == "opencode_server" {
				continue
			}
		} else if !seen[agent] {
			continue
		}
		seen[agent+"-review"] = true
		seen[agent+"-edit"] = true
	}
	seen["echo"] = true

	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	return ids, nil
}

func generateInstanceID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "unknown"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// redactingHandler wraps an existing slog.Handler and redacts string values
// in log messages and attributes. It preserves the wrapped handler's output
// format and configured log level.
type redactingHandler struct {
	inner    slog.Handler
	redactor *redact.Redactor
}

func (h *redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	r2 := slog.NewRecord(r.Time, r.Level, h.redactor.Redact(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		r2.AddAttrs(h.redactAttr(a))
		return true
	})
	return h.inner.Handle(ctx, r2)
}

func (h *redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	redacted := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		redacted[i] = h.redactAttr(a)
	}
	return &redactingHandler{inner: h.inner.WithAttrs(redacted), redactor: h.redactor}
}

func (h *redactingHandler) WithGroup(name string) slog.Handler {
	return &redactingHandler{inner: h.inner.WithGroup(name), redactor: h.redactor}
}

func (h *redactingHandler) redactAttr(a slog.Attr) slog.Attr {
	if a.Value.Kind() == slog.KindString {
		a.Value = slog.StringValue(h.redactor.Redact(a.Value.String()))
	}
	return a
}
