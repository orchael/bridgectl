package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testProvider struct {
	id        string
	healthErr error
}

type blockedBuildProvider struct {
	testProvider
	entered chan struct{}
	release <-chan struct{}
}

func (p *blockedBuildProvider) BuildCommand(ctx context.Context, cfg SessionConfig) (*exec.Cmd, error) {
	close(p.entered)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.release:
		return p.testProvider.BuildCommand(ctx, cfg)
	}
}

func (p *testProvider) ID() string                            { return p.id }
func (p *testProvider) Binary() string                        { return "/bin/cat" }
func (p *testProvider) PromptPattern() *regexp.Regexp         { return nil }
func (p *testProvider) StartupTimeout() time.Duration         { return time.Second }
func (p *testProvider) StopGrace() time.Duration              { return 50 * time.Millisecond }
func (p *testProvider) ValidateStartup(context.Context) error { return nil }
func (p *testProvider) Health(context.Context) error          { return p.healthErr }
func (p *testProvider) Version(context.Context) (string, error) {
	return "test-provider", nil
}
func (p *testProvider) BuildCommand(ctx context.Context, cfg SessionConfig) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, "/bin/cat")
	cmd.Dir = cfg.RepoPath
	return cmd, nil
}

func TestStopContextExpiresWhileWaitingForSessionLock(t *testing.T) {
	id := "locked-session"
	ms := &managedSession{info: SessionInfo{SessionID: id, State: SessionStateRunning}}
	sup := &Supervisor{sessions: map[string]*managedSession{id: ms}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ms.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- sup.StopContext(ctx, id, false) }()
	cancel()
	ms.mu.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("late stop returned %v", err)
	}
	if ms.info.State != SessionStateRunning {
		t.Fatalf("late stop changed state to %v", ms.info.State)
	}
}

type termTrapProvider struct {
	testProvider
}

func (p *termTrapProvider) StopGrace() time.Duration { return 500 * time.Millisecond }

func (p *termTrapProvider) BuildCommand(ctx context.Context, cfg SessionConfig) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c",
		`trap 'printf "BRIDGE_TERM_OK\n"; exit 0' TERM; while true; do sleep 3600; done`)
	cmd.Dir = cfg.RepoPath
	return cmd, nil
}

type ignoreTermProvider struct {
	testProvider
}

func (p *ignoreTermProvider) StopGrace() time.Duration { return 5 * time.Second }

func (p *ignoreTermProvider) BuildCommand(ctx context.Context, cfg SessionConfig) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c",
		`trap '' TERM; printf 'BRIDGE_IGNORE_TERM_READY\n'; while true; do sleep 3600; done`)
	cmd.Dir = cfg.RepoPath
	return cmd, nil
}

type setupRunnerFunc func(context.Context, string, []string) ([]string, error)

func (f setupRunnerFunc) Prepare(ctx context.Context, repoPath string, baseEnv []string) ([]string, error) {
	return f(ctx, repoPath, baseEnv)
}

type snapshotProbe struct{ called bool }

func (p *snapshotProbe) Prepare(_ context.Context, _ string, env []string) ([]string, error) {
	return env, nil
}

func (p *snapshotProbe) SnapshotProject(_, _, _ string) (RepoSetupSnapshot, error) {
	p.called = true
	return nil, nil
}

func TestSnapshotSetupRejectsDeniedPathBeforeReadingConfig(t *testing.T) {
	allowed, denied := t.TempDir(), t.TempDir()
	policy := DefaultPolicy()
	policy.AllowedPaths = []string{allowed}
	probe := &snapshotProbe{}
	sup := NewSupervisor(NewRegistry(), policy, 1024, time.Minute, WithRepoSetupRunner(probe))
	defer sup.Close()
	cfg := SessionConfig{RepoPath: denied, ProjectID: "project"}
	if err := sup.SnapshotSetup(&cfg); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("denied path error = %v", err)
	}
	if probe.called {
		t.Fatal("read configuration from denied path")
	}
}

type fingerprintRunner struct{ value string }

func (r *fingerprintRunner) Prepare(_ context.Context, _ string, env []string) ([]string, error) {
	return env, nil
}
func (r *fingerprintRunner) Fingerprint(string) (string, error) { return r.value, nil }

type failingSecretRunner struct{}

func (failingSecretRunner) Prepare(_ context.Context, _ string, env []string) ([]string, error) {
	return env, nil
}
func (failingSecretRunner) SecretWrapper(string) ([]string, error) {
	return []string{"nonexistent-env-secrets-for-test", "--"}, nil
}

type workingWrapperRunner struct{ path string }

func (r workingWrapperRunner) Prepare(_ context.Context, _ string, env []string) ([]string, error) {
	return env, nil
}
func (r workingWrapperRunner) SecretWrapper(string) ([]string, error) {
	return []string{r.path, "--"}, nil
}

type pathInjectingWrapperRunner struct{ repoPath string }

func (r pathInjectingWrapperRunner) Prepare(_ context.Context, _ string, _ []string) ([]string, error) {
	return []string{"PATH=" + r.repoPath}, nil
}
func (r pathInjectingWrapperRunner) SecretWrapper(string) ([]string, error) {
	return []string{"env-secrets", "--"}, nil
}

func TestSecretWrapperUsesHostExecutableBeforeRepositorySetup(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(repo, "fake-wrapper-ran")
	fake := filepath.Join(repo, "env-secrets")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\ntouch "+marker+"\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	hostDir := t.TempDir()
	trusted := filepath.Join(hostDir, "env-secrets")
	if err := os.WriteFile(trusted, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", hostDir)
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithRepoSetupRunner(pathInjectingWrapperRunner{repoPath: repo}))
	defer sup.Close()
	_, err := sup.Start(context.Background(), SessionConfig{ProjectID: "p", SessionID: "safe-wrapper", RepoPath: repo, Options: map[string]string{"provider": "fake"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("repository executable was used: %v", err)
	}
}

func TestConfiguredSecretFetchFailureIsActionableAndCanBeBypassedForOneLaunch(t *testing.T) {
	repo, wrapperDir := t.TempDir(), t.TempDir()
	wrapper := filepath.Join(wrapperDir, "env-secrets")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 7\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrapperDir)
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	runner := workingWrapperRunner{path: wrapper}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithRepoSetupRunner(runner))
	defer sup.Close()

	_, err := sup.Start(context.Background(), SessionConfig{ProjectID: "p", SessionID: "failed-secret", RepoPath: repo, Options: map[string]string{"provider": "fake"}})
	if err == nil || !strings.Contains(err.Error(), SecretLoadFailureMarker) || !strings.Contains(err.Error(), "region, profile") {
		t.Fatalf("secret retrieval failure = %v", err)
	}

	info, err := sup.Start(context.Background(), SessionConfig{ProjectID: "p", SessionID: "skip-secret", RepoPath: repo, Options: map[string]string{"provider": "fake"}, SkipSecrets: true})
	if err != nil {
		t.Fatalf("one-launch bypass failed: %v", err)
	}
	sup.mu.RLock()
	ms := sup.sessions[info.SessionID]
	sup.mu.RUnlock()
	if ms == nil || ms.startConfig.SecretWrapped {
		t.Fatalf("bypass session retained secret wrapper: %+v", ms)
	}
}

func TestMissingEnvSecretsReportsInstallGuidance(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithRepoSetupRunner(failingSecretRunner{}))
	defer sup.Close()
	_, err := sup.Start(context.Background(), SessionConfig{ProjectID: "p", SessionID: "missing-env-secrets", RepoPath: t.TempDir(), Options: map[string]string{"provider": "fake"}})
	if err == nil || !strings.Contains(err.Error(), SecretLoadFailureMarker) || !strings.Contains(err.Error(), "npm install -g env-secrets") {
		t.Fatalf("missing env-secrets error = %v", err)
	}
}

type missingBinaryProvider struct {
	testProvider
	path string
}

func (p *missingBinaryProvider) BuildCommand(ctx context.Context, cfg SessionConfig) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, p.path)
	cmd.Dir, cmd.Env = cfg.RepoPath, cfg.Env
	return cmd, nil
}

func TestSecretWrappedLaunchRejectsMissingProviderExecutable(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(t.TempDir(), "wrapper")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry()
	if err := registry.Register(&missingBinaryProvider{testProvider: testProvider{id: "missing"}, path: filepath.Join(dir, "deleted-agent")}); err != nil {
		t.Fatal(err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithRepoSetupRunner(workingWrapperRunner{path: wrapper}))
	defer sup.Close()
	_, err := sup.Start(context.Background(), SessionConfig{ProjectID: "project", SessionID: "missing-agent", RepoPath: dir, Options: map[string]string{"provider": "missing"}})
	if !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("missing agent accepted with working wrapper: %v", err)
	}
}

type envHealthProvider struct {
	testProvider
	requiredKey string
}

func (p *envHealthProvider) Health(context.Context) error {
	return errors.New("HealthWithEnv was not used")
}

func (p *envHealthProvider) HealthWithEnv(_ context.Context, env []string) error {
	for _, item := range env {
		if strings.HasPrefix(item, p.requiredKey+"=") {
			return nil
		}
	}
	return errors.New("missing " + p.requiredKey)
}

type nilEnvProvider struct {
	testProvider
}

func TestStartOrReuseConcurrentMatchingLaunches(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer sup.Close()
	repo := t.TempDir()
	var wg sync.WaitGroup
	ids := make([]string, 2)
	reused := make([]bool, 2)
	errs := make([]error, 2)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			info, wasReused, err := sup.StartOrReuse(context.Background(), SessionConfig{
				ProjectID: "project-a", SessionID: fmt.Sprintf("session-%d", i),
				RepoPath: repo, Options: map[string]string{"provider": "fake"},
			})
			errs[i] = err
			if info != nil {
				ids[i] = info.SessionID
			}
			reused[i] = wasReused
		}(i)
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || ids[0] == "" || ids[0] != ids[1] {
		t.Fatalf("matching starts: ids=%v errors=%v", ids, errs)
	}
	if !reused[0] && !reused[1] {
		t.Fatalf("neither concurrent caller observed reuse: %v", reused)
	}
	info, wasReused, err := sup.StartOrReuse(context.Background(), SessionConfig{
		ProjectID: "project-a", SessionID: "session-other-provider",
		RepoPath: repo, Options: map[string]string{"provider": "missing"},
	})
	if err == nil || info != nil || wasReused {
		t.Fatalf("different provider reused session: info=%+v reused=%v err=%v", info, wasReused, err)
	}
}

