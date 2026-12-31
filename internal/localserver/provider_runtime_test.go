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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeRuntimeBinary installs a fake CLI into root/node_modules/.bin. A
// healthy one answers --version; a broken one exits non-zero, like an npm
// package whose postinstall never ran.
func writeRuntimeBinary(t *testing.T, root, name string, healthy bool) string {
	t.Helper()
	dir := filepath.Join(root, "node_modules", ".bin")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	skipWithoutShellFixtures(t)
	script := "#!/bin/sh\necho 1.0.0\nexit 0\n"
	if !healthy {
		script = "#!/bin/sh\necho 'postinstall script was not run' >&2\nexit 1\n"
	}
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return path
}

func TestProviderBinaryResolver(t *testing.T) {
	skipWithoutShellFixtures(t)
	root := t.TempDir()
	healthy := writeRuntimeBinary(t, root, "codex", true)
	writeRuntimeBinary(t, root, "claude", false)
	require.NoError(t, os.WriteFile(filepath.Join(root, "node_modules", ".bin", "noexec"), []byte("x"), 0o644))

	tests := []struct {
		name, root, binary, want string
		warn                     bool
	}{
		{name: "healthy runtime binary", root: root, binary: "codex", want: healthy},
		{name: "broken runtime binary falls back", root: root, binary: "claude", want: "claude", warn: true},
		{name: "missing runtime binary", root: root, binary: "opencode", want: "opencode"},
		{name: "non-executable runtime file", root: root, binary: "noexec", want: "noexec"},
		{name: "absolute binary unchanged", root: root, binary: "/usr/bin/codex", want: "/usr/bin/codex"},
		{name: "relative binary unchanged", root: root, binary: "./node_modules/.bin/codex", want: "./node_modules/.bin/codex"},
		{name: "no runtime root", root: "", binary: "codex", want: "codex"},
		{name: "empty binary", root: root, binary: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			r := newProviderBinaryResolver(tt.root, slog.New(slog.NewTextHandler(&logs, nil)))
			assert.Equal(t, tt.want, r.resolve(context.Background(), tt.binary))
			if tt.warn {
				assert.Contains(t, logs.String(), "provider runtime binary failed its version check")
			} else {
				assert.Empty(t, logs.String())
			}
		})
	}
}

func TestProviderBinaryResolverCachesProbe(t *testing.T) {
	skipWithoutShellFixtures(t)
	root := t.TempDir()
	path := writeRuntimeBinary(t, root, "codex", true)
	r := newProviderBinaryResolver(root, nil)
	require.Equal(t, path, r.resolve(context.Background(), "codex"))
	// Break the binary: a cached result must not re-probe.
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	assert.Equal(t, path, r.resolve(context.Background(), "codex"))
}

func TestDetectProvidersUsesRuntimeWhenAbsentFromPath(t *testing.T) {
	skipWithoutShellFixtures(t)
	root := t.TempDir()
	path := writeRuntimeBinary(t, root, "codex", true)
	t.Setenv("PATH", t.TempDir())

	found := detectProviders(newProviderBinaryResolver(root, nil))
	byID := map[string]string{}
	for _, pd := range found {
		byID[pd.ID] = pd.Binary
	}
	assert.Equal(t, path, byID["codex"])
	assert.Equal(t, path, byID["codex-app-server"])
	assert.NotContains(t, byID, "claude")
}

