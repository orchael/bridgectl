package reposetup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/provider"
)

type setupSessionProvider struct{}

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "bridgectl-reposetup-test-config-")
	if err != nil {
		os.Exit(1)
	}
	if err := os.Setenv("XDG_CONFIG_HOME", dir); err != nil {
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func (setupSessionProvider) ID() string                    { return "setup-test" }
func (setupSessionProvider) Binary() string                { return "cat" }
func (setupSessionProvider) PromptPattern() *regexp.Regexp { return nil }
func (setupSessionProvider) StartupTimeout() time.Duration { return time.Second }
func (setupSessionProvider) StopGrace() time.Duration      { return time.Second }
func (setupSessionProvider) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, "cat")
	cmd.Dir, cmd.Env = cfg.RepoPath, cfg.Env
	return cmd, nil
}
func (setupSessionProvider) ValidateStartup(context.Context) error   { return nil }
func (setupSessionProvider) Health(context.Context) error            { return nil }
func (setupSessionProvider) Version(context.Context) (string, error) { return "test", nil }

func TestSupervisorStartSerializesDistinctSnapshotEnvironments(t *testing.T) {
	repo := t.TempDir()
	writeSetup(t, repo, "version: 1\nsetup:\n  - mkdir .setup-running\n  - sleep 0.1\n  - rmdir .setup-running\n")
	registry := bridge.NewRegistry()
	if err := registry.Register(setupSessionProvider{}); err != nil {
		t.Fatal(err)
	}
	coordinator := NewCoordinator(Options{Enabled: true})
	sup := bridge.NewSupervisor(registry, bridge.DefaultPolicy(), 1024, time.Minute, bridge.WithRepoSetupRunner(coordinator))
	defer sup.Close()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = sup.Start(context.Background(), bridge.SessionConfig{
				ProjectID: "project", SessionID: fmt.Sprintf("snapshot-%d", i), RepoPath: repo,
				Options: map[string]string{"provider": "setup-test"}, Env: []string{"PATH=" + os.Getenv("PATH"), fmt.Sprintf("LAUNCH=%d", i)},
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
	}
}

func TestSupervisorStartSerializesSiblingDirectories(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(repo, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeSetup(t, repo, "version: 1\nsetup:\n  - mkdir ../.setup-running\n  - sleep 0.1\n  - rmdir ../.setup-running\n")
	c := NewCoordinator(Options{Enabled: true})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, name := range []string{"a", "b"} {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			_, errs[i] = c.Prepare(context.Background(), filepath.Join(repo, name), []string{"PATH=" + os.Getenv("PATH")})
		}(i, name)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("sibling %d: %v", i, err)
		}
	}
	if len(c.repoLocks) != 0 {
		t.Fatalf("repository locks retained after setup: %d", len(c.repoLocks))
	}
}