func TestStartOrReuseInitiatorCancellationDoesNotCancelWaiter(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	var calls atomic.Int32
	runner := setupRunnerFunc(func(ctx context.Context, _ string, env []string) ([]string, error) {
		if calls.Add(1) == 1 {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return env, nil
	})
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithRepoSetupRunner(runner))
	defer sup.Close()
	cfg := SessionConfig{ProjectID: "p", SessionID: "first", RepoPath: t.TempDir(), Options: map[string]string{"provider": "fake"}}
	ctx, cancel := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() { _, _, err := sup.StartOrReuse(ctx, cfg); firstDone <- err }()
	<-entered
	second := cfg
	second.SessionID = "second"
	secondDone := make(chan error, 1)
	go func() { _, _, err := sup.StartOrReuse(context.Background(), second); secondDone <- err }()
	cancel()
	if err := <-firstDone; err == nil {
		t.Fatal("cancelled initiator succeeded")
	}
	select {
	case err := <-secondDone:
		if err != nil {
			t.Fatalf("waiter inherited cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not start after initiator cancellation")
	}
}

func TestStartOrReuseCancelledWaiterReturnsPromptly(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	runner := setupRunnerFunc(func(_ context.Context, _ string, env []string) ([]string, error) {
		close(entered)
		<-release
		return env, nil
	})
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithRepoSetupRunner(runner))
	defer sup.Close()
	cfg := SessionConfig{ProjectID: "p", SessionID: "first", RepoPath: t.TempDir(), Options: map[string]string{"provider": "fake"}}
	firstDone := make(chan error, 1)
	go func() { _, _, err := sup.StartOrReuse(context.Background(), cfg); firstDone <- err }()
	<-entered
	second := cfg
	second.SessionID = "second"
	ctx, cancel := context.WithCancel(context.Background())
	secondDone := make(chan error, 1)
	go func() { _, _, err := sup.StartOrReuse(ctx, second); secondDone <- err }()
	cancel()
	select {
	case err := <-secondDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("cancelled waiter remained blocked")
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func TestStartOrReuseAfterExitedSessionWasAttached(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&exitImmediateTestProvider{testProvider: testProvider{id: "exit-immediate"}}); err != nil {
		t.Fatal(err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer sup.Close()
	cfg := SessionConfig{ProjectID: "p", SessionID: "first", RepoPath: t.TempDir(), Options: map[string]string{"provider": "exit-immediate"}}
	if _, err := sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	waitForStopped(t, sup, "first")
	attached, err := sup.Attach("first", "reader", 0, AttachRoleWriter)
	if err != nil || !attached.ExitRecorded || attached.Role != AttachRoleObserver {
		t.Fatalf("attach exited: %+v, %v", attached, err)
	}
	previous, err := sup.Get("first")
	if err != nil || previous.State != SessionStateStopped {
		t.Fatalf("terminal state changed: %+v, %v", previous, err)
	}
	cfg.SessionID = "second"
	info, reused, err := sup.StartOrReuse(context.Background(), cfg)
	if err != nil || reused || info == nil || info.SessionID != "second" {
		t.Fatalf("dead session reused: %+v, %v, %v", info, reused, err)
	}
}

func TestStartOrReuseRejectsMissingDirectory(t *testing.T) {
	sup := newTestSupervisor(t)
	if _, _, err := sup.StartOrReuse(context.Background(), SessionConfig{ProjectID: "p", SessionID: "s", Options: map[string]string{"provider": "fake"}}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("empty directory accepted: %v", err)
	}
}

func TestFindReusableSkipsRecoveredSession(t *testing.T) {
	sup := newTestSupervisor(t)
	repo := t.TempDir()
	sup.sessions["recovered"] = &managedSession{
		info: SessionInfo{SessionID: "recovered", ProjectID: "p", Provider: "fake", State: SessionStateRunning, RepoPath: repo, Recovered: true},
		buf:  NewByteBuffer(1024), recovered: true,
	}
	defer delete(sup.sessions, "recovered")
	info, err := sup.findReusable(SessionConfig{ProjectID: "p", RepoPath: repo, Options: map[string]string{"provider": "fake"}})
	if err != nil || info != nil {
		t.Fatalf("recovered session reused: %+v, %v", info, err)
	}
}

func TestResolveSecretWrapperRejectsRepositoryExecutable(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(repo, "env-secrets")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	hostDir := t.TempDir()
	trusted := filepath.Join(hostDir, "env-secrets")
	if err := os.WriteFile(trusted, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	wrapper, err := ResolveSecretWrapper([]string{"env-secrets", "aws", "--"}, []string{"PATH=" + repo + string(os.PathListSeparator) + hostDir}, filepath.Join(repo, "child"))
	if err != nil || len(wrapper) != 3 || wrapper[0] != evalSymlinks(t, trusted) {
		t.Fatalf("trusted host wrapper = %v, %v", wrapper, err)
	}
	if _, err := ResolveSecretWrapper([]string{"env-secrets"}, []string{"PATH=" + repo}, filepath.Join(repo, "child")); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("repository wrapper error = %v", err)
	}
	if _, err := ResolveSecretWrapper([]string{"env-secrets"}, []string{"PATH=/nonexistent"}, repo); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing wrapper error = %v", err)
	}
}

func TestResolveSecretWrapperAllowsUserBinWithoutRepository(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	userBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(userBin, 0o700); err != nil {
		t.Fatal(err)
	}
	trusted := filepath.Join(userBin, "env-secrets")
	if err := os.WriteFile(trusted, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "env-secrets"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := home + string(os.PathListSeparator) + userBin
	wrapper, err := ResolveSecretWrapper([]string{"env-secrets"}, []string{"PATH=" + path}, home)
	if err != nil || len(wrapper) != 1 || wrapper[0] != evalSymlinks(t, trusted) {
		t.Fatalf("host user wrapper = %v, %v", wrapper, err)
	}
	got := SecretProcessEnv(nil, []string{"PATH=" + path}, home)
	if strings.Join(got, "\n") != "PATH="+evalSymlinks(t, userBin) {
		t.Fatalf("trusted PATH = %v", got)
	}
	if err := os.Mkdir(filepath.Join(home, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSecretWrapper([]string{"env-secrets"}, []string{"PATH=" + userBin}, home); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("repository user-bin wrapper accepted: %v", err)
	}
}

func TestStartOrReuseRejectsChangedSetup(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	runner := &fingerprintRunner{value: "first"}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithRepoSetupRunner(runner))
	defer sup.Close()
	cfg := SessionConfig{ProjectID: "p", SessionID: "session-one", RepoPath: t.TempDir(), Options: map[string]string{"provider": "fake"}}
	if _, _, err := sup.StartOrReuse(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	runner.value = "changed"
	cfg.SessionID = "session-two"
	if info, reused, err := sup.StartOrReuse(context.Background(), cfg); !errors.Is(err, ErrRepoSetupFailed) || info != nil || reused {
		t.Fatalf("changed setup: info=%+v reused=%v err=%v", info, reused, err)
	}
}

func TestStartOrReuseRejectsChangedOptionsAndEnvironment(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer sup.Close()
	cfg := SessionConfig{ProjectID: "p", SessionID: "first", RepoPath: t.TempDir(), Options: map[string]string{"provider": "fake", "model": "one"}, Env: []string{"TOKEN=one"}}
	if _, err := sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	changed := cfg
	changed.SessionID = "second"
	changed.Options = map[string]string{"provider": "fake", "model": "two"}
	if _, _, err := sup.StartOrReuse(context.Background(), changed); !errors.Is(err, ErrRepoSetupFailed) {
		t.Fatalf("changed options: %v", err)
	}
	changed.Options = cfg.Options
	changed.Env = []string{"TOKEN=two"}
	if _, _, err := sup.StartOrReuse(context.Background(), changed); !errors.Is(err, ErrRepoSetupFailed) {
		t.Fatalf("changed environment: %v", err)
	}
}

func TestStartOrReuseFindsSessionCreatedWithoutReuse(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	runner := &fingerprintRunner{value: "same"}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithRepoSetupRunner(runner))
	defer sup.Close()
	cfg := SessionConfig{ProjectID: "p", SessionID: "first", RepoPath: t.TempDir(), Options: map[string]string{"provider": "fake"}}
	if _, err := sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	cfg.SessionID = "second"
	info, reused, err := sup.StartOrReuse(context.Background(), cfg)
	if err != nil || !reused || info == nil || info.SessionID != "first" {
		t.Fatalf("reuse legacy start: info=%+v reused=%v err=%v", info, reused, err)
	}
}

func TestStartOrReuseMatchesActualFallbackProvider(t *testing.T) {
	registry := NewRegistry()
	for _, p := range []*testProvider{{id: "unavailable", healthErr: errors.New("unavailable")}, {id: "running"}} {
		if err := registry.Register(p); err != nil {
			t.Fatal(err)
		}
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer sup.Close()
	cfg := SessionConfig{ProjectID: "p", SessionID: "legacy", RepoPath: t.TempDir(), Options: map[string]string{"provider": "unavailable"}, Fallbacks: []string{"running"}}
	started, err := sup.Start(context.Background(), cfg)
	if err != nil || started.Provider != "running" {
		t.Fatalf("fallback start: %+v, %v", started, err)
	}
	cfg.SessionID, cfg.Options["provider"], cfg.Fallbacks = "resume", "running", nil
	info, reused, err := sup.StartOrReuse(context.Background(), cfg)
	if err != nil || !reused || info.SessionID != "legacy" {
		t.Fatalf("reuse actual provider: %+v, %v, %v", info, reused, err)
	}
}

func TestStartOrReuseCanonicalizesLegacySymlink(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer sup.Close()
	parent := t.TempDir()
	real := filepath.Join(parent, "real")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	cfg := SessionConfig{ProjectID: "p", SessionID: "legacy", RepoPath: link, Options: map[string]string{"provider": "fake"}}
	if _, err := sup.Start(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	cfg.SessionID, cfg.RepoPath = "resume", real
	info, reused, err := sup.StartOrReuse(context.Background(), cfg)
	if err != nil || !reused || info.SessionID != "legacy" {
		t.Fatalf("reuse canonical directory: %+v, %v, %v", info, reused, err)
	}
}

func TestSecretProcessEnvScopesAWSIdentity(t *testing.T) {
	got := SecretProcessEnv([]string{"HOME=/tmp/agent", "PATH=/tmp/repo/bin", "AWS_REGION=us-east-1", "AWS_ENDPOINT_URL=https://repo.example", "AWS_CONTAINER_AUTHORIZATION_TOKEN=repo-token", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE=/tmp/repo-token", "LD_PRELOAD=/tmp/repo/shim.so"}, []string{
		"AWS_ACCESS_KEY_ID=example-key", "AWS_SECRET_ACCESS_KEY=example-secret", "AWS_SESSION_TOKEN=example-session",
		"AWS_REGION=us-west-2", "AWS_CONTAINER_AUTHORIZATION_TOKEN=host-token", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE=/var/run/pod-identity/token", "PATH=/usr/bin", "HOME=/home/host", "SLACK_BOT_TOKEN=must-not-pass",
	})
	joined := strings.Join(got, "\n")
	for _, want := range []string{"AWS_ACCESS_KEY_ID=example-key", "AWS_SECRET_ACCESS_KEY=example-secret", "AWS_SESSION_TOKEN=example-session", "AWS_REGION=us-west-2", "AWS_CONTAINER_AUTHORIZATION_TOKEN=host-token", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE=/var/run/pod-identity/token", "PATH=/usr/bin", "HOME=/home/host"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %s", want)
		}
	}
	if strings.Contains(joined, "SLACK_BOT_TOKEN") || strings.Contains(joined, "AWS_REGION=us-east-1") || strings.Contains(joined, "repo.example") || strings.Contains(joined, "repo-token") || strings.Contains(joined, "LD_PRELOAD") || strings.Contains(joined, "/tmp/repo/bin") {
		t.Fatalf("unwanted variable in child environment: %q", joined)
	}
}

func TestSecretProcessEnvRemovesRepositoryFromHostPath(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	trusted := t.TempDir()
	got := SecretProcessEnv([]string{"PATH=" + repo}, []string{"PATH=" + repo + string(os.PathListSeparator) + trusted}, repo)
	if strings.Join(got, "\n") != "PATH="+evalSymlinks(t, trusted) {
		t.Fatalf("unsafe wrapper PATH: %v", got)
	}
}

// evalSymlinks returns path with symlinks resolved. Wrapper resolution returns
// resolved paths, and temp dirs sit behind symlinks on macOS (/var and /tmp
// point into /private), so expectations must be resolved too.
func evalSymlinks(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestSecretPreflightFailureDoesNotStartProvider(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithRepoSetupRunner(failingSecretRunner{}))
	defer sup.Close()
	info, err := sup.Start(context.Background(), SessionConfig{
		ProjectID: "p", SessionID: "secret-test", RepoPath: t.TempDir(),
		Options: map[string]string{"provider": "fake"},
	})
	if info != nil || !errors.Is(err, ErrRepoSetupFailed) || len(sup.List("")) != 0 {
		t.Fatalf("secret failure started a session: info=%+v err=%v sessions=%v", info, err, sup.List(""))
	}
}

func (p *nilEnvProvider) Health(context.Context) error {
	return nil
}

func (p *nilEnvProvider) HealthWithEnv(context.Context, []string) error {
	return errors.New("HealthWithEnv should not be used without prepared env")
}

func TestSupervisorSessionLifecycle(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	supervisor := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer supervisor.Close()

	info, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID:   "project-a",
		SessionID:   "session-a",
		RepoPath:    t.TempDir(),
		Options:     map[string]string{"provider": "fake"},
		InitialCols: 80,
		InitialRows: 24,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if info.Provider != "fake" {
		t.Fatalf("Provider=%q want %q", info.Provider, "fake")
	}

	state, err := supervisor.Attach("session-a", "client-a", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if _, err := supervisor.Attach("session-a", "client-b", 0, AttachRoleWriter); !errors.Is(err, ErrWriterConflict) {
		t.Fatalf("Attach while attached error=%v want %v", err, ErrWriterConflict)
	}

	if _, err := supervisor.WriteInput("session-a", "wrong-client", []byte("hello\n")); !errors.Is(err, ErrClientMismatch) {
		t.Fatalf("WriteInput wrong client error=%v want %v", err, ErrClientMismatch)
	}
	if err := supervisor.Resize("session-a", "wrong-client", 100, 40); !errors.Is(err, ErrClientMismatch) {
		t.Fatalf("Resize wrong client error=%v want %v", err, ErrClientMismatch)
	}

	if _, err := supervisor.WriteInput("session-a", "client-a", []byte("hello\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}
	chunk := waitForChunk(t, state.Live, "hello")
	if !bytes.Contains(chunk.Payload, []byte("hello")) {
		t.Fatalf("chunk payload=%q does not contain hello", string(chunk.Payload))
	}

	if err := supervisor.Resize("session-a", "client-a", 100, 40); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	got, err := supervisor.Get("session-a")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Cols != 100 || got.Rows != 40 {
		t.Fatalf("size=%dx%d want 100x40", got.Cols, got.Rows)
	}

	if _, err := supervisor.Detach("session-a", "client-a"); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	replayState, err := supervisor.Attach("session-a", "client-b", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach replay: %v", err)
	}
	if len(replayState.Replay) == 0 {
		t.Fatal("Replay was empty, want buffered output")
	}
	if _, err := supervisor.Detach("session-a", "client-b"); err != nil {
		t.Fatalf("Detach replay client: %v", err)
	}

	items := supervisor.List("project-a")
	if len(items) != 1 {
		t.Fatalf("List len=%d want 1", len(items))
	}

	if err := supervisor.Stop("session-a", true); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitForStopped(t, supervisor, "session-a")
}

func TestSupervisorReapIdleSessions(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	const idleTimeout = 50 * time.Millisecond
	supervisor := NewSupervisor(registry, DefaultPolicy(), 1024, idleTimeout)
	defer supervisor.Close()

	if _, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "idle-orphan",
		RepoPath:  t.TempDir(),
		Options:   map[string]string{"provider": "fake"},
	}); err != nil {
		t.Fatalf("Start idle-orphan: %v", err)
	}

	if _, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "idle-attached",
		RepoPath:  t.TempDir(),
		Options:   map[string]string{"provider": "fake"},
	}); err != nil {
		t.Fatalf("Start idle-attached: %v", err)
	}
	if _, err := supervisor.Attach("idle-attached", "client-b", 0, AttachRoleWriter); err != nil {
		t.Fatalf("Attach idle-attached: %v", err)
	}

	if _, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "idle-observed",
		RepoPath:  t.TempDir(),
		Options:   map[string]string{"provider": "fake"},
	}); err != nil {
		t.Fatalf("Start idle-observed: %v", err)
	}
	// AttachRoleObserver leaves the session in SessionStateRunning (only a
	// writer attach transitions it to SessionStateAttached), so this covers
	// the case a plain state check would miss: a read-only observer watching
	// an otherwise-idle session.
	if _, err := supervisor.Attach("idle-observed", "client-c", 0, AttachRoleObserver); err != nil {
		t.Fatalf("Attach idle-observed: %v", err)
	}

	// Force all three sessions idle past idleTimeout by backdating lastActivity directly.
	supervisor.mu.RLock()
	for _, id := range []string{"idle-orphan", "idle-attached", "idle-observed"} {
		ms := supervisor.sessions[id]
		ms.mu.Lock()
		ms.lastActivity = time.Now().Add(-2 * idleTimeout)
		ms.mu.Unlock()
	}
	supervisor.mu.RUnlock()

	supervisor.reapIdleSessions()

	// idle-orphan has no attached client and should be reaped.
	waitForStopped(t, supervisor, "idle-orphan")

	// idle-attached is actively attached and must survive the reap even though idle.
	time.Sleep(100 * time.Millisecond)
	info, err := supervisor.Get("idle-attached")
	if err != nil {
		t.Fatalf("Get idle-attached: %v", err)
	}
	if info.ExitRecorded {
		t.Fatalf("idle-attached session was reaped while attached")
	}
	if _, err := supervisor.Detach("idle-attached", "client-b"); err != nil {
		t.Fatalf("Detach idle-attached: %v", err)
	}
	if err := supervisor.Stop("idle-attached", true); err != nil {
		t.Fatalf("Stop idle-attached: %v", err)
	}
	waitForStopped(t, supervisor, "idle-attached")

	// idle-observed has a read-only observer and must also survive the reap.
	info, err = supervisor.Get("idle-observed")
	if err != nil {
		t.Fatalf("Get idle-observed: %v", err)
	}
	if info.ExitRecorded {
		t.Fatalf("idle-observed session was reaped while an observer was attached")
	}
	if _, err := supervisor.Detach("idle-observed", "client-c"); err != nil {
		t.Fatalf("Detach idle-observed: %v", err)
	}
	if err := supervisor.Stop("idle-observed", true); err != nil {
		t.Fatalf("Stop idle-observed: %v", err)
	}
	waitForStopped(t, supervisor, "idle-observed")
}