func TestStartRegistersRuntimeOnlyCodex(t *testing.T) {
	skipWithoutShellFixtures(t)
	fakeCodexCredentials(t)
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("PATH", t.TempDir())
	runtimeRoot := filepath.Join(dataHome, "bridgectl", "providers")
	writeRuntimeBinary(t, runtimeRoot, "codex", true)
	opencodePath := writeRuntimeBinary(t, runtimeRoot, "opencode", true)

	srv, err := Start(Config{StateDir: t.TempDir(), Logger: testLogger()})
	require.NoError(t, err)
	defer srv.Stop()
	for _, id := range []string{"codex", "codex-app-server", "codex-edit", "codex-review", "opencode"} {
		assert.Contains(t, registeredProviders(srv), id)
	}
	p, err := srv.registry.Get("codex")
	require.NoError(t, err)
	require.NoError(t, p.Health(context.Background()))
	// opencode uses plain stdio, so BuildCommand shows the launched path
	// without starting a Codex companion app-server.
	oc, err := srv.registry.Get("opencode")
	require.NoError(t, err)
	cmd, err := oc.BuildCommand(context.Background(), bridge.SessionConfig{RepoPath: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, opencodePath, cmd.Path, "sessions must launch the runtime binary")
}

func TestStartConfiguredProviderRootOverridesDefault(t *testing.T) {
	skipWithoutShellFixtures(t)
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("PATH", t.TempDir())
	writeRuntimeBinary(t, filepath.Join(dataHome, "bridgectl", "providers"), "claude", true)
	customRoot := t.TempDir()
	writeRuntimeBinary(t, customRoot, "codex", true)

	configPath := filepath.Join(t.TempDir(), "bridge.yaml")
	require.NoError(t, os.WriteFile(configPath, []byte("runtime:\n  provider_root: "+customRoot+"\n"), 0o600))
	srv, err := Start(Config{StateDir: t.TempDir(), ConfigPath: configPath, Logger: testLogger()})
	require.NoError(t, err)
	defer srv.Stop()
	ids := registeredProviders(srv)
	assert.Contains(t, ids, "codex")
	assert.NotContains(t, ids, "claude", "default runtime must not be used when provider_root is configured")
}

func TestStartConfigProviderBareBinaryUsesRuntime(t *testing.T) {
	skipWithoutShellFixtures(t)
	fakeCodexCredentials(t)
	root := t.TempDir()
	path := writeRuntimeBinary(t, root, "codex", true)
	t.Setenv("PATH", t.TempDir())
	configPath := filepath.Join(t.TempDir(), "bridge.yaml")
	yaml := "runtime:\n  provider_root: " + root + "\nproviders:\n  codex:\n    binary: codex\n    transport: stdio\n    startup_probe: none\n"
	require.NoError(t, os.WriteFile(configPath, []byte(yaml), 0o600))

	srv, err := Start(Config{StateDir: t.TempDir(), ConfigPath: configPath, Logger: testLogger()})
	require.NoError(t, err)
	defer srv.Stop()
	for _, id := range []string{"codex", "codex-review"} {
		p, err := srv.registry.Get(id)
		require.NoError(t, err, id)
		require.NoError(t, p.Health(context.Background()), id)
	}
	review, err := srv.registry.Get("codex-review")
	require.NoError(t, err)
	cmd, err := review.BuildCommand(context.Background(), bridge.SessionConfig{RepoPath: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, path, cmd.Path)
}

func TestDiscoverProviderIDsUsesRuntime(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("PATH", t.TempDir())
	writeRuntimeBinary(t, filepath.Join(dataHome, "bridgectl", "providers"), "codex", true)

	ids, err := DiscoverProviderIDs("")
	require.NoError(t, err)
	for _, id := range []string{"codex", "codex-edit", "codex-review"} {
		assert.Contains(t, ids, id)
	}
}

// skipWithoutShellFixtures skips tests whose fake provider CLIs are POSIX
// shell scripts, which Windows cannot execute.
func skipWithoutShellFixtures(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("runtime fixtures are POSIX shell scripts")
	}
}

// fakeCodexCredentials lets Codex Health pass without a real login, so tests
// exercise binary resolution rather than the host's Codex credentials.
func fakeCodexCredentials(t *testing.T) {
	t.Helper()
	t.Setenv("CODEX_API_KEY", "test-key")
}

func TestProbeProviderVersionBoundedWhenChildHoldsOutput(t *testing.T) {
	skipWithoutShellFixtures(t)
	path := filepath.Join(t.TempDir(), "hangs")
	// The wrapper backgrounds a child that inherits stdout and outlives it,
	// then never exits itself: the probe must still return promptly.
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nsleep 30 &\nsleep 30\n"), 0o755))
	orig := providerVersionProbeTimeout
	providerVersionProbeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { providerVersionProbeTimeout = orig })

	start := time.Now()
	err := probeProviderVersion(context.Background(), path)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 5*time.Second, "probe must not wait on descendants holding the output pipe")
}