func TestCancelledSetupWaiterReturnsBeforeRepositoryLockRelease(t *testing.T) {
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(repo, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeSetup(t, repo, "version: 1\nsetup:\n  - touch ../started\n  - sleep 0.5\n")
	c := NewCoordinator(Options{Enabled: true})
	firstDone := make(chan error, 1)
	go func() {
		_, err := c.Prepare(context.Background(), filepath.Join(repo, "a"), []string{"PATH=" + os.Getenv("PATH")})
		firstDone <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(repo, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first setup did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	secondDone := make(chan error, 1)
	go func() {
		_, err := c.Prepare(ctx, filepath.Join(repo, "b"), []string{"PATH=" + os.Getenv("PATH"), "SECOND=1"})
		secondDone <- err
	}()
	cancel()
	select {
	case err := <-secondDone:
		if !errors.Is(err, ErrSetupFailed) {
			t.Fatalf("cancelled waiter: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("cancelled waiter remained blocked")
	}
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func TestCancelledSharedSetupCanBeRetriedByLiveCaller(t *testing.T) {
	repo := t.TempDir()
	countFile := filepath.Join(repo, "setup-count")
	writeSetup(t, repo, fmt.Sprintf("version: 1\nsetup:\n  - printf x >> %q; export SETUP_RETRIED=yes\n", countFile))
	c := NewCoordinator(Options{Enabled: true})
	raw, err := c.SnapshotProject(repo, "project", "")
	if err != nil {
		t.Fatal(err)
	}
	snapshot := raw.(*projectSnapshot)
	baseEnv := []string{"PATH=" + os.Getenv("PATH")}
	envHash := sha256.Sum256([]byte(strings.Join(baseEnv, "\x00")))
	key := snapshot.repoPath + "\x00" + snapshot.fingerprint + "\x00" + fmt.Sprintf("%x", envHash)
	started, release := make(chan struct{}), make(chan struct{})
	old := c.group.DoChan(key, func() (any, error) {
		close(started)
		<-release
		return nil, fmt.Errorf("%w: %w", ErrSetupFailed, context.Canceled)
	})
	<-started
	result := make(chan error, 2)
	for range 2 {
		go func() {
			env, err := snapshot.Prepare(context.Background(), baseEnv)
			if err == nil && envValue(env, "SETUP_RETRIED") != "yes" {
				err = errors.New("setup did not retry")
			}
			result <- err
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	if oldResult := <-old; !oldResult.Shared {
		t.Fatal("live caller did not join the cancelled setup attempt")
	}
	for range 2 {
		select {
		case err := <-result:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("live caller did not retry cancelled setup")
		}
	}
	data, err := os.ReadFile(countFile)
	if err != nil || string(data) != "x" {
		t.Fatalf("setup executed %d times: %v", len(data), err)
	}
}

func TestDisabledSetupKeepsBridgePolicy(t *testing.T) {
	repo := t.TempDir()
	writeSetup(t, repo, "version: 1\nsetup: [exit 1]\nenv: {FROM_SETUP: yes}\nbridge: {required: true, url: 'https://bridge.example'}\n")
	c := NewCoordinator(Options{Enabled: false})
	snapshot, err := c.SnapshotProject(repo, "project", "")
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.BridgeRequired() || snapshot.BridgeURL() != "https://bridge.example" {
		t.Fatalf("policy lost: %v %q", snapshot.BridgeRequired(), snapshot.BridgeURL())
	}
	env, err := snapshot.Prepare(context.Background(), []string{"KEEP=1"})
	if err != nil || len(env) != 1 || env[0] != "KEEP=1" {
		t.Fatalf("disabled setup: %v %v", env, err)
	}
	if len(snapshot.SecretWrapper()) != 0 {
		t.Fatal("disabled setup retained secret wrapper")
	}
}

func TestDisabledSetupIgnoresInvalidAndChangedExecutionSettings(t *testing.T) {
	repo := t.TempDir()
	writeSetup(t, repo, "version: 1\nshell: unsupported-shell\nsetup: [exit 1]\nbridge: {required: false, url: 'https://bridge.example'}\n")
	c := NewCoordinator(Options{Enabled: false})
	first, err := c.SnapshotProject(repo, "project", "")
	if err != nil {
		t.Fatal(err)
	}
	registry := bridge.NewRegistry()
	if err := registry.Register(setupSessionProvider{}); err != nil {
		t.Fatal(err)
	}
	sup := bridge.NewSupervisor(registry, bridge.DefaultPolicy(), 1024, time.Minute, bridge.WithRepoSetupRunner(c))
	defer sup.Close()
	cfg := bridge.SessionConfig{ProjectID: "project", SessionID: "first", RepoPath: repo, Options: map[string]string{"provider": "setup-test"}}
	if _, _, err := sup.StartOrReuse(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	writeSetup(t, repo, "version: 1\nshell: another-unsupported-shell\nsetup: [exit 2]\nbridge: {required: false, url: 'https://bridge.example'}\n")
	second, err := c.SnapshotProject(repo, "project", "")
	if err != nil {
		t.Fatal(err)
	}
	if first.Fingerprint() != second.Fingerprint() {
		t.Fatal("ignored setup fields changed reuse identity")
	}
	cfg.SessionID = "second"
	info, reused, err := sup.StartOrReuse(context.Background(), cfg)
	if err != nil || !reused || info.SessionID != "first" {
		t.Fatalf("disabled setup reuse: %+v, %v, %v", info, reused, err)
	}
}

func TestPrepareNoConfigReturnsBaseEnv(t *testing.T) {
	c := NewCoordinator(Options{Enabled: true})
	env, err := c.Prepare(context.Background(), t.TempDir(), []string{"PATH=/bin", "KEEP=1"})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := strings.Join(env, "\n"); !strings.Contains(got, "KEEP=1") {
		t.Fatalf("env=%v want KEEP=1", env)
	}
}

func TestProjectSnapshotKeepsLaunchConfigurationAfterEdit(t *testing.T) {
	repo := t.TempDir()
	path := filepath.Join(repo, ".bridgectl.yaml")
	first := "version: 1\nenv:\n  SNAPSHOT_VALUE: first\nsecrets:\n  aws:\n    names: [first/secret]\n"
	second := "version: 1\nenv:\n  SNAPSHOT_VALUE: second\nsecrets:\n  aws:\n    names: [second/secret]\n"
	if err := os.WriteFile(path, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(Options{Enabled: true})
	snapshot, err := c.SnapshotProject(repo, "project", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(second), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := snapshot.Prepare(context.Background(), []string{"PATH=" + os.Getenv("PATH")})
	if err != nil || envValue(env, "SNAPSHOT_VALUE") != "first" {
		t.Fatalf("snapshot environment = %q, %v", envValue(env, "SNAPSHOT_VALUE"), err)
	}
	if got := strings.Join(snapshot.SecretWrapper(), " "); !strings.Contains(got, "first/secret") || strings.Contains(got, "second/secret") {
		t.Fatalf("snapshot wrapper = %q", got)
	}
	later, err := c.SnapshotProject(repo, "project", "")
	if err != nil || later.Fingerprint() == snapshot.Fingerprint() {
		t.Fatalf("config edit did not change fingerprint: %v", err)
	}
}

func TestUserSetupRejectsDuplicateCanonicalDirectories(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "repo-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	user := "directories:\n  " + repo + ": {}\n  " + link + ": {}\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadUserSetupConfigFor(repo, "", "")
	if err == nil || !strings.Contains(err.Error(), "resolve to the same path") {
		t.Fatalf("duplicate directory error = %v", err)
	}
}

func TestUserSetupProjectIdentitySelectsSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadUserSetupConfigFor(repo, "beta-id", "beta"); err == nil {
		t.Fatal("missing execution-host alias was accepted")
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	user := "projects:\n  alpha:\n    path: " + repo + "\n    id: alpha-id\n    env: {PROJECT_SECRET: alpha}\n  beta:\n    path: " + repo + "\n    id: beta-id\n    env: {PROJECT_SECRET: beta}\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadUserSetupConfigFor(repo, "beta-id", "")
	if err != nil || cfg.Env["PROJECT_SECRET"] != "beta" {
		t.Fatalf("legacy project identity: %+v, %v", cfg, err)
	}
	other, err := loadUserSetupConfigFor(repo, "other-id", "")
	if err != nil || other.Env["PROJECT_SECRET"] != "" {
		t.Fatalf("unmapped project inherited named-project secrets: %+v, %v", other, err)
	}
	if _, err := loadUserSetupConfigFor(repo, "beta-id", "alpha"); err == nil {
		t.Fatal("wrong explicit alias was accepted")
	}
}

func TestUserSetupPrefersDeeperProjectAfterParentTie(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	parent := filepath.Join(home, "work")
	child := filepath.Join(parent, "repo")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	user := "projects:\n  a:\n    path: " + parent + "\n    id: shared\n    env: {SELECTED: a}\n  b:\n    path: " + parent + "\n    id: shared\n    env: {SELECTED: b}\n  z:\n    path: " + child + "\n    id: shared\n    env: {SELECTED: z}\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadUserSetupConfigFor(child, "shared", "")
	if err != nil || cfg.Env["SELECTED"] != "z" {
		t.Fatalf("deeper setup = %+v, %v", cfg, err)
	}
	coordinator := NewCoordinator(Options{Enabled: false})
	supervisor := bridge.NewSupervisor(bridge.NewRegistry(), bridge.DefaultPolicy(), 1024, time.Minute, bridge.WithRepoSetupRunner(coordinator))
	defer supervisor.Close()
	implicit := bridge.SessionConfig{ProjectID: "shared", RepoPath: child}
	if err := supervisor.SnapshotSetup(&implicit); err != nil || implicit.ProjectAlias != "z" {
		t.Fatalf("implicit alias = %q, %v", implicit.ProjectAlias, err)
	}
	explicit := bridge.SessionConfig{ProjectID: "shared", ProjectAlias: "a", RepoPath: child}
	if err := supervisor.SnapshotSetup(&explicit); err != nil || explicit.ProjectAlias != "a" {
		t.Fatalf("explicit alias = %q, %v", explicit.ProjectAlias, err)
	}
}

func TestNormalizedSetupRemoteIgnoresCustomSSHUser(t *testing.T) {
	scp := normalizedSetupRemote("deploy@example.com:Team/Repo.git")
	ssh := normalizedSetupRemote("ssh://deploy@example.com/Team/Repo.git")
	if scp != ssh || scp != "example.com/Team/Repo" {
		t.Fatalf("SCP %q != SSH URL %q", scp, ssh)
	}
}

func TestPrepareUserConfigWithoutRepoFileAndRepoOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "src", "project")
	nested := filepath.Join(repo, "nested")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	user := "defaults:\n  env:\n    SOURCE: global\n  setup:\n    - export FROM_SCRIPT=user\ndirectories:\n  " + repo + ":\n    env:\n      SOURCE: directory\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(Options{Enabled: true})
	env, err := c.Prepare(context.Background(), nested, []string{"PATH=" + os.Getenv("PATH")})
	if err != nil || envValue(env, "SOURCE") != "directory" || envValue(env, "FROM_SCRIPT") != "user" {
		t.Fatalf("user-only setup: SOURCE=%q FROM_SCRIPT=%q err=%v", envValue(env, "SOURCE"), envValue(env, "FROM_SCRIPT"), err)
	}
	writeSetup(t, repo, "version: 1\nenv:\n  SOURCE: repo\nsetup:\n  - export FROM_SCRIPT=repo\n")
	env, err = c.Prepare(context.Background(), nested, []string{"PATH=" + os.Getenv("PATH")})
	if err != nil || envValue(env, "SOURCE") != "repo" || envValue(env, "FROM_SCRIPT") != "repo" {
		t.Fatalf("repo override: SOURCE=%q FROM_SCRIPT=%q err=%v", envValue(env, "SOURCE"), envValue(env, "FROM_SCRIPT"), err)
	}
}

func TestPrepareCanonicalizesSymlinkedUserMapping(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "real-project")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "project-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	user := "directories:\n  " + link + ":\n    env:\n      LINK_MAPPING: selected\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := NewCoordinator(Options{Enabled: true}).Prepare(context.Background(), repo, []string{"PATH=" + os.Getenv("PATH")})
	if err != nil || envValue(env, "LINK_MAPPING") != "selected" {
		t.Fatalf("symlink mapping: LINK_MAPPING=%q err=%v", envValue(env, "LINK_MAPPING"), err)
	}
}

func TestSetupRemoteDiscoveryIgnoresInheritedGitDirectory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	repo := t.TempDir()
	for _, args := range [][]string{{"-C", repo, "init", "-q"}, {"-C", repo, "config", "remote.origin.url", "ssh://git@example.com:2222/Team/Repo.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Env = isolatedSetupGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), ".git"))
	if got := originForSetup(repo); got != "example.com:2222/Team/Repo" {
		t.Fatalf("originForSetup=%q", got)
	}
}

func TestProjectSelectorKeepsCollidingAliasSecretsScoped(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "shared")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	config := "projects:\n  alpha:\n    path: " + repo + "\n    id: alpha-id\n    env:\n      SELECTED: alpha\n    secrets:\n      aws:\n        names: [alpha-secret]\n  beta:\n    path: " + repo + "\n    id: beta-id\n    env:\n      SELECTED: beta\n    secrets:\n      aws:\n        names: [beta-secret]\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(Options{Enabled: true})
	env, err := c.PrepareProject(context.Background(), repo, "beta-id", "beta", []string{"PATH=" + os.Getenv("PATH")})
	if err != nil || envValue(env, "SELECTED") != "beta" {
		t.Fatalf("selected setup: %q, %v", envValue(env, "SELECTED"), err)
	}
	args, err := c.SecretWrapperProject(repo, "beta-id", "beta")
	if err != nil || !strings.Contains(strings.Join(args, " "), "beta-secret") || strings.Contains(strings.Join(args, " "), "alpha-secret") {
		t.Fatalf("selected secret wrapper: %v, %v", args, err)
	}
	if _, err := c.FingerprintProject(repo, "alpha-id", "beta"); err == nil {
		t.Fatal("alias with mismatched project identity was accepted")
	}
}

func TestSecretProcessUsesHostAWSIdentityAfterCoordinatorFilter(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "test-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	t.Setenv("AWS_SESSION_TOKEN", "test-session")
	c := NewCoordinator(Options{Enabled: true, BaseEnv: func() []string { return provider.FilterEnv(os.Environ()) }})
	env, err := c.Prepare(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if envValue(env, "AWS_SECRET_ACCESS_KEY") != "" {
		t.Fatal("coordinator leaked AWS credential into ordinary provider environment")
	}
	wrapperEnv := bridge.SecretProcessEnv(env, os.Environ())
	if envValue(wrapperEnv, "AWS_SECRET_ACCESS_KEY") != "test-secret" || envValue(wrapperEnv, "AWS_SESSION_TOKEN") != "test-session" {
		t.Fatal("session wrapper did not receive execution-host AWS identity")
	}
}

func TestExecutionHostBridgeRequirementUsesEffectiveConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte("defaults:\n  bridge:\n    required: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(Options{Enabled: true})
	if required, err := c.BridgeRequiredProject(repo, "local", ""); err != nil || !required {
		t.Fatalf("user-required Bridge: %v, %v", required, err)
	}
	writeSetup(t, repo, "version: 1\nbridge:\n  required: false\n")
	if required, err := c.BridgeRequiredProject(repo, "local", ""); err != nil || required {
		t.Fatalf("repo Bridge override: %v, %v", required, err)
	}
}

func TestFingerprintChangesWithoutExecutingSetup(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "project")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(configDir, "projects.yaml")
	marker := filepath.Join(home, "executed")
	first := "defaults:\n  setup:\n    - touch " + marker + "\n"
	if err := os.WriteFile(configPath, []byte(first), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(Options{Enabled: true})
	before, err := c.Fingerprint(repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("fingerprint executed setup: %v", err)
	}
	if err := os.WriteFile(configPath, []byte(first+"  timeout: 3s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := c.Fingerprint(repo)
	if err != nil || before == after {
		t.Fatalf("fingerprint did not change: before=%q after=%q err=%v", before, after, err)
	}
}

func TestSecretWrapperUsesEffectiveConfigWithoutFetchingSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "project")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	user := "defaults:\n  secrets:\n    aws:\n      names: [user/agent]\n      region: us-west-2\n      profile: default-agent\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewCoordinator(Options{Enabled: true})
	args, err := c.SecretWrapper(repo)
	if err != nil || strings.Join(args, " ") != "env-secrets aws --secret user/agent --region us-west-2 --profile default-agent --no-shell --" {
		t.Fatalf("default secret wrapper = %v, %v", args, err)
	}
	user = fmt.Sprintf("defaults:\n  secrets:\n    aws:\n      names: [user/agent]\n      region: us-west-2\n      profile: default-agent\ndirectories:\n  %q:\n    secrets:\n      aws:\n        names: [directory/agent]\n        region: us-east-2\n", repo)
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	args, err = c.SecretWrapper(repo)
	if err != nil || strings.Join(args, " ") != "env-secrets aws --secret directory/agent --region us-east-2 --no-shell --" {
		t.Fatalf("directory secret wrapper = %v, %v", args, err)
	}
	writeSetup(t, repo, "version: 1\nsecrets:\n  aws:\n    names: [repo/agent]\n")
	args, err = c.SecretWrapper(repo)
	if err != nil || strings.Join(args, " ") != "env-secrets aws --secret repo/agent --no-shell --" {
		t.Fatalf("repo secret wrapper = %v, %v", args, err)
	}
}

func TestRepoSetupAcceptsUpdateSettings(t *testing.T) {
	repo := t.TempDir()
	writeSetup(t, repo, "version: 1\nsetup:\n  - export FROM_SETUP=ready\nupdate:\n  login: true\n  doctor: true\n  bridge: https://bridge.orchael.com\n")
	c := NewCoordinator(Options{Enabled: true})
	env, err := c.Prepare(context.Background(), repo, []string{"PATH=" + os.Getenv("PATH")})
	if err != nil {
		t.Fatal(err)
	}
	if got := envValue(env, "FROM_SETUP"); got != "ready" {
		t.Fatalf("FROM_SETUP = %q, want ready", got)
	}
}

func TestPrepareDisabledReturnsProvidedEnv(t *testing.T) {
	c := NewCoordinator(Options{
		Enabled: false,
		BaseEnv: func() []string {
			return []string{"KEEP=default-base"}
		},
	})
	env, err := c.Prepare(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := envValue(env, "KEEP"); got != "default-base" {
		t.Fatalf("KEEP=%q want default-base", got)
	}
}

func TestPrepareDisabledZeroValueCoordinatorUsesProcessEnv(t *testing.T) {
	t.Setenv("BRIDGE_REPOSETUP_BASE_ENV_TEST", "present")
	c := &Coordinator{}
	env, err := c.Prepare(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := envValue(env, "BRIDGE_REPOSETUP_BASE_ENV_TEST"); got != "present" {
		t.Fatalf("BRIDGE_REPOSETUP_BASE_ENV_TEST=%q want present", got)
	}
}

func TestPrepareNilCoordinatorUsesProcessEnv(t *testing.T) {
	t.Setenv("BRIDGE_REPOSETUP_NIL_BASE_ENV_TEST", "present")
	var c *Coordinator
	env, err := c.Prepare(context.Background(), t.TempDir(), nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := envValue(env, "BRIDGE_REPOSETUP_NIL_BASE_ENV_TEST"); got != "present" {
		t.Fatalf("BRIDGE_REPOSETUP_NIL_BASE_ENV_TEST=%q want present", got)
	}
}

func TestPrepareRunsSetupAndCapturesEnvironment(t *testing.T) {
	repo := t.TempDir()
	writeSetup(t, repo, `
version: 1
shell: bash
timeout: 5s
env:
  FROM_ENV: configured
setup:
  - export FROM_SETUP="$FROM_ENV-done"
`)

	c := NewCoordinator(Options{
		Enabled:        true,
		DefaultTimeout: time.Second,
		MaxTimeout:     10 * time.Second,
		BaseEnv: func() []string {
			return []string{"PATH=" + os.Getenv("PATH")}
		},
	})
	env, err := c.Prepare(context.Background(), repo, nil)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if got := envValue(env, "FROM_ENV"); got != "configured" {
		t.Fatalf("FROM_ENV=%q want configured", got)
	}
	if got := envValue(env, "FROM_SETUP"); got != "configured-done" {
		t.Fatalf("FROM_SETUP=%q want configured-done", got)
	}
}

func TestPrepareTimesOut(t *testing.T) {
	repo := t.TempDir()
	writeSetup(t, repo, `
version: 1
setup:
  - sleep 5
`)

	c := NewCoordinator(Options{Enabled: true, DefaultTimeout: 50 * time.Millisecond, MaxTimeout: time.Second})
	_, err := c.Prepare(context.Background(), repo, []string{"PATH=" + os.Getenv("PATH")})
	if !errors.Is(err, ErrSetupFailed) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Prepare error=%v want timeout setup failure", err)
	}
}

func TestPrepareFailsWhenTimeoutExceedsMax(t *testing.T) {
	repo := t.TempDir()
	writeSetup(t, repo, `
version: 1
timeout: 20s
setup:
  - true
`)

	c := NewCoordinator(Options{Enabled: true, DefaultTimeout: time.Second, MaxTimeout: 2 * time.Second})
	_, err := c.Prepare(context.Background(), repo, []string{"PATH=" + os.Getenv("PATH")})
	if !errors.Is(err, ErrSetupFailed) || !strings.Contains(err.Error(), "exceeds max_timeout") {
		t.Fatalf("Prepare error=%v want max timeout setup failure", err)
	}
}

func TestLoadConfigValidationErrors(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "bad version", content: `version: 2`, want: "version must be 1"},
		{name: "bad shell", content: "version: 1\nshell: fish\n", want: "unsupported shell"},
		{name: "empty setup", content: "version: 1\nsetup: [\"\"]\n", want: "setup[0]"},
		{name: "bad env key", content: "version: 1\nenv:\n  1BAD: value\n", want: "env key"},
		{name: "bad yaml", content: "version: [", want: "parse"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			writeSetup(t, repo, tc.content)
			c := NewCoordinator(Options{Enabled: true})
			_, err := c.Prepare(context.Background(), repo, []string{"PATH=" + os.Getenv("PATH")})
			if !errors.Is(err, ErrSetupFailed) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Prepare error=%v want %q", err, tc.want)
			}
		})
	}
}

func TestResolveConfigPathRejectsEscapes(t *testing.T) {
	repo := t.TempDir()
	for _, configPath := range []string{"/tmp/setup.yaml", "../setup.yaml"} {
		_, _, err := resolveConfigPath(repo, configPath)
		if !errors.Is(err, ErrSetupFailed) {
			t.Fatalf("resolveConfigPath(%q) error=%v want setup failure", configPath, err)
		}
	}
}

func TestParseCapturedEnvRequiresMarker(t *testing.T) {
	_, err := parseCapturedEnv([]byte("NO_MARKER=1\x00"))
	if err == nil || !strings.Contains(err.Error(), "marker missing") {
		t.Fatalf("parseCapturedEnv error=%v want marker missing", err)
	}
}

func TestDefaultRedact(t *testing.T) {
	got := defaultRedact("OPENAI_API_KEY=secret OTHER=value TOKEN=tok")
	if strings.Contains(got, "secret") || strings.Contains(got, "tok") {
		t.Fatalf("defaultRedact leaked secret: %q", got)
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("defaultRedact=%q want redaction marker", got)
	}
}

func TestPrepareFailsOnCommandErrorWithoutExposingOutput(t *testing.T) {
	repo := t.TempDir()
	writeSetup(t, repo, `
version: 1
setup:
  - echo "API_KEY=secret-value"
  - exit 7
`)

	c := NewCoordinator(Options{
		Enabled:        true,
		DefaultTimeout: time.Second,
		MaxTimeout:     2 * time.Second,
		Redact: func(s string) string {
			return strings.ReplaceAll(s, "secret-value", "[REDACTED]")
		},
	})
	_, err := c.Prepare(context.Background(), repo, []string{"PATH=" + os.Getenv("PATH")})
	if !errors.Is(err, ErrSetupFailed) {
		t.Fatalf("Prepare error=%v want setup failure", err)
	}
	if strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "API_KEY") || !strings.Contains(err.Error(), "agent not started") {
		t.Fatalf("error exposed script output or omitted launch status: %v", err)
	}
}

func TestPrepareBoundsActualSubprocessOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell and /dev/zero")
	}
	repo := t.TempDir()
	config := []byte("version: 1\nsetup:\n  - head -c 4194305 /dev/zero\n")
	if err := os.WriteFile(filepath.Join(repo, ".bridgectl.yaml"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	coordinator := NewCoordinator(Options{Enabled: true})
	if _, err := coordinator.Prepare(context.Background(), repo, nil); err == nil || !strings.Contains(err.Error(), "output exceeded") {
		t.Fatalf("large subprocess output: %v", err)
	}
}

func TestPrepareSerializesConcurrentSameRepoSetup(t *testing.T) {
	repo := t.TempDir()
	countFile := filepath.Join(repo, "count")
	writeSetup(t, repo, `
version: 1
setup:
  - current="$(cat count 2>/dev/null || true)"
  - if [ -z "$current" ]; then current=0; fi
  - echo "$((current + 1))" > count
  - sleep 0.2
  - export SETUP_COUNT="$(cat count)"
`)

	var baseCalls atomic.Int32
	c := NewCoordinator(Options{
		Enabled:        true,
		DefaultTimeout: 2 * time.Second,
		MaxTimeout:     5 * time.Second,
		BaseEnv: func() []string {
			baseCalls.Add(1)
			return []string{"PATH=" + os.Getenv("PATH")}
		},
	})

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			env, err := c.Prepare(context.Background(), repo, nil)
			if err == nil && envValue(env, "SETUP_COUNT") != "1" {
				err = errors.New("unexpected setup count " + envValue(env, "SETUP_COUNT"))
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "1" {
		t.Fatalf("setup count=%q want 1", got)
	}
	if got := baseCalls.Load(); got != 2 {
		t.Fatalf("base env calls=%d want 2", got)
	}
}

func writeSetup(t *testing.T, repo, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, ".bridgectl.yaml"), []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			return strings.TrimPrefix(item, prefix)
		}
	}
	return ""
}

func TestUserSetupMatchesRepoThroughSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo, link := filepath.Join(home, "repo"), filepath.Join(home, "repo-link")
	configDir := filepath.Join(home, ".config", "bridgectl")
	for _, dir := range []string{repo, configDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	user := "projects:\n  crew:\n    path: " + repo + "\n    id: crew\n    env: {SELECTED: project}\ndirectories:\n  " + repo + ":\n    env: {DIR: matched}\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadUserSetupConfigFor(link, "crew", "")
	if err != nil || cfg.Env["SELECTED"] != "project" || cfg.Env["DIR"] != "matched" {
		t.Fatalf("setup via symlinked repo = %+v, %v", cfg, err)
	}
}

func TestResolveEffectiveUsesGivenUserFileAndRepoFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "unused"))
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(home, "custom.yaml")
	user := "defaults:\n  env: {A: one}\n  secrets: {aws: {names: [base], region: us-east-1}}\ndirectories:\n  " + repo + ":\n    env: {B: two}\n"
	if err := os.WriteFile(userFile, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".bridgectl.yaml"), []byte("version: 1\nsetup: [\"true\"]\nenv: {A: repo}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	eff, err := ResolveEffective(userFile, "", repo, "", "")
	if err != nil {
		t.Fatalf("ResolveEffective: %v", err)
	}
	want := []string{"env-secrets", "aws", "--secret", "base", "--region", "us-east-1", "--no-shell", "--"}
	if strings.Join(eff.SecretWrapper, " ") != strings.Join(want, " ") {
		t.Fatalf("wrapper = %q", eff.SecretWrapper)
	}
	if eff.Env["A"] != "repo" || eff.Env["B"] != "two" || len(eff.Setup) != 1 {
		t.Fatalf("effective = %+v", eff)
	}
	if err := os.WriteFile(filepath.Join(repo, "alt.yaml"), []byte("version: 1\nsecrets: {aws: {names: [alt]}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	alt, err := ResolveEffective(userFile, "alt.yaml", repo, "", "")
	if err != nil || !strings.Contains(strings.Join(alt.SecretWrapper, " "), "--secret alt") {
		t.Fatalf("repo_setup.config_path not honored: %v %v", alt.SecretWrapper, err)
	}
	if got := MergeEnv([]string{"A=x", "C=y"}, map[string]string{"A": "z"}); strings.Join(got, ",") != "A=z,C=y" {
		t.Fatalf("MergeEnv = %q", got)
	}
}