func TestSupervisorNilEnvUsesProviderHealth(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&nilEnvProvider{testProvider: testProvider{id: "nil-env"}}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	supervisor := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer supervisor.Close()

	info, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "nil-env",
		RepoPath:  t.TempDir(),
		Options:   map[string]string{"provider": "nil-env"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if info.Provider != "nil-env" {
		t.Fatalf("Provider=%q want nil-env", info.Provider)
	}
	_ = supervisor.Stop("nil-env", true)
}

func TestSupervisorRepoSetupRunnerProvidesProviderHealthEnv(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&envHealthProvider{
		testProvider: testProvider{id: "env-provider"},
		requiredKey:  "FROM_SETUP",
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	supervisor := NewSupervisor(
		registry,
		DefaultPolicy(),
		1024,
		time.Minute,
		WithRepoSetupRunner(setupRunnerFunc(func(_ context.Context, _ string, _ []string) ([]string, error) {
			return []string{"FROM_SETUP=1"}, nil
		})),
	)
	defer supervisor.Close()

	info, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "setup-env",
		RepoPath:  t.TempDir(),
		Options:   map[string]string{"provider": "env-provider"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if info.Provider != "env-provider" {
		t.Fatalf("Provider=%q want env-provider", info.Provider)
	}
	_ = supervisor.Stop("setup-env", true)
}

func TestSupervisorRepoSetupRunnerFailure(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	supervisor := NewSupervisor(
		registry,
		DefaultPolicy(),
		1024,
		time.Minute,
		WithRepoSetupRunner(setupRunnerFunc(func(context.Context, string, []string) ([]string, error) {
			return nil, errors.New("repo setup failed: boom")
		})),
	)
	defer supervisor.Close()

	_, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "setup-fail",
		RepoPath:  t.TempDir(),
		Options:   map[string]string{"provider": "fake"},
	})
	if !errors.Is(err, ErrRepoSetupFailed) || strings.Contains(err.Error(), "repo setup failed: repo setup failed") {
		t.Fatalf("Start error=%v want trimmed repo setup failure", err)
	}
}

func TestSupervisorReservesCapacityDuringConcurrentStart(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	policy := DefaultPolicy()
	policy.MaxGlobal = 1
	sup := NewSupervisor(NewRegistry(), policy, 1024, time.Minute, WithRepoSetupRunner(setupRunnerFunc(func(context.Context, string, []string) ([]string, error) {
		close(entered)
		<-release
		return nil, errors.New("setup failed")
	})))
	defer sup.Close()
	cfg := SessionConfig{ProjectID: "p", SessionID: "one", RepoPath: t.TempDir()}
	done := make(chan error, 1)
	go func() { _, err := sup.Start(context.Background(), cfg); done <- err }()
	<-entered
	other := cfg
	other.SessionID = "two"
	if _, err := sup.Start(context.Background(), other); !errors.Is(err, ErrSessionLimitReached) {
		t.Fatalf("concurrent start: %v", err)
	}
	if _, err := sup.Start(context.Background(), cfg); !errors.Is(err, ErrSessionAlreadyExists) {
		t.Fatalf("duplicate start: %v", err)
	}
	close(release)
	<-done
}

func TestSupervisorStartValidationAndLimits(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := registry.Register(&testProvider{id: "bad", healthErr: errors.New("down")}); err != nil {
		t.Fatalf("Register bad: %v", err)
	}

	supervisor := NewSupervisor(registry, Policy{MaxPerProject: 1, MaxGlobal: 1}, 1024, time.Minute)
	defer supervisor.Close()

	if _, err := supervisor.Start(context.Background(), SessionConfig{}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("Start empty error=%v want %v", err, ErrInvalidArgument)
	}

	repo := t.TempDir()
	if _, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "session-a",
		RepoPath:  repo,
		Options:   map[string]string{"provider": "bad"},
	}); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("Start bad provider error=%v want %v", err, ErrProviderUnavailable)
	}

	if _, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "session-a",
		RepoPath:  repo,
		Options:   map[string]string{"provider": "fake"},
	}); err != nil {
		t.Fatalf("Start first: %v", err)
	}
	if _, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "session-a",
		RepoPath:  repo,
		Options:   map[string]string{"provider": "fake"},
	}); !errors.Is(err, ErrSessionAlreadyExists) {
		t.Fatalf("Start duplicate error=%v want %v", err, ErrSessionAlreadyExists)
	}
	if _, err := supervisor.Start(context.Background(), SessionConfig{
		ProjectID: "project-a",
		SessionID: "session-b",
		RepoPath:  repo,
		Options:   map[string]string{"provider": "fake"},
	}); !errors.Is(err, ErrSessionLimitReached) {
		t.Fatalf("Start limit error=%v want %v", err, ErrSessionLimitReached)
	}
}