func TestProbeProviderVersionOmitsCredentials(t *testing.T) {
	skipWithoutShellFixtures(t)
	for _, key := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "OPENAI_API_KEY", "CODEX_API_KEY"} {
		t.Setenv(key, "secret-"+strings.ToLower(key))
	}
	out := filepath.Join(t.TempDir(), "env.txt")
	path := filepath.Join(t.TempDir(), "dumpenv")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nenv > "+shellQuote(out)+"\n"), 0o755))
	require.NoError(t, probeProviderVersion(context.Background(), path))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	// Report only variable names: a failure must never print env values,
	// which on a developer machine or CI runner include real secrets.
	var leaked []string
	for _, line := range strings.Split(string(data), "\n") {
		if name, value, ok := strings.Cut(line, "="); ok && strings.HasPrefix(value, "secret-") {
			leaked = append(leaked, name)
		}
	}
	assert.Empty(t, leaked, "credential variables passed to the version probe")
}

// TestProbeNonzeroExitWithHeldPipesIsNotSlow covers a broken launcher that
// exits non-zero at once but leaves a child holding its output past the
// probe deadline: it failed, so it must not be classified as slow and win
// over a working PATH copy.
func TestProbeNonzeroExitWithHeldPipesIsNotSlow(t *testing.T) {
	skipWithoutShellFixtures(t)
	sleepPath, err := exec.LookPath("sleep")
	require.NoError(t, err)
	root := t.TempDir()
	dir := filepath.Join(root, "node_modules", ".bin")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	script := "#!/bin/sh\n" + shellQuote(sleepPath) + " 30 &\necho 'postinstall script was not run' >&2\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o755))
	// The launcher gets a generous second to exit even on a loaded runner,
	// and the held pipes are waited on well past that deadline.
	origTimeout, origDelay := providerVersionProbeTimeout, providerProbeWaitDelay
	providerVersionProbeTimeout, providerProbeWaitDelay = time.Second, 3*time.Second
	t.Cleanup(func() { providerVersionProbeTimeout, providerProbeWaitDelay = origTimeout, origDelay })

	start := time.Now()
	err = probeProviderVersion(context.Background(), filepath.Join(dir, "codex"))
	require.Greater(t, time.Since(start), providerVersionProbeTimeout, "the held pipes must outlast the probe deadline")
	require.Error(t, err)
	assert.NotErrorIs(t, err, errProbeTimedOut)
	assert.Equal(t, "codex", newProviderBinaryResolver(root, nil).resolve(context.Background(), "codex"))
}

func TestProbeKillsChildrenAfterLauncherExits(t *testing.T) {
	skipWithoutShellFixtures(t)
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	path := filepath.Join(t.TempDir(), "forks")
	// The launcher prints its version, leaves a child holding stdout, and
	// exits immediately: the child must not outlive the probe.
	script := "#!/bin/sh\nsleep 30 &\necho $! > " + shellQuote(pidFile) + "\necho 1.0.0\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	// The launcher succeeded; the child's leftover pipe is cleanup, not a
	// failed version check.
	require.NoError(t, probeProviderVersion(context.Background(), path))
	data, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return !processAlive(pid) }, 3*time.Second, 50*time.Millisecond,
		"probe child %d survived the probe", pid)
}

