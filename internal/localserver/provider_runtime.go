package localserver

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/orchael/bridgectl/internal/config"
	"github.com/orchael/bridgectl/internal/provider"
)

// providerVersionProbeTimeout bounds the --version check that decides whether
// a provider runtime binary is usable. Probes run in parallel before the
// server opens its listener, so timeout plus providerProbeWaitDelay must stay
// well inside the 5s that auto-start waits for the listener.
var providerVersionProbeTimeout = 3 * time.Second

// providerProbeWaitDelay bounds how long a probe waits for its output pipes
// to close after the launcher exits or is killed.
var providerProbeWaitDelay = 500 * time.Millisecond

// providerBinaryResolver maps bare provider binary names to the copy in the
// managed provider runtime ({root}/node_modules/.bin) when that copy works,
// so CLIs installed by `bridgectl update agents` are launched without
// depending on the daemon's PATH. Each name is probed at most once per
// resolver, which lives for one server start.
type providerBinaryResolver struct {
	root   string
	logger *slog.Logger

	mu      sync.Mutex
	entries map[string]*resolvedBinary
}

type resolvedBinary struct {
	once sync.Once
	path string
}

func newProviderBinaryResolver(root string, logger *slog.Logger) *providerBinaryResolver {
	return &providerBinaryResolver{root: root, logger: logger, entries: make(map[string]*resolvedBinary)}
}

// runtimeProviderRoot returns the configured provider root, or the shared
// default runtime directory when none is configured.
func runtimeProviderRoot(configured string) string {
	if configured != "" {
		return configured
	}
	return config.DefaultProviderRoot()
}

// warm resolves every binary concurrently, so startup waits for the slowest
// probe rather than the sum of all probes.
func (r *providerBinaryResolver) warm(ctx context.Context, binaries []string) {
	var wg sync.WaitGroup
	for _, binary := range binaries {
		wg.Add(1)
		go func(binary string) {
			defer wg.Done()
			r.resolve(ctx, binary)
		}(binary)
	}
	wg.Wait()
}

// resolve returns the absolute runtime path for a bare binary name when the
// runtime copy exists and answers --version, or is slow to answer and PATH has
// no copy. Otherwise it returns binary unchanged so the caller keeps its PATH
// lookup. Paths (absolute or
// relative) are never rewritten.
func (r *providerBinaryResolver) resolve(ctx context.Context, binary string) string {
	if r == nil || r.root == "" || binary == "" || strings.ContainsAny(binary, `/\`) {
		return binary
	}
	r.mu.Lock()
	entry, ok := r.entries[binary]
	if !ok {
		entry = &resolvedBinary{path: binary}
		r.entries[binary] = entry
	}
	r.mu.Unlock()
	entry.once.Do(func() {
		candidate := runtimeBinaryCandidate(filepath.Join(r.root, "node_modules", ".bin"), binary)
		if candidate == "" {
			return
		}
		err := probeProviderVersion(ctx, candidate)
		if errors.Is(err, errProbeTimedOut) {
			// A loaded machine can make a working CLI slow, but it can also
			// hide a broken install. Prefer a copy on PATH when there is
			// one; otherwise launch the runtime copy, so a slow start never
			// hides a provider until the next restart.
			if pathCopy, lookErr := exec.LookPath(binary); lookErr == nil {
				if r.logger != nil {
					r.logger.Warn("provider runtime binary was slow to answer its version check; using PATH instead",
						"binary", binary, "runtime_path", candidate, "path_copy", pathCopy, "timeout", providerVersionProbeTimeout)
				}
				return
			}
			if r.logger != nil {
				r.logger.Warn("provider runtime binary was slow to answer its version check; using it anyway",
					"binary", binary, "runtime_path", candidate, "timeout", providerVersionProbeTimeout)
			}
			entry.path = candidate
			return
		}
		if err != nil {
			if r.logger != nil {
				r.logger.Warn("provider runtime binary failed its version check; using PATH instead",
					"binary", binary, "runtime_path", candidate, "error", err)
			}
			return
		}
		entry.path = candidate
	})
	return entry.path
}

// runtimeBinaryCandidate returns the executable launcher for name in binDir,
// or "" when none is usable. Runtime resolution is Unix-only: Windows cannot
// run PTY provider sessions, and its .cmd launchers would fail provider
// health and launch handling, so Windows keeps resolving providers on PATH.
func runtimeBinaryCandidate(binDir, name string) string {
	if runtime.GOOS == "windows" {
		return ""
	}
	path := filepath.Join(binDir, name)
	if info, err := os.Stat(path); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		return path
	}
	return ""
}

// maxProbeOutput caps how much probe output is kept for diagnostics; the
// rest is drained and discarded so a noisy launcher cannot grow daemon
// memory before its timeout.
const maxProbeOutput = 4 << 10

// errProbeTimedOut marks a probe killed by its own timeout rather than one
// whose binary exited with an error.
var errProbeTimedOut = errors.New("version check timed out")

type timeoutError struct{ err error }

func (e *timeoutError) Error() string   { return e.err.Error() + " (" + errProbeTimedOut.Error() + ")" }
func (e *timeoutError) Unwrap() []error { return []error{e.err, errProbeTimedOut} }

func probeProviderVersion(parent context.Context, path string) error {
	ctx, cancel := context.WithTimeout(parent, providerVersionProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	// The credential-free probe env keeps --version from validating
	// provider credentials over the network.
	cmd.Env = provider.VersionProbeEnv()
	cmd.Dir = filepath.Dir(path)
	// Stop waiting for output shortly after the launcher exits or is
	// killed, even if a descendant still holds the pipes open.
	cmd.WaitDelay = providerProbeWaitDelay
	out := NewCappedBuffer(maxProbeOutput)
	cmd.Stdout = out
	cmd.Stderr = out
	tree := NewProbeTree(cmd)
	err := cmd.Run()
	// Whatever the outcome, nothing the probe started may outlive it.
	tree.Close()
	if err != nil {
		if ps := cmd.ProcessState; ps != nil && ps.Exited() {
			// The launcher exited on its own, so its status decides. A
			// successful exit whose only error is a descendant holding
			// the output pipes past WaitDelay is cleanup, not a failure;
			// a non-zero exit stays a failure however long the pipes
			// were held.
			if ps.Success() && errors.Is(err, exec.ErrWaitDelay) {
				return nil
			}
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) && parent.Err() == nil {
			// Still running when the probe's own deadline killed it:
			// slow, not broken. A caller cancelling says nothing about
			// the binary.
			err = &timeoutError{err: err}
		}
	}
	if err != nil {
		if msg := firstLine(out.String()); msg != "" {
			return &probeError{err: err, msg: msg}
		}
		return err
	}
	return nil
}

// CappedBuffer keeps the first limit bytes written and discards the rest
// while still reporting every write as successful, so the writer keeps
// draining the child's output.
type CappedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

// NewCappedBuffer returns a buffer that keeps at most limit bytes.
func NewCappedBuffer(limit int) *CappedBuffer { return &CappedBuffer{limit: limit} }

func (b *CappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.limit - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *CappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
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