func TestSupervisorStartGateAndListWithPendingLaunch(t *testing.T) {
	registry := NewRegistry()
	entered, release := make(chan struct{}), make(chan struct{})
	provider := &blockedBuildProvider{testProvider: testProvider{id: "fake"}, entered: entered, release: release}
	if err := registry.Register(provider); err != nil {
		t.Fatal(err)
	}

	blocked := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStartGate(func() error { return ErrServerUpdating }))
	_, err := blocked.Start(context.Background(), SessionConfig{SessionID: "blocked", ProjectID: "p", RepoPath: t.TempDir(), Options: map[string]string{"provider": "fake"}})
	if !errors.Is(err, ErrServerUpdating) {
		t.Fatalf("Start during update = %v, want %v", err, ErrServerUpdating)
	}
	blocked.Close()

	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer sup.Close()
	// Restarting an ID from a previous daemon lifetime: the pending launch
	// must replace the historical record, not appear alongside it.
	sup.histMu.Lock()
	sup.history["pending"] = SessionInfo{SessionID: "pending", ProjectID: "p", State: SessionStateStopped}
	sup.histMu.Unlock()
	startDone := make(chan error, 1)
	go func() {
		_, startErr := sup.Start(context.Background(), SessionConfig{SessionID: "pending", ProjectID: "p", RepoPath: t.TempDir(), Options: map[string]string{"provider": "fake"}})
		startDone <- startErr
	}()
	<-entered
	items := sup.ListWithPending("")
	if len(items) != 1 || items[0].SessionID != "pending" || items[0].State != SessionStateStarting {
		t.Fatalf("ListWithPending during blocked launch = %+v, want one pending STARTING entry", items)
	}
	if got := items[0]; got.Provider != "fake" || got.RepoPath == "" || got.CreatedAt.IsZero() {
		t.Fatalf("pending entry = %+v, want provider, repo path, and creation time", got)
	}
	if got := sup.ListWithPending("other"); len(got) != 0 {
		t.Fatalf("ListWithPending(other) = %+v, want none", got)
	}
	// List feeds Bridge control snapshots and telemetry; a launch still in
	// setup must not be published there.
	if got := sup.List(""); len(got) != 1 || got[0].State != SessionStateStopped {
		t.Fatalf("List during blocked launch = %+v, want only the historical record", got)
	}
	close(release)
	if err := <-startDone; err != nil {
		t.Fatalf("Start after setup release: %v", err)
	}
	if err := sup.Stop("pending", true); err != nil {
		t.Fatalf("Stop pending test session: %v", err)
	}
}

func TestSupervisorPersistenceAndHistory(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	dbPath := t.TempDir() + "/sessions.db"
	store, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("NewBoltSessionStore: %v", err)
	}

	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store))
	defer sup.Close()

	repo := t.TempDir()
	if _, err := sup.Start(context.Background(), SessionConfig{
		ProjectID: "proj-a",
		SessionID: "persist-1",
		RepoPath:  repo,
		Options:   map[string]string{"provider": "fake"},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Stop the session so it reaches a terminal state and is persisted.
	if err := sup.Stop("persist-1", true); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitForStopped(t, sup, "persist-1")
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	// Simulate a daemon restart: open a fresh supervisor with the same store.
	store2, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	sup2 := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store2))
	defer sup2.Close()
	defer func() { _ = store2.Close() }()

	if err := sup2.LoadHistory(); err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}

	// The stopped session must be visible via Get and List.
	info, err := sup2.Get("persist-1")
	if err != nil {
		t.Fatalf("Get after restart: %v", err)
	}
	if info.State != SessionStateStopped && info.State != SessionStateFailed {
		t.Errorf("State=%v want Stopped or Failed", info.State)
	}
	if info.ProjectID != "proj-a" {
		t.Errorf("ProjectID=%q want %q", info.ProjectID, "proj-a")
	}

	list := sup2.List("proj-a")
	found := false
	for _, s := range list {
		if s.SessionID == "persist-1" {
			found = true
		}
	}
	if !found {
		t.Errorf("persist-1 not found in List after restart")
	}
}

func TestSupervisorShutdownGracefullyStopsAndPersistsRunningSession(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&termTrapProvider{testProvider: testProvider{id: "term-trap"}}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	dbPath := t.TempDir() + "/sessions.db"
	store, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("NewBoltSessionStore: %v", err)
	}

	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store))
	if _, err := sup.Start(context.Background(), SessionConfig{
		ProjectID: "proj-shutdown",
		SessionID: "shutdown-1",
		RepoPath:  t.TempDir(),
		Options:   map[string]string{"provider": "term-trap"},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sup.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	store2, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = store2.Close() }()
	sup2 := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store2))
	defer sup2.Close()
	if err := sup2.LoadHistory(); err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}

	info, err := sup2.Get("shutdown-1")
	if err != nil {
		t.Fatalf("Get after shutdown: %v", err)
	}
	if info.State != SessionStateStopped {
		t.Fatalf("State=%v want Stopped", info.State)
	}
	if !info.ExitRecorded {
		t.Fatal("ExitRecorded=false want true")
	}
	if strings.Contains(info.Error, "orphaned by daemon restart") {
		t.Fatalf("Error=%q should not mark graceful shutdown as orphaned", info.Error)
	}
}

func TestSupervisorShutdownRejectsNewSessions(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := sup.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	_, err := sup.Start(context.Background(), SessionConfig{
		ProjectID: "proj-shutdown",
		SessionID: "shutdown-reject",
		RepoPath:  t.TempDir(),
		Options:   map[string]string{"provider": "fake"},
	})
	if !errors.Is(err, ErrSupervisorShuttingDown) {
		t.Fatalf("Start after shutdown error=%v want %v", err, ErrSupervisorShuttingDown)
	}
}

