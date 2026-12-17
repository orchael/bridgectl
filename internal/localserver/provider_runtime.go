package localserver

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/orchael/bridgectl/internal/config"
	"github.com/orchael/bridgectl/internal/provider"
)

// providerVersionProbeTimeout bounds the --version check that decides whether
// a provider runtime binary is usable.
var providerVersionProbeTimeout = 15 * time.Second

// providerProbeWaitDelay bounds how long a timed-out probe waits for its
// output pipes to close.
const providerProbeWaitDelay = 2 * time.Second

// providerBinaryResolver maps bare provider binary names to the copy in the
// managed provider runtime ({root}/node_modules/.bin) when that copy works,
// so CLIs installed by `bridgectl update agents` are launched without
// depending on the daemon's PATH. Results are cached for the resolver's
// lifetime: resolution happens once per server start.
type providerBinaryResolver struct {
	root   string
	logger *slog.Logger

	mu    sync.Mutex
	cache map[string]string
}

func newProviderBinaryResolver(root string, logger *slog.Logger) *providerBinaryResolver {
	return &providerBinaryResolver{root: root, logger: logger, cache: make(map[string]string)}
}

// runtimeProviderRoot returns the configured provider root, or the shared
// default runtime directory when none is configured.
func runtimeProviderRoot(configured string) string {
	if configured != "" {
		return configured
	}
	return config.DefaultProviderRoot()
}

// resolve returns the absolute runtime path for a bare binary name when the
// runtime copy exists, is executable, and answers --version. Otherwise it
// returns binary unchanged so the caller keeps its PATH lookup. Paths
// (absolute or relative) are never rewritten.
func (r *providerBinaryResolver) resolve(ctx context.Context, binary string) string {
	if r == nil || r.root == "" || binary == "" || strings.ContainsRune(binary, '/') || strings.ContainsRune(binary, filepath.Separator) {
		return binary
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if resolved, ok := r.cache[binary]; ok {
		return resolved
	}
	resolved := binary
	candidate := filepath.Join(r.root, "node_modules", ".bin", binary)
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		if err := probeProviderVersion(ctx, candidate); err != nil {
			if r.logger != nil {
				r.logger.Warn("provider runtime binary failed its version check; using PATH instead",
					"binary", binary, "runtime_path", candidate, "error", err)
			}
		} else {
			resolved = candidate
		}
	}
	r.cache[binary] = resolved
	return resolved
}

func probeProviderVersion(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, providerVersionProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	// The credential-free probe env keeps --version from validating
	// provider credentials over the network.
	cmd.Env = provider.VersionProbeEnv()
	cmd.Dir = filepath.Dir(path)
	isolateProbe(cmd)
	// Stop waiting for output shortly after cancellation even if a
	// descendant still holds the pipes open.
	cmd.WaitDelay = providerProbeWaitDelay
	out, err := cmd.CombinedOutput()
	if err != nil {
		if msg := firstLine(string(out)); msg != "" {
			return &probeError{err: err, msg: msg}
		}
		return err
	}
	return nil
}

type probeError struct {
	err error
	msg string
}

func (e *probeError) Error() string { return e.err.Error() + ": " + e.msg }
func (e *probeError) Unwrap() error { return e.err }

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