func TestStartWithSlowRuntimeBinariesUsesThemWithinAutoStartDeadline(t *testing.T) {
	skipWithoutShellFixtures(t)
	// Resolve sleep before PATH is replaced, so the runtime launchers really
	// hang instead of failing fast with "sleep: not found".
	sleepPath, err := exec.LookPath("sleep")
	require.NoError(t, err)
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	runtimeDir := filepath.Join(dataHome, "bridgectl", "providers", "node_modules", ".bin")
	require.NoError(t, os.MkdirAll(runtimeDir, 0o755))
	hanging := []string{"claude", "codex", "opencode", "agy"}
	for _, name := range hanging {
		script := "#!/bin/sh\n" + shellQuote(sleepPath) + " 60\n"
		require.NoError(t, os.WriteFile(filepath.Join(runtimeDir, name), []byte(script), 0o755))
	}
	// Only opencode has a PATH copy, so only opencode falls back.
	pathDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(pathDir, "opencode"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", pathDir)

	var logs syncBuffer
	start := time.Now()
	srv, err := Start(Config{StateDir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	require.NoError(t, err)
	defer srv.Stop()
	elapsed := time.Since(start)

	// Every probe hit its timeout...
	assert.GreaterOrEqual(t, elapsed, providerVersionProbeTimeout, "probes must actually hang until their timeout")
	assert.Equal(t, len(hanging), strings.Count(logs.String(), "was slow to answer its version check"), logs.String())
	assert.NotContains(t, logs.String(), "failed its version check")
	// ...in parallel, inside the 5s waitForAutoStartedServer allows.
	assert.Less(t, elapsed, 5*time.Second, "hanging runtime probes must not exceed the auto-start deadline")
	oc, err := srv.registry.Get("opencode")
	require.NoError(t, err)
	cmd, err := oc.BuildCommand(context.Background(), bridge.SessionConfig{RepoPath: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(pathDir, "opencode"), cmd.Path, "a PATH copy must win over an unverified runtime copy")
	cl, err := srv.registry.Get("claude")
	require.NoError(t, err)
	cmd, err = cl.BuildCommand(context.Background(), bridge.SessionConfig{RepoPath: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(runtimeDir, "claude"), cmd.Path, "a slow runtime copy must launch when PATH has none")
}

// TestProviderBinaryResolverUsesSlowRuntimeBinary covers a cold start on a
// loaded machine: a runtime launcher that answers --version after the probe
// timeout is launched when PATH has no copy, and yields to PATH when it does.
func TestProviderBinaryResolverUsesSlowRuntimeBinary(t *testing.T) {
	skipWithoutShellFixtures(t)
	sleepPath, err := exec.LookPath("sleep")
	require.NoError(t, err)
	root := t.TempDir()
	dir := filepath.Join(root, "node_modules", ".bin")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	slow := filepath.Join(dir, "codex")
	require.NoError(t, os.WriteFile(slow, []byte("#!/bin/sh\n"+shellQuote(sleepPath)+" 60\n"), 0o755))
	pathDir := t.TempDir()
	t.Setenv("PATH", pathDir)
	orig := providerVersionProbeTimeout
	providerVersionProbeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { providerVersionProbeTimeout = orig })

	var logs bytes.Buffer
	r := newProviderBinaryResolver(root, slog.New(slog.NewTextHandler(&logs, nil)))
	assert.Equal(t, slow, r.resolve(context.Background(), "codex"))
	assert.Contains(t, logs.String(), "provider runtime binary was slow to answer its version check; using it anyway")
	assert.NotContains(t, logs.String(), "using PATH instead")

	require.NoError(t, os.WriteFile(filepath.Join(pathDir, "codex"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	logs.Reset()
	r = newProviderBinaryResolver(root, slog.New(slog.NewTextHandler(&logs, nil)))
	assert.Equal(t, "codex", r.resolve(context.Background(), "codex"))
	assert.Contains(t, logs.String(), "was slow to answer its version check; using PATH instead")
}

// TestProviderBinaryResolverFallsBackWhenCallerCancels keeps the timeout
// rule narrow: a probe stopped because the caller gave up says nothing about
// the binary, so it falls back to PATH like any other failed check.
func TestProviderBinaryResolverFallsBackWhenCallerCancels(t *testing.T) {
	skipWithoutShellFixtures(t)
	sleepPath, err := exec.LookPath("sleep")
	require.NoError(t, err)
	root := t.TempDir()
	dir := filepath.Join(root, "node_modules", ".bin")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex"), []byte("#!/bin/sh\n"+shellQuote(sleepPath)+" 60\n"), 0o755))

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r := newProviderBinaryResolver(root, nil)
	assert.Equal(t, "codex", r.resolve(ctx, "codex"))
}

func TestProbeOutputIsCapped(t *testing.T) {
	skipWithoutShellFixtures(t)
	yes, err := exec.LookPath("yes")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "noisy")
	// Emits output nonstop until killed by the probe timeout.
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\nexec "+shellQuote(yes)+" noisy-launcher-output\n"), 0o755))
	orig := providerVersionProbeTimeout
	providerVersionProbeTimeout = 300 * time.Millisecond
	t.Cleanup(func() { providerVersionProbeTimeout = orig })

	err = probeProviderVersion(context.Background(), path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "noisy-launcher-output")
}

func TestCappedBufferKeepsPrefixAndDrains(t *testing.T) {
	b := &cappedBuffer{limit: 5}
	n, err := b.Write([]byte("abc"))
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	n, err = b.Write([]byte("defgh"))
	require.NoError(t, err)
	assert.Equal(t, 5, n, "writes past the cap must still report success")
	n, err = b.Write([]byte("ijk"))
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Equal(t, "abcde", b.String())
}

// TestStartHangingProbesAndStalledStepCAShareStartupBudget guards the sum of
// both startup waits: hanging runtime probes followed by a stalled Step CA
// must still open the local socket inside the CLI's 5s auto-start wait.
func TestStartHangingProbesAndStalledStepCAShareStartupBudget(t *testing.T) {
	skipWithoutShellFixtures(t)
	sleepPath, err := exec.LookPath("sleep")
	require.NoError(t, err)
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	runtimeDir := filepath.Join(dataHome, "bridgectl", "providers", "node_modules", ".bin")
	require.NoError(t, os.MkdirAll(runtimeDir, 0o755))
	for _, name := range []string{"claude", "codex", "opencode", "agy"} {
		require.NoError(t, os.WriteFile(filepath.Join(runtimeDir, name), []byte("#!/bin/sh\n"+shellQuote(sleepPath)+" 60\n"), 0o755))
	}
	t.Setenv("PATH", t.TempDir())

	oldJWK := requestCertJWKFn
	requestCertJWKFn = func(stepCA *StepCAConfig, _ []string, _, _ string, _ *slog.Logger) error {
		if stepCA.requestContext == nil {
			time.Sleep(10 * time.Second)
			return errors.New("stalled Step CA")
		}
		<-stepCA.requestContext.Done()
		return stepCA.requestContext.Err()
	}
	t.Cleanup(func() { requestCertJWKFn = oldJWK })

	// Scaled-down timings keep the test fast and far from CI timing noise;
	// TestStartupBudgetFitsAutoStartWait checks the production values.
	origProbe, origBudget, origCA := providerVersionProbeTimeout, startupBudget, startupStepCATimeout
	providerVersionProbeTimeout, startupBudget, startupStepCATimeout = time.Second, 1500*time.Millisecond, 4*time.Second
	t.Cleanup(func() {
		providerVersionProbeTimeout, startupBudget, startupStepCATimeout = origProbe, origBudget, origCA
	})

	stateDir := privateStateDir(t)
	cfg, rootPath := unavailableStepCAConfig(t, stateDir, writeControlConfig(t, stateDir))
	cfg.DirectListenerRetryInterval = time.Hour
	require.NoError(t, os.WriteFile(rootPath, stepCARootPEM(t), 0o644))

	start := time.Now()
	srv, err := Start(cfg)
	require.NoError(t, err)
	defer srv.Stop()
	elapsed := time.Since(start)
	assert.GreaterOrEqual(t, elapsed, providerVersionProbeTimeout, "probes must actually hang")
	// Without the shared budget this takes probe timeout + 4s CA timeout.
	assert.Less(t, elapsed, startupStepCATimeout, "the Step CA attempt must only get what the probes left of the budget")
	assert.Equal(t, ModeLocal, DiscoverMode(stateDir))
}

// TestStartupBudgetFitsAutoStartWait checks the production timings: the
// slowest parallel probe plus the minimum Step CA window fits the budget,
// and the budget fits the 5s waitForAutoStartedServer allows.
func TestStartupBudgetFitsAutoStartWait(t *testing.T) {
	const autoStartWait = 5 * time.Second
	assert.Less(t, providerVersionProbeTimeout+providerProbeWaitDelay+minStartupStepCAWindow, startupBudget+time.Nanosecond)
	assert.Less(t, startupBudget, autoStartWait)
}

// shellQuote single-quotes s for a POSIX shell script.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func TestDiscoverProviderIDsRuntimeResolutionDisabledOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-only behavior")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "node_modules", ".bin")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "codex.cmd"), []byte("@echo 1.0.0\r\n"), 0o755))
	assert.Equal(t, "codex", newProviderBinaryResolver(root, nil).resolve(context.Background(), "codex"))
}

// syncBuffer is a bytes.Buffer safe for the concurrent writes parallel
// probes make through the logger.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// processAlive reports whether pid is running. A killed child orphaned by
// the probe can linger as a zombie when PID 1 does not reap (some
// containers); signal 0 still succeeds for zombies, so on Linux the
// /proc state decides.
func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if proc.Signal(syscall.Signal(0)) != nil {
		return false
	}
	return !processIsZombie(pid)
}

func processIsZombie(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	// Format: pid (comm) state ...; comm may contain spaces or parens.
	stat := string(data)
	i := strings.LastIndexByte(stat, ')')
	if i < 0 || i+2 >= len(stat) {
		return false
	}
	return stat[i+2] == 'Z'
}

func TestProcessIsZombieParsesProcStat(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc is Linux-only")
	}
	assert.False(t, processIsZombie(os.Getpid()), "the test process is running")
}