func TestSupervisorShutdownForceStopWaitsForTerminalPersistence(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&ignoreTermProvider{testProvider: testProvider{id: "ignore-term"}}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	dbPath := t.TempDir() + "/sessions.db"
	store, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("NewBoltSessionStore: %v", err)
	}

	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store))
	if _, err := sup.Start(context.Background(), SessionConfig{
		ProjectID: "proj-shutdown",
		SessionID: "shutdown-force-1",
		RepoPath:  t.TempDir(),
		Options:   map[string]string{"provider": "ignore-term"},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait for the shell helper to write its readiness marker to the PTY.
	ready := false
	for range 200 {
		info, _ := sup.Get("shutdown-force-1")
		if info.State == SessionStateRunning && info.LastSeq > 0 {
			ready = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatal("helper process did not become ready within 2 s")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := sup.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown error=%v want %v", err, context.DeadlineExceeded)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	store2, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = store2.Close() }()
	sup2 := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store2))
	defer sup2.Close()
	if err := sup2.LoadHistory(); err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}

	info, err := sup2.Get("shutdown-force-1")
	if err != nil {
		t.Fatalf("Get after shutdown: %v", err)
	}
	if info.State != SessionStateStopped {
		t.Fatalf("State=%v want Stopped", info.State)
	}
	if !info.ExitRecorded {
		t.Fatal("ExitRecorded=false want true")
	}
	if strings.Contains(info.Error, "orphaned by daemon restart") {
		t.Fatalf("Error=%q should not mark forced shutdown as orphaned", info.Error)
	}
}

func TestSupervisorHistoryOrphansMarkedFailed(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	dbPath := t.TempDir() + "/sessions.db"

	// Seed the store with a running session (simulating a crash).
	store, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("NewBoltSessionStore: %v", err)
	}
	orphan := SessionInfo{
		SessionID: "orphan-1",
		ProjectID: "proj-b",
		Provider:  "fake",
		State:     SessionStateRunning,
		CreatedAt: nowUTC(),
	}
	if err := store.Save(orphan); err != nil {
		t.Fatalf("Save orphan: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	// Restart: orphan must be marked Failed.
	store2, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store2))
	defer sup.Close()
	defer func() { _ = store2.Close() }()

	if err := sup.LoadHistory(); err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}

	info, err := sup.Get("orphan-1")
	if err != nil {
		t.Fatalf("Get orphan: %v", err)
	}
	if info.State != SessionStateFailed {
		t.Errorf("State=%v want Failed", info.State)
	}
	if info.Error == "" {
		t.Errorf("Error should be set for orphaned session")
	}
}

func TestSupervisorLoadHistoryRecoversRunningProcess(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	cmd := exec.Command("/bin/sh", "-c", "sleep 30")
	setNewProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			killProcessGroup(cmd.Process.Pid)
			_, _ = cmd.Process.Wait()
		}
	})

	dbPath := t.TempDir() + "/sessions.db"
	store, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("NewBoltSessionStore: %v", err)
	}
	recovered := SessionInfo{
		SessionID: "recover-1",
		ProjectID: "proj-r",
		Provider:  "fake",
		State:     SessionStateRunning,
		CreatedAt: nowUTC(),
		ProcessID: cmd.Process.Pid,
	}
	if err := store.Save(recovered); err != nil {
		t.Fatalf("Save recovered session: %v", err)
	}
	chunk := OutputChunk{Seq: 1, Timestamp: nowUTC(), Payload: []byte("persisted output")}
	if err := store.SaveChunk("recover-1", chunk); err != nil {
		t.Fatalf("SaveChunk: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	store2, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store2))
	defer sup.Close()
	defer func() { _ = store2.Close() }()

	if err := sup.LoadHistory(); err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}

	info, err := sup.Get("recover-1")
	if err != nil {
		t.Fatalf("Get recover-1: %v", err)
	}
	if info.State != SessionStateRunning {
		t.Fatalf("State=%v want Running", info.State)
	}
	if !info.Recovered {
		t.Fatal("Recovered flag was false")
	}

	attach, err := sup.Attach("recover-1", "client-a", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach recovered: %v", err)
	}
	if len(attach.Replay) != 1 {
		t.Fatalf("Replay len=%d want 1", len(attach.Replay))
	}
	select {
	case _, ok := <-attach.Live:
		if ok {
			t.Fatal("recovered live channel should be closed")
		}
	default:
		t.Fatal("recovered live channel should be immediately closed")
	}
	attachAfter, err := sup.Attach("recover-1", "client-b", chunk.Seq, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach recovered after seq: %v", err)
	}
	if len(attachAfter.Replay) != 0 {
		t.Fatalf("Replay after persisted seq len=%d want 0", len(attachAfter.Replay))
	}

	if _, err := sup.WriteInput("recover-1", "client-a", []byte("hello")); !errors.Is(err, ErrSessionRecoveryUnavailable) {
		t.Fatalf("WriteInput recovered error=%v want %v", err, ErrSessionRecoveryUnavailable)
	}

	if err := sup.Stop("recover-1", true); err != nil {
		t.Fatalf("Stop recovered: %v", err)
	}
	waitForRecoveredStopped(t, sup, "recover-1")
}

