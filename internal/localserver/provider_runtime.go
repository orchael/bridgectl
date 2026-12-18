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
const providerProbeWaitDelay = 500 * time.Millisecond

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
// runtime copy exists and answers --version. Otherwise it returns binary
// unchanged so the caller keeps its PATH lookup. Paths (absolute or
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
		if err := probeProviderVersion(ctx, candidate); err != nil {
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

// runtimeBinaryCandidate returns the launcher for name in binDir, or "" when
// none is usable. npm and pnpm create .cmd launchers on Windows, where file
// mode bits do not mark executables.
func runtimeBinaryCandidate(binDir, name string) string {
	if runtime.GOOS == "windows" {
		for _, ext := range []string{".cmd", ".exe"} {
			path := filepath.Join(binDir, name+ext)
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				return path
			}
		}
		return ""
	}
	path := filepath.Join(binDir, name)
	if info, err := os.Stat(path); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		return path
	}
	return ""
}

func probeProviderVersion(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, providerVersionProbeTimeout)
	defer cancel()
	cmd, err := probeCommand(ctx, path)
	if err != nil {
		return err
	}
	// The credential-free probe env keeps --version from validating
	// provider credentials over the network.
	cmd.Env = append(provider.VersionProbeEnv(), probePlatformEnv()...)
	cmd.Dir = filepath.Dir(path)
	// Stop waiting for output shortly after the launcher exits or is
	// killed, even if a descendant still holds the pipes open.
	cmd.WaitDelay = providerProbeWaitDelay
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	tree := newProbeTree(cmd)
	if err := cmd.Start(); err != nil {
		tree.close()
		return err
	}
	tree.attach(cmd)
	err = cmd.Wait()
	// Whatever the outcome, nothing the probe started may outlive it.
	tree.close()
	if err != nil {
		if msg := firstLine(out.String()); msg != "" {
			return &probeError{err: err, msg: msg}
		}
		return err
	}
	return nil
}

// probeCommand builds the --version command. Windows .cmd launchers run
// through an absolute cmd.exe so the probe does not depend on PATH.
func probeCommand(ctx context.Context, path string) (*exec.Cmd, error) {
	if runtime.GOOS == "windows" && strings.EqualFold(filepath.Ext(path), ".cmd") {
		interpreter, err := windowsCommandInterpreter(os.Getenv)
		if err != nil {
			return nil, err
		}
		return exec.CommandContext(ctx, interpreter, "/c", path, "--version"), nil
	}
	return exec.CommandContext(ctx, path, "--version"), nil
}

// windowsCommandInterpreter returns an absolute cmd.exe from ComSpec, or from
// SystemRoot\System32 when ComSpec is unset or not absolute.
func windowsCommandInterpreter(getenv func(string) string) (string, error) {
	if comspec := getenv("ComSpec"); comspec != "" && filepath.IsAbs(comspec) {
		if _, err := os.Stat(comspec); err == nil {
			return comspec, nil
		}
	}
	if root := getenv("SystemRoot"); root != "" {
		path := filepath.Join(root, "System32", "cmd.exe")
		if _, err := os.Stat(path); err == nil {
			return path, nil
		}
	}
	return "", errors.New("cmd.exe not found via ComSpec or SystemRoot")
}

// probePlatformEnv adds the variables Windows needs to run cmd.exe and
// system DLLs; the shared probe env carries only portable variables.
func probePlatformEnv() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	var env []string
	for _, key := range []string{"SystemRoot", "ComSpec", "PATHEXT"} {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	return env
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