func TestSupervisorHistoryChunkReplay(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	dbPath := t.TempDir() + "/sessions.db"
	store, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("NewBoltSessionStore: %v", err)
	}

	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store))
	repo := t.TempDir()
	if _, err := sup.Start(context.Background(), SessionConfig{
		ProjectID: "proj-a",
		SessionID: "replay-1",
		RepoPath:  repo,
		Options:   map[string]string{"provider": "fake"},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Write some input so /bin/cat echoes it into the PTY buffer.
	state, err := sup.Attach("replay-1", "client-a", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if _, err := sup.WriteInput("replay-1", "client-a", []byte("hello\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}
	waitForChunk(t, state.Live, "hello")
	if _, err := sup.Detach("replay-1", "client-a"); err != nil {
		t.Fatalf("Detach: %v", err)
	}

	// Stop and let the session reach a terminal state.
	if err := sup.Stop("replay-1", true); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	waitForStopped(t, sup, "replay-1")
	sup.Close()
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	// Simulate daemon restart: open a fresh supervisor with the same store.
	store2, err := NewBoltSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	sup2 := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(store2))
	defer sup2.Close()
	defer func() { _ = store2.Close() }()

	if err := sup2.LoadHistory(); err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}

	// AttachSession on a history session must return replay chunks from the store.
	state2, err := sup2.Attach("replay-1", "client-b", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach history session: %v", err)
	}
	if len(state2.Replay) == 0 {
		t.Fatal("expected non-empty replay for history session")
	}
	var found bool
	for _, c := range state2.Replay {
		if bytes.Contains(c.Payload, []byte("hello")) {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("expected 'hello' in history replay, got %d chunks", len(state2.Replay))
	}
	// Live channel must be closed (no running process).
	select {
	case _, ok := <-state2.Live:
		if ok {
			t.Error("live channel should be closed for history session")
		}
	default:
		t.Error("live channel should be immediately readable (closed)")
	}
}

// streamJSONTestProvider wraps testProvider and implements StreamJSONProvider.
// BuildCommand runs a shell one-liner that prints a fixed JSONL payload and exits.
type streamJSONTestProvider struct {
	testProvider
	jsonLines []string
}

func (p *streamJSONTestProvider) IsStreamJSON() bool { return true }

func (p *streamJSONTestProvider) BuildCommand(ctx context.Context, cfg SessionConfig) (*exec.Cmd, error) {
	// Construct a printf call that emits each line.
	args := make([]string, 0, len(p.jsonLines)*2+2)
	args = append(args, "-c")
	script := ""
	for _, line := range p.jsonLines {
		script += "printf '%s\\n' '" + line + "';"
	}
	args = append(args, script)
	cmd := exec.CommandContext(ctx, "/bin/sh", args...)
	cmd.Dir = cfg.RepoPath
	return cmd, nil
}

// streamJSONGatedProvider wraps streamJSONTestProvider but keeps the
// process alive until a signal file appears. This prevents the provider
// from exiting before the test has called Attach.
type streamJSONGatedProvider struct {
	streamJSONTestProvider
	signalPath string // the process waits for this file to appear before exiting
}

func (p *streamJSONGatedProvider) BuildCommand(ctx context.Context, cfg SessionConfig) (*exec.Cmd, error) {
	script := ""
	for _, line := range p.jsonLines {
		script += "printf '%s\\n' '" + line + "';"
	}
	// After printing lines, poll for the signal file every 10ms up to 10s.
	script += fmt.Sprintf("i=0; while [ ! -f '%s' ] && [ $i -lt 1000 ]; do sleep 0.01; i=$((i+1)); done;", p.signalPath)
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	cmd.Dir = cfg.RepoPath
	return cmd, nil
}

func TestReadLoopStreamJSONParsing(t *testing.T) {
	sup := NewSupervisor(NewRegistry(), DefaultPolicy(), 64*1024, time.Minute)
	defer sup.Close()

	liveCh := make(chan OutputChunk, 100)
	ms := &managedSession{
		buf: NewByteBuffer(64 * 1024),
		observers: map[string]*observerEntry{
			"test-client": {ch: liveCh, role: AttachRoleWriter},
		},
		info: SessionInfo{SessionID: "test-stream"},
	}

	lines := []string{
		`{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello world"}}`,
		`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"deep thought"}}`,
		`not json at all`,
		`{"type":"other_event"}`,
	}
	pr, pw := io.Pipe()
	go func() {
		for _, line := range lines {
			_, _ = pw.Write([]byte(line + "\n"))
		}
		_ = pw.Close()
	}()

	// readLoopStreamJSON blocks until EOF; closeLive closes ms.live on return.
	sup.readLoopStreamJSON(ms, pr)

	chunks := ms.buf.After(0)
	if len(chunks) == 0 {
		t.Fatal("expected chunks in buffer, got none")
	}

	var textChunks, thinkingChunks, rawChunks []OutputChunk
	for _, c := range chunks {
		switch c.Type {
		case ChunkTypeOutput:
			textChunks = append(textChunks, c)
		case ChunkTypeThinking:
			thinkingChunks = append(thinkingChunks, c)
		}
		rawChunks = append(rawChunks, c)
	}

	// text_delta → ChunkTypeOutput
	if len(textChunks) == 0 {
		t.Error("expected at least one ChunkTypeOutput chunk")
	}
	var foundText bool
	for _, c := range textChunks {
		if bytes.Contains(c.Payload, []byte("hello world")) {
			foundText = true
		}
	}
	if !foundText {
		t.Errorf("expected 'hello world' in ChunkTypeOutput chunks, got %v", textChunks)
	}

	// thinking_delta → ChunkTypeThinking
	if len(thinkingChunks) == 0 {
		t.Error("expected at least one ChunkTypeThinking chunk")
	}
	var foundThinking bool
	for _, c := range thinkingChunks {
		if bytes.Contains(c.Payload, []byte("deep thought")) {
			foundThinking = true
		}
	}
	if !foundThinking {
		t.Errorf("expected 'deep thought' in ChunkTypeThinking chunks, got %v", thinkingChunks)
	}

	// Non-JSON line → raw ChunkTypeOutput chunk
	var foundRaw bool
	for _, c := range rawChunks {
		if bytes.Contains(c.Payload, []byte("not json")) {
			foundRaw = true
		}
	}
	if !foundRaw {
		t.Error("expected non-JSON line to be emitted as raw ChunkTypeOutput chunk")
	}
}

func TestReadLoopStreamJSONHandlesLargeLines(t *testing.T) {
	sup := NewSupervisor(NewRegistry(), DefaultPolicy(), 256*1024, time.Minute)
	defer sup.Close()

	ms := &managedSession{
		buf:  NewByteBuffer(256 * 1024),
		info: SessionInfo{SessionID: "test-large-stream"},
	}

	large := strings.Repeat("x", 70*1024)
	line := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"` + large + `"}}`

	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(line + "\n"))
		_ = pw.Close()
	}()

	sup.readLoopStreamJSON(ms, pr)

	chunks := ms.buf.After(0)
	if len(chunks) != 1 {
		t.Fatalf("chunks len=%d want 1", len(chunks))
	}
	if got := string(chunks[0].Payload); got != large {
		t.Fatalf("payload len=%d want %d", len(got), len(large))
	}
}

func TestMonitorRecoveredProcessStopsOnSupervisorClose(t *testing.T) {
	sup := NewSupervisor(NewRegistry(), DefaultPolicy(), 1024, time.Minute)
	ms := &managedSession{
		info: SessionInfo{
			SessionID: "recovered-1",
			ProcessID: 999999,
			State:     SessionStateRunning,
		},
	}

	done := make(chan struct{})
	go func() {
		sup.monitorRecoveredProcess(ms)
		close(done)
	}()

	sup.Close()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("monitorRecoveredProcess did not exit after supervisor close")
	}
}

func TestStreamJSONSessionLifecycle(t *testing.T) {
	jsonLines := []string{
		`{"type":"content_block_delta","delta":{"type":"text_delta","text":"answer"}}`,
		`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"thinking"}}`,
	}
	p := &streamJSONTestProvider{
		testProvider: testProvider{id: "stream-fake"},
		jsonLines:    jsonLines,
	}
	registry := NewRegistry()
	if err := registry.Register(p); err != nil {
		t.Fatalf("Register: %v", err)
	}

	sup := NewSupervisor(registry, DefaultPolicy(), 64*1024, time.Minute)
	defer sup.Close()

	repo := t.TempDir()
	info, err := sup.Start(context.Background(), SessionConfig{
		ProjectID: "proj-stream",
		SessionID: "stream-1",
		RepoPath:  repo,
		Options:   map[string]string{"provider": "stream-fake"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if info.Provider != "stream-fake" {
		t.Fatalf("Provider=%q want stream-fake", info.Provider)
	}

	// Attach and wait for at least one chunk from the process output.
	state, err := sup.Attach("stream-1", "client-x", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	// Seed collected with any chunks already buffered before Attach was called.
	collected := make([]OutputChunk, len(state.Replay))
	copy(collected, state.Replay)

	// Drain the live channel until closed (process exits).
	timeout := time.After(5 * time.Second)
drainLoop:
	for {
		select {
		case c, ok := <-state.Live:
			if !ok {
				break drainLoop
			}
			collected = append(collected, c)
		case <-timeout:
			t.Fatal("timed out waiting for stream-JSON session to complete")
		}
	}

	// Check for text and thinking chunks.
	var sawText, sawThinking bool
	for _, c := range collected {
		if c.Type == ChunkTypeOutput && bytes.Contains(c.Payload, []byte("answer")) {
			sawText = true
		}
		if c.Type == ChunkTypeThinking && bytes.Contains(c.Payload, []byte("thinking")) {
			sawThinking = true
		}
	}
	if !sawText {
		t.Errorf("expected text chunk with 'answer', got %d chunks", len(collected))
	}
	if !sawThinking {
		t.Errorf("expected thinking chunk with 'thinking', got %d chunks", len(collected))
	}
}

// TestStreamJSONThinkingEventsReplay verifies that THINKING events emitted by a
// stream-JSON provider are properly buffered and replayed to a client that
// attaches after the events have been emitted. (Issue #1, issue #153)
func TestStreamJSONThinkingEventsReplay(t *testing.T) {
	jsonLines := []string{
		`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"reasoning step 1"}}`,
		`{"type":"content_block_delta","delta":{"type":"text_delta","text":"final answer"}}`,
		`{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"reasoning step 2"}}`,
	}

	// Use a signal file so the provider waits after printing its lines,
	// giving the test time to Attach before the session exits. Without
	// this synchronisation the provider can finish before Attach registers
	// the observer, which causes Detach to return ErrClientMismatch.
	signalFile := filepath.Join(t.TempDir(), "done")
	p := &streamJSONGatedProvider{
		streamJSONTestProvider: streamJSONTestProvider{
			testProvider: testProvider{id: "stream-replay"},
			jsonLines:    jsonLines,
		},
		signalPath: signalFile,
	}
	registry := NewRegistry()
	if err := registry.Register(p); err != nil {
		t.Fatalf("Register: %v", err)
	}

	sup := NewSupervisor(registry, DefaultPolicy(), 64*1024, time.Minute)
	defer sup.Close()

	repo := t.TempDir()
	_, err := sup.Start(context.Background(), SessionConfig{
		ProjectID: "proj-replay",
		SessionID: "replay-1",
		RepoPath:  repo,
		Options:   map[string]string{"provider": "stream-replay"},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Attach as first client before the provider exits.
	state, err := sup.Attach("replay-1", "client-first", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	// Signal the provider to exit now that the observer is registered.
	if err := os.WriteFile(signalFile, []byte("done"), 0o644); err != nil {
		t.Fatalf("write signal file: %v", err)
	}

	timeout := time.After(5 * time.Second)
drainLoop:
	for {
		select {
		case _, ok := <-state.Live:
			if !ok {
				break drainLoop
			}
		case <-timeout:
			t.Fatal("timed out waiting for stream-JSON session to complete")
		}
	}
	if _, err := sup.Detach("replay-1", "client-first"); err != nil {
		t.Fatalf("Detach: %v", err)
	}

	// Now attach as a second observer client — should get replay from ring buffer.
	state2, err := sup.Attach("replay-1", "client-replay", 0, AttachRoleObserver)
	if err != nil {
		t.Fatalf("Attach replay: %v", err)
	}

	// All events should be in state2.Replay (process already exited).
	replay := state2.Replay
	var thinkingChunks []OutputChunk
	var textChunks []OutputChunk
	for _, c := range replay {
		switch c.Type {
		case ChunkTypeThinking:
			thinkingChunks = append(thinkingChunks, c)
		case ChunkTypeOutput:
			textChunks = append(textChunks, c)
		}
	}

	if len(thinkingChunks) < 2 {
		t.Errorf("expected at least 2 THINKING replay chunks, got %d", len(thinkingChunks))
	}
	var foundStep1, foundStep2 bool
	for _, c := range thinkingChunks {
		if bytes.Contains(c.Payload, []byte("reasoning step 1")) {
			foundStep1 = true
		}
		if bytes.Contains(c.Payload, []byte("reasoning step 2")) {
			foundStep2 = true
		}
	}
	if !foundStep1 {
		t.Error("expected 'reasoning step 1' in replayed THINKING chunks")
	}
	if !foundStep2 {
		t.Error("expected 'reasoning step 2' in replayed THINKING chunks")
	}

	if len(textChunks) == 0 {
		t.Error("expected at least 1 text OUTPUT replay chunk")
	}
	var foundAnswer bool
	for _, c := range textChunks {
		if bytes.Contains(c.Payload, []byte("final answer")) {
			foundAnswer = true
		}
	}
	if !foundAnswer {
		t.Error("expected 'final answer' in replayed OUTPUT chunks")
	}

	// Verify chunk types are preserved in the ring buffer.
	for _, c := range replay {
		if c.Type == ChunkTypeThinking && c.Seq == 0 {
			t.Error("THINKING chunk in replay has zero sequence number")
		}
	}
}

func waitForChunk(t *testing.T, ch <-chan OutputChunk, needle string) OutputChunk {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case chunk := <-ch:
			if bytes.Contains(chunk.Payload, []byte(needle)) {
				return chunk
			}
		case <-timeout:
			t.Fatalf("timed out waiting for chunk containing %q", needle)
		}
	}
}

func TestSupervisorFallbackProvider(t *testing.T) {
	registry := NewRegistry()
	_ = registry.Register(&testProvider{id: "primary", healthErr: errors.New("down")})
	_ = registry.Register(&testProvider{id: "fallback1", healthErr: errors.New("also down")})
	_ = registry.Register(&testProvider{id: "fallback2"})

	supervisor := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer supervisor.Close()

	repo := t.TempDir()

	t.Run("primary succeeds, no fallback used", func(t *testing.T) {
		_ = registry.Register(&testProvider{id: "ok"})
		info, err := supervisor.Start(context.Background(), SessionConfig{
			ProjectID: "project-a",
			SessionID: "s-ok",
			RepoPath:  repo,
			Options:   map[string]string{"provider": "ok"},
			Fallbacks: []string{"fallback2"},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if info.Provider != "ok" {
			t.Fatalf("Provider=%q want ok", info.Provider)
		}
		_ = supervisor.Stop("s-ok", true)
		waitForStopped(t, supervisor, "s-ok")
	})

	t.Run("primary down, first fallback down, second succeeds", func(t *testing.T) {
		info, err := supervisor.Start(context.Background(), SessionConfig{
			ProjectID: "project-a",
			SessionID: "s-fallback",
			RepoPath:  repo,
			Options:   map[string]string{"provider": "primary"},
			Fallbacks: []string{"fallback1", "fallback2"},
		})
		if err != nil {
			t.Fatalf("Start with fallback: %v", err)
		}
		if info.Provider != "fallback2" {
			t.Fatalf("Provider=%q want fallback2", info.Provider)
		}
		_ = supervisor.Stop("s-fallback", true)
		waitForStopped(t, supervisor, "s-fallback")
	})

	t.Run("all providers down returns error", func(t *testing.T) {
		_, err := supervisor.Start(context.Background(), SessionConfig{
			ProjectID: "project-a",
			SessionID: "s-allfail",
			RepoPath:  repo,
			Options:   map[string]string{"provider": "primary"},
			Fallbacks: []string{"fallback1"},
		})
		if !errors.Is(err, ErrProviderUnavailable) {
			t.Fatalf("Start all-down error=%v want %v", err, ErrProviderUnavailable)
		}
	})

	t.Run("unknown primary with no fallbacks returns error", func(t *testing.T) {
		_, err := supervisor.Start(context.Background(), SessionConfig{
			ProjectID: "project-a",
			SessionID: "s-unknown",
			RepoPath:  repo,
			Options:   map[string]string{"provider": "nonexistent"},
		})
		if !errors.Is(err, ErrProviderUnavailable) {
			t.Fatalf("Start unknown error=%v want %v", err, ErrProviderUnavailable)
		}
	})
}

// stripANSITestProvider wraps testProvider and implements StripANSIProvider.
type stripANSITestProvider struct {
	testProvider
}

func (p *stripANSITestProvider) IsStripANSI() bool { return true }

func TestReadLoopStripsANSIEscapeCodes(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&stripANSITestProvider{testProvider: testProvider{id: "ansi-fake"}}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer sup.Close()

	if _, err := sup.Start(context.Background(), SessionConfig{
		ProjectID:   "proj-ansi",
		SessionID:   "ansi-1",
		RepoPath:    t.TempDir(),
		Options:     map[string]string{"provider": "ansi-fake"},
		InitialCols: 80,
		InitialRows: 24,
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	state, err := sup.Attach("ansi-1", "client-ansi", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	// Write ANSI-wrapped text; /bin/cat echoes it back through the PTY.
	ansiInput := "\x1b[32mBRIDGE_ANSI_OK\x1b[0m\n"
	if _, err := sup.WriteInput("ansi-1", "client-ansi", []byte(ansiInput)); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}

	// Collect chunks until we see the marker or time out.
	deadline := time.After(3 * time.Second)
	var received []byte
outer:
	for {
		select {
		case chunk, ok := <-state.Live:
			if !ok {
				break outer
			}
			received = append(received, chunk.Payload...)
			if bytes.Contains(received, []byte("BRIDGE_ANSI_OK")) {
				break outer
			}
		case <-deadline:
			t.Fatal("timed out waiting for echo from ansi-fake provider")
		}
	}

	if !bytes.Contains(received, []byte("BRIDGE_ANSI_OK")) {
		t.Fatalf("marker not found in output: %q", string(received))
	}
	// Ensure no raw escape bytes survived stripping.
	if bytes.Contains(received, []byte("\x1b[")) {
		t.Fatalf("ANSI escape codes not stripped from output: %q", string(received))
	}

	_ = sup.Stop("ansi-1", true)
	waitForStopped(t, sup, "ansi-1")
}

func waitForStopped(t *testing.T, supervisor *Supervisor, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		info, err := supervisor.Get(sessionID)
		if err == nil && info.ExitRecorded {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to stop", sessionID)
}

func waitForRecoveredStopped(t *testing.T, supervisor *Supervisor, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		info, err := supervisor.Get(sessionID)
		if err == nil && (info.State == SessionStateStopped || info.State == SessionStateFailed) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for recovered session %q to stop", sessionID)
}

func newTestSupervisor(t *testing.T) *Supervisor {
	t.Helper()
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	sup := NewSupervisor(registry, DefaultPolicy(), 1024*1024, time.Minute)
	t.Cleanup(func() { sup.Close() })
	return sup
}

func startTestSession(t *testing.T, sup *Supervisor, sessionID string) *SessionInfo {
	t.Helper()
	info, err := sup.Start(context.Background(), SessionConfig{
		ProjectID:   "project-test",
		SessionID:   sessionID,
		RepoPath:    t.TempDir(),
		Options:     map[string]string{"provider": "fake"},
		InitialCols: 80,
		InitialRows: 24,
	})
	if err != nil {
		t.Fatalf("Start %s: %v", sessionID, err)
	}
	return info
}

func TestMultiObserverFanOut(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "fan-out")

	w, err := sup.Attach("fan-out", "writer", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach writer: %v", err)
	}
	o1, err := sup.Attach("fan-out", "obs-1", 0, AttachRoleObserver)
	if err != nil {
		t.Fatalf("Attach observer 1: %v", err)
	}
	o2, err := sup.Attach("fan-out", "obs-2", 0, AttachRoleObserver)
	if err != nil {
		t.Fatalf("Attach observer 2: %v", err)
	}

	if _, err := sup.WriteInput("fan-out", "writer", []byte("ping\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}

	for label, ch := range map[string]<-chan OutputChunk{"writer": w.Live, "obs-1": o1.Live, "obs-2": o2.Live} {
		c := waitForChunk(t, ch, "ping")
		if !bytes.Contains(c.Payload, []byte("ping")) {
			t.Errorf("%s: expected 'ping' in chunk", label)
		}
	}
}

func TestWriterConflictWithObserverAllowed(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "conflict")

	if _, err := sup.Attach("conflict", "writer-1", 0, AttachRoleWriter); err != nil {
		t.Fatalf("Attach writer-1: %v", err)
	}
	// Second writer must fail.
	if _, err := sup.Attach("conflict", "writer-2", 0, AttachRoleWriter); !errors.Is(err, ErrWriterConflict) {
		t.Fatalf("want ErrWriterConflict, got %v", err)
	}
	// Observers are always allowed.
	if _, err := sup.Attach("conflict", "obs-1", 0, AttachRoleObserver); err != nil {
		t.Fatalf("Attach observer while writer held: %v", err)
	}
}

func TestClaimWriterForce(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "claim")

	// First client attaches as observer (will be upgraded to writer via ClaimWriter).
	if _, err := sup.Attach("claim", "old-writer", 0, AttachRoleWriter); err != nil {
		t.Fatalf("Attach old-writer: %v", err)
	}
	// New client attaches as observer.
	if _, err := sup.Attach("claim", "new-client", 0, AttachRoleObserver); err != nil {
		t.Fatalf("Attach new-client as observer: %v", err)
	}

	// Force-claim the writer slot.
	result, err := sup.ClaimWriter("claim", "new-client", true)
	if err != nil {
		t.Fatalf("ClaimWriter force: %v", err)
	}
	if result.PreviousWriterClientID != "old-writer" {
		t.Errorf("PreviousClientID=%q want %q", result.PreviousWriterClientID, "old-writer")
	}

	// Confirm old-writer is now observer.
	info, err := sup.Get("claim")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if info.ActiveWriterClientID != "new-client" {
		t.Errorf("ActiveWriterClientID=%q want new-client", info.ActiveWriterClientID)
	}
}

func TestClaimWriterNoForceConflict(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "claim-noforce")

	if _, err := sup.Attach("claim-noforce", "existing-writer", 0, AttachRoleWriter); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if _, err := sup.Attach("claim-noforce", "new-obs", 0, AttachRoleObserver); err != nil {
		t.Fatalf("Attach observer: %v", err)
	}

	_, err := sup.ClaimWriter("claim-noforce", "new-obs", false)
	if !errors.Is(err, ErrWriterConflict) {
		t.Fatalf("want ErrWriterConflict without force, got %v", err)
	}
}

func TestReleaseWriter(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "release")

	if _, err := sup.Attach("release", "the-writer", 0, AttachRoleWriter); err != nil {
		t.Fatalf("Attach: %v", err)
	}

	info, err := sup.Get("release")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if info.ActiveWriterClientID != "the-writer" {
		t.Fatalf("expected the-writer to hold writer slot")
	}

	if err := sup.ReleaseWriter("release", "the-writer"); err != nil {
		t.Fatalf("ReleaseWriter: %v", err)
	}

	info, err = sup.Get("release")
	if err != nil {
		t.Fatalf("Get after release: %v", err)
	}
	if info.ActiveWriterClientID != "" {
		t.Errorf("ActiveWriterClientID=%q want empty after release", info.ActiveWriterClientID)
	}
}

func TestReleaseWriterNonWriter(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "release-nonwriter")

	if _, err := sup.Attach("release-nonwriter", "obs", 0, AttachRoleObserver); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	// Releasing when you are not the writer should error.
	if err := sup.ReleaseWriter("release-nonwriter", "obs"); err == nil {
		t.Fatal("expected error releasing writer as observer, got nil")
	}
}

func TestDetachClearsWriterSlot(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "detach-clear")

	state, err := sup.Attach("detach-clear", "wr", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	_ = state

	if _, err := sup.Detach("detach-clear", "wr"); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	info, err := sup.Get("detach-clear")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if info.ActiveWriterClientID != "" {
		t.Errorf("ActiveWriterClientID=%q want empty after detach", info.ActiveWriterClientID)
	}
}

// TestNotifyWriterClaimedFanout verifies that NotifyWriterClaimed broadcasts a
// ChunkTypeWriterClaimed control chunk to all attached observers and that the
// chunk is NOT appended to the replay buffer.
func TestNotifyWriterClaimedFanout(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "notify-claim")

	w, err := sup.Attach("notify-claim", "writer", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach writer: %v", err)
	}
	o1, err := sup.Attach("notify-claim", "obs-1", 0, AttachRoleObserver)
	if err != nil {
		t.Fatalf("Attach obs-1: %v", err)
	}
	o2, err := sup.Attach("notify-claim", "obs-2", 0, AttachRoleObserver)
	if err != nil {
		t.Fatalf("Attach obs-2: %v", err)
	}

	sup.NotifyWriterClaimed("notify-claim", "writer")

	// All three channels should receive the control event.
	for label, ch := range map[string]<-chan OutputChunk{"writer": w.Live, "obs-1": o1.Live, "obs-2": o2.Live} {
		select {
		case chunk := <-ch:
			if chunk.Type != ChunkTypeWriterClaimed {
				t.Errorf("%s: chunk.Type=%v want ChunkTypeWriterClaimed", label, chunk.Type)
			}
			if string(chunk.Payload) != "writer" {
				t.Errorf("%s: payload=%q want %q", label, chunk.Payload, "writer")
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s: timed out waiting for ChunkTypeWriterClaimed", label)
		}
	}

	// Control event must NOT appear in the replay buffer.
	reattach, err := sup.Attach("notify-claim", "replay-check", 0, AttachRoleObserver)
	if err != nil {
		t.Fatalf("Attach replay-check: %v", err)
	}
	for _, c := range reattach.Replay {
		if c.Type == ChunkTypeWriterClaimed || c.Type == ChunkTypeWriterReleased {
			t.Errorf("control chunk type=%v found in replay buffer; should not be persisted", c.Type)
		}
	}
}

// TestNotifyWriterReleasedFanout verifies that NotifyWriterReleased broadcasts
// a ChunkTypeWriterReleased control chunk to all observers without persisting
// it in the replay buffer.
func TestNotifyWriterReleasedFanout(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "notify-release")

	w, err := sup.Attach("notify-release", "wr", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach writer: %v", err)
	}
	obs, err := sup.Attach("notify-release", "obs", 0, AttachRoleObserver)
	if err != nil {
		t.Fatalf("Attach obs: %v", err)
	}

	sup.NotifyWriterReleased("notify-release", "wr")

	for label, ch := range map[string]<-chan OutputChunk{"wr": w.Live, "obs": obs.Live} {
		select {
		case chunk := <-ch:
			if chunk.Type != ChunkTypeWriterReleased {
				t.Errorf("%s: chunk.Type=%v want ChunkTypeWriterReleased", label, chunk.Type)
			}
			if string(chunk.Payload) != "wr" {
				t.Errorf("%s: payload=%q want %q", label, chunk.Payload, "wr")
			}
		case <-time.After(2 * time.Second):
			t.Errorf("%s: timed out waiting for ChunkTypeWriterReleased", label)
		}
	}

	// Control event must NOT appear in the replay buffer.
	reattach, err := sup.Attach("notify-release", "replay-check", 0, AttachRoleObserver)
	if err != nil {
		t.Fatalf("Attach replay-check: %v", err)
	}
	for _, c := range reattach.Replay {
		if c.Type == ChunkTypeWriterClaimed || c.Type == ChunkTypeWriterReleased {
			t.Errorf("control chunk type=%v found in replay buffer; should not be persisted", c.Type)
		}
	}
}

// TestControlEventNotSentToUnknownSession verifies that NotifyWriterClaimed
// and NotifyWriterReleased are no-ops for sessions that do not exist.
func TestControlEventNotSentToUnknownSession(t *testing.T) {
	sup := newTestSupervisor(t)
	// Neither call should panic or return an error.
	sup.NotifyWriterClaimed("does-not-exist", "some-client")
	sup.NotifyWriterReleased("does-not-exist", "some-client")
}

// TestControlEventSeqIsZero verifies that control chunks carry Seq=0 (they are
// not sequenced output chunks and must not increment the ring-buffer sequence).
func TestControlEventSeqIsZero(t *testing.T) {
	sup := newTestSupervisor(t)
	startTestSession(t, sup, "control-seq")

	state, err := sup.Attach("control-seq", "client", 0, AttachRoleWriter)
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	sup.NotifyWriterClaimed("control-seq", "client")

	select {
	case chunk := <-state.Live:
		if chunk.Seq != 0 {
			t.Errorf("control chunk Seq=%d want 0", chunk.Seq)
		}
		if chunk.Type != ChunkTypeWriterClaimed {
			t.Errorf("chunk.Type=%v want ChunkTypeWriterClaimed", chunk.Type)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for control chunk")
	}
}

// TestPTYReadErrorTerminatesSession verifies that a non-EOF PTY read error
// causes the supervisor to force-stop the session. This exercises the fix for
// the issue where a dead PTY left the session alive so clients could flood
// WriteInput against it indefinitely.
func TestPTYReadErrorTerminatesSession(t *testing.T) {
	registry := NewRegistry()
	// Use a provider whose process exits immediately; the PTY will then return
	// an I/O error on the next Read, which is exactly the failure mode we want
	// to handle.
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	// Use a fast-exit command: "true" finishes instantly, closing the PTY.
	trueProv := &exitImmediateTestProvider{testProvider: testProvider{id: "exit-immediate"}}
	if err := registry.Register(trueProv); err != nil {
		t.Fatalf("Register exit-immediate: %v", err)
	}

	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute)
	defer sup.Close()

	_, err := sup.Start(context.Background(), SessionConfig{
		ProjectID:   "proj-pty-err",
		SessionID:   "pty-err-1",
		RepoPath:    t.TempDir(),
		Options:     map[string]string{"provider": "exit-immediate"},
		InitialCols: 80,
		InitialRows: 24,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// After the process exits the PTY read will error; the session should
	// transition to Stopped or Failed without manual intervention. The
	// force-stop path may also remove the session from the live map, so
	// ErrSessionNotFound is also a valid termination signal.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		info, getErr := sup.Get("pty-err-1")
		if errors.Is(getErr, ErrSessionNotFound) {
			return // session force-removed after PTY error
		}
		if getErr == nil && (info.State == SessionStateStopped || info.State == SessionStateFailed) {
			return // session cleaned up as expected
		}
		time.Sleep(50 * time.Millisecond)
	}
	info, getErr := sup.Get("pty-err-1")
	if errors.Is(getErr, ErrSessionNotFound) {
		return
	}
	var state SessionState
	if info != nil {
		state = info.State
	}
	t.Fatalf("session did not terminate after PTY closed: state=%v getErr=%v", state, getErr)
}

// exitImmediateTestProvider runs "true" (exits immediately) via PTY.
type exitImmediateTestProvider struct {
	testProvider
}

func (p *exitImmediateTestProvider) ID() string { return "exit-immediate" }
func (p *exitImmediateTestProvider) BuildCommand(ctx context.Context, cfg SessionConfig) (*exec.Cmd, error) {
	truePath, err := exec.LookPath("true")
	if err != nil {
		truePath = "/usr/bin/true"
	}
	return exec.CommandContext(ctx, truePath), nil
}

type blockingTerminalStore struct {
	SessionStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingTerminalStore) Save(info SessionInfo) error {
	if info.State == SessionStateStopped || info.State == SessionStateFailed {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.SessionStore.Save(info)
}

type blockingInitialStore struct {
	SessionStore
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingInitialStore) Save(info SessionInfo) error {
	if info.State == SessionStateRunning {
		s.once.Do(func() {
			close(s.entered)
			<-s.release
		})
	}
	return s.SessionStore.Save(info)
}

func TestShutdownDeadlineWhileInitialStoreWriteBlocked(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	blocked := &blockingInitialStore{SessionStore: store, entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(blocked.release) }) }
	defer release()
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(blocked))
	repo := t.TempDir()
	startDone := make(chan error, 1)
	go func() {
		_, err := sup.Start(context.Background(), SessionConfig{ProjectID: "project", SessionID: "blocked-initial-save", RepoPath: repo, Options: map[string]string{"provider": "fake"}})
		startDone <- err
	}()
	select {
	case <-blocked.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("initial store write did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- sup.Shutdown(ctx) }()
	select {
	case err := <-shutdownDone:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("initial store write blocked shutdown beyond its deadline")
	}
	release()
	if err := <-startDone; err != nil {
		t.Fatalf("start: %v", err)
	}
	settleCtx, settleCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer settleCancel()
	if err := sup.waitForAllSessions(settleCtx); err != nil {
		t.Fatalf("terminal write after release: %v", err)
	}
}

func TestShutdownWaitsForTerminalStoreWrite(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testProvider{id: "fake"}); err != nil {
		t.Fatal(err)
	}
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	blocked := &blockingTerminalStore{SessionStore: store, entered: make(chan struct{}), release: make(chan struct{})}
	telemetryObserver := &telemetrySpy{ended: make(chan struct{}), closed: make(chan struct{})}
	controlObserver := newControlSpy()
	sup := NewSupervisor(registry, DefaultPolicy(), 1024, time.Minute, WithStore(blocked), WithTelemetry(telemetryObserver), WithControlObserver(controlObserver))
	if _, err := sup.Start(context.Background(), SessionConfig{ProjectID: "project", SessionID: "persist-before-return", RepoPath: t.TempDir(), Options: map[string]string{"provider": "fake"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sup.Shutdown(ctx) }()
	select {
	case <-blocked.entered:
	case <-ctx.Done():
		close(blocked.release)
		t.Fatal("terminal write did not start")
	}
	select {
	case <-telemetryObserver.ended:
	default:
		t.Fatal("terminal telemetry was delayed behind persistence")
	}
	states := controlObserver.states()
	if len(states) == 0 || states[len(states)-1] != SessionStateStopped {
		t.Fatalf("terminal control notification was delayed behind persistence: %v", states)
	}
	select {
	case <-telemetryObserver.closed:
		t.Fatal("telemetry closed before persistence completed")
	case <-controlObserver.closeSeen:
		t.Fatal("control observer closed before persistence completed")
	default:
	}
	select {
	case err := <-done:
		close(blocked.release)
		t.Fatalf("shutdown returned before terminal write: %v", err)
	case <-time.After(75 * time.Millisecond):
	}
	close(blocked.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	infos, err := store.LoadAll()
	if err != nil || len(infos) != 1 || infos[0].State != SessionStateStopped || !infos[0].ExitRecorded {
		t.Fatalf("terminal state not persisted: %+v, %v", infos, err)
	}
}
