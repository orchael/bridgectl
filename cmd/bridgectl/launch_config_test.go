package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridgecontrol"
	"github.com/orchael/bridgectl/internal/reposetup"
	"github.com/spf13/cobra"
)

func writeTestGitRoot(t *testing.T, repo string) {
	t.Helper()
	gitDir := filepath.Join(repo, ".git")
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestProjectIdentityOverridesKeepProviderAndSecretsAligned(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "repo")
	writeTestGitRoot(t, repo)
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	user := "projects:\n  alpha:\n    path: " + repo + "\n    id: alpha-id\n    provider: claude\n    env: {PROJECT_SECRET: alpha}\n  beta:\n    path: " + repo + "\n    id: beta-id\n    provider: codex\n    env: {PROJECT_SECRET: beta}\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	launch, err := resolveLaunch(repo, "beta-id", "claude", true, true, false, false)
	if err != nil || launch.Provider != "codex" || launch.Project != "beta-id" || launch.ProjectAlias != "beta" {
		t.Fatalf("legacy ID launch = %+v, %v", launch, err)
	}
	coordinator := reposetup.NewCoordinator(reposetup.Options{Enabled: true})
	env, err := coordinator.PrepareProject(context.Background(), repo, launch.Project, launch.ProjectAlias, []string{"PATH=" + os.Getenv("PATH")})
	if err != nil || !strings.Contains(strings.Join(env, "\n"), "PROJECT_SECRET=beta") {
		t.Fatalf("legacy ID setup = %v, %v", env, err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".bridgectl.yaml"), []byte("version: 1\nproject:\n  id: custom-id\nagent:\n  provider: gemini\nenv:\n  OVERRIDE: repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	launch, err = resolveLaunch(repo, "local", "claude", true, false, false, false)
	if err != nil || launch.Project != "custom-id" || launch.Provider != "gemini" || launch.ProjectAlias != "" {
		t.Fatalf("repository override launch = %+v, %v", launch, err)
	}
	env, err = coordinator.PrepareProject(context.Background(), repo, launch.Project, launch.ProjectAlias, []string{"PATH=" + os.Getenv("PATH")})
	joined := strings.Join(env, "\n")
	if err != nil || !strings.Contains(joined, "OVERRIDE=repo") || strings.Contains(joined, "PROJECT_SECRET=") {
		t.Fatalf("repository override setup = %v, %v", env, err)
	}
}

func TestNestedProjectIdentityRejectedOnClientAndExecutionHost(t *testing.T) {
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
	user := "projects:\n  crew:\n    path: " + repo + "\n    project:\n      id: production\n    env: {PROJECT_SECRET: hidden}\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveLaunch(repo, "", "", true, false, false, false); err == nil || !strings.Contains(err.Error(), "top-level id") {
		t.Fatalf("client accepted nested identity: %v", err)
	}
	coordinator := reposetup.NewCoordinator(reposetup.Options{Enabled: true})
	if _, err := coordinator.SnapshotProject(repo, "production", "crew"); err == nil || !strings.Contains(err.Error(), "top-level id") {
		t.Fatalf("execution host accepted nested identity: %v", err)
	}
}

func TestProjectSelectionPrefersDeeperPathAfterParentTie(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "repo")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := &userLaunchConfig{Projects: map[string]projectEntry{
		"a": {Path: parent, ID: "shared"}, "b": {Path: parent, ID: "shared"}, "z": {Path: child, ID: "shared"},
	}}
	name, _, matched, err := projectForDirectory(cfg, child, "shared")
	if err != nil || !matched || name != "z" {
		t.Fatalf("deeper project = %q, %v, %v", name, matched, err)
	}
}

func TestNormalizedRemoteIgnoresCustomSSHUser(t *testing.T) {
	scp := normalizedRemote("deploy@example.com:Team/Repo.git")
	ssh := normalizedRemote("ssh://deploy@example.com/Team/Repo.git")
	if scp != ssh || scp != "example.com/Team/Repo" {
		t.Fatalf("SCP %q != SSH URL %q", scp, ssh)
	}
}

func TestInitCreatesOptionalConfigWithoutOverwrite(t *testing.T) {
	repo := t.TempDir()
	cmd := newInitCmd()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"--provider", "codex", repo})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(repo, ".bridgectl.yaml"))
	if err != nil || !strings.Contains(string(data), "provider: codex") || strings.Contains(string(data), "secret") {
		t.Fatalf("init config = %q, %v", data, err)
	}
	if err := cmd.Execute(); err == nil {
		t.Fatal("init overwrote existing config")
	}
}

func TestDirectorySettingsRejectsDuplicateCanonicalPaths(t *testing.T) {
	repo := t.TempDir()
	link := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	cfg := &userLaunchConfig{Directories: map[string]launchSettings{
		repo: {}, link: {},
	}}
	if _, err := directorySettings(cfg, repo); err == nil || !strings.Contains(err.Error(), "resolve to the same path") {
		t.Fatalf("duplicate directory error = %v", err)
	}
}

func TestResolveLaunchPreservesRequestedSymlinkPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "real-repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "repo-link")
	if err := os.Symlink(repo, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	launch, err := resolveLaunch(link, "local", "claude", true, false, false, false)
	if err != nil || launch.Directory != link {
		t.Fatalf("launch directory = %q, err %v; want %q", launch.Directory, err, link)
	}
}

func TestLaunchMatchesNormalizedGitRemote(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "empty-gitconfig"))
	templateDir := filepath.Join(home, "empty-template")
	if err := os.MkdirAll(templateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_TEMPLATE_DIR", templateDir)
	repo := filepath.Join(home, "checkout")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	init := exec.Command("git", "-C", repo, "init", "-q")
	init.Env = isolatedGitEnv()
	if out, err := init.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	remote := exec.Command("git", "-C", repo, "config", "remote.origin.url", "git@github.com:orchael/crew.git")
	remote.Env = isolatedGitEnv()
	if out, err := remote.CombinedOutput(); err != nil {
		t.Fatalf("git remote: %v %s", err, out)
	}
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	user := "projects:\n  crew:\n    remote: https://github.com/orchael/crew\n    provider: codex\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := resolveLaunch(repo, "local", "claude", true, false, false, false)
	if err != nil || got.Project != "crew" || got.Provider != "codex" {
		t.Fatalf("remote match = %+v, %v", got, err)
	}
}

func TestConfiguredMachineNameUsesUserConfigAndExplicitOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte("machine:\n  name: mark-workstation\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := configuredMachineName(""); err != nil || got != "mark-workstation" {
		t.Fatalf("configured name = %q, %v", got, err)
	}
	if got, err := configuredMachineName("explicit"); err != nil || got != "explicit" {
		t.Fatalf("explicit name = %q, %v", got, err)
	}
	launch, err := resolveLaunch(home, "local", "claude", true, false, false, false)
	if err != nil || launch.MachineName != "mark-workstation" {
		t.Fatalf("launch machine name = %+v, %v", launch, err)
	}
}

func TestLaunchConfigAncestorDiscovery(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "src", "nested")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	writeTestGitRoot(t, root)
	if err := os.WriteFile(filepath.Join(root, ".bridgectl.yaml"), []byte("project:\n  id: orchael/test\nagent:\n  provider: codex\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadLaunchConfig(nested)
	if err != nil {
		t.Fatal(err)
	}
	if cfg == nil || cfg.Project.ID != "orchael/test" || cfg.Agent.Provider != "codex" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

func TestLaunchConfigDoesNotReadParentOutsideGitRepository(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "plain-directory")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	// An empty .git marker is not a repository and must not expose its config.
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".bridgectl.yaml"), []byte("agent:\n  provider: codex\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadLaunchConfig(child)
	if err != nil || cfg != nil {
		t.Fatalf("non-repo parent config was used: %+v %v", cfg, err)
	}
}

func TestBridgeChoiceAndNoninteractiveFailure(t *testing.T) {
	t.Setenv("BRIDGECTL_STATE_DIR", t.TempDir())
	cmd := &cobra.Command{}
	cmd.SetIn(strings.NewReader("s\n"))
	if choice, err := chooseBridgeAction(cmd, false); err != nil || choice != "local" {
		t.Fatalf("standalone choice = %q, %v", choice, err)
	}
	cmd.SetIn(strings.NewReader("s\n"))
	if _, err := chooseBridgeAction(cmd, true); err == nil {
		t.Fatal("required Bridge accepted standalone choice")
	}
	if err := preflightBridge(cmd, resolvedLaunch{BridgeRequired: true}, true); err == nil || !strings.Contains(err.Error(), "agent not started") {
		t.Fatalf("noninteractive missing enrollment = %v", err)
	}
}

func TestPreflightOptionalBridgeAllowsNoninteractiveStandalone(t *testing.T) {
	t.Setenv("BRIDGECTL_STATE_DIR", t.TempDir())
	if err := preflightBridge(&cobra.Command{}, resolvedLaunch{}, true); err != nil {
		t.Fatalf("optional Bridge should allow noninteractive standalone launch: %v", err)
	}
}

func TestPreflightOptionalBridgeIgnoresMalformedTelemetryCredential(t *testing.T) {
	t.Setenv("BRIDGECTL_STATE_DIR", t.TempDir())
	metadataPath, secretPath := bridgeStatePaths()
	if err := atomicJSON(metadataPath, bridgeEnrollment{BridgeURL: "https://BRIDGE.example", InstallationID: "machine"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretPath, []byte(`{"collector_credential":"broken"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := &cobra.Command{}
	if err := preflightBridge(cmd, resolvedLaunch{BridgeURL: "https://bridge.example"}, true); err != nil {
		t.Fatalf("optional Bridge preflight: %v", err)
	}
}

func TestPreflightRequiredBridgeIgnoresMalformedTelemetryWhenControlConnected(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	metadataPath, secretPath := bridgeStatePaths()
	if err := atomicJSON(metadataPath, bridgeEnrollment{BridgeURL: "https://bridge.example", InstallationID: "machine", SchemaVersion: 2, ControlEndpoint: "wss://bridge.example/control"}); err != nil {
		t.Fatal(err)
	}
	secret := `{"collector_credential":"broken","control_credential":"` + validControlCredential + `"}`
	if err := os.WriteFile(secretPath, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := bridgecontrol.WriteStatus(filepath.Join(stateDir, bridgecontrol.StatusFileName), bridgecontrol.Status{State: bridgecontrol.StateConnected, InstallationID: "machine", UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := preflightBridge(&cobra.Command{}, resolvedLaunch{BridgeRequired: true, BridgeURL: "https://bridge.example"}, true); err != nil {
		t.Fatalf("healthy control blocked by telemetry credential: %v", err)
	}
}

func TestProjectRegistryResolution(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte("projects:\n  crew:\n    path: ~/code/orchael/crew\n"), 0600); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, "code", "orchael", "crew")
	if err := os.MkdirAll(want, 0700); err != nil {
		t.Fatal(err)
	}
	got, err := resolveLaunch(".", "crew", "claude", false, true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Directory != want || got.Project != "crew" {
		t.Fatalf("got %+v want directory %q, project crew", got, want)
	}
	got, err = resolveLaunch(home, "legacy-id", "claude", true, true, false, false)
	if err != nil || got.Project != "legacy-id" || got.Directory != home {
		t.Fatalf("legacy project behavior changed: %+v %v", got, err)
	}
}

func TestProjectAliasKeepsIdentityWithExplicitDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte("projects:\n  crew:\n    path: ~/crew\n    id: crew-production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "crew"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dir   string
		given bool
	}{{".", false}, {home, true}} {
		got, err := resolveLaunch(tc.dir, "crew", "claude", tc.given, true, false, false)
		if err != nil || got.Project != "crew-production" {
			t.Fatalf("alias with directory=%v: %+v, %v", tc.given, got, err)
		}
	}
}

func TestRemoteNormalizationPreservesPortAndPathCase(t *testing.T) {
	if normalizedRemote("ssh://git@example.com:2222/Org/Repo.git") != "example.com:2222/Org/Repo" {
		t.Fatal("remote lost port or repository case")
	}
	if normalizedRemote("git@EXAMPLE.COM:Org/Repo.git") != "example.com/Org/Repo" {
		t.Fatal("scp remote normalization changed")
	}
}

func TestLaunchConfigPrecedenceAndOptionalRepoFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	repo := filepath.Join(home, "src", "project")
	writeTestGitRoot(t, repo)
	configDir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	user := "defaults:\n  project:\n    id: global\n  agent:\n    provider: codex\n  secrets:\n    aws:\n      names: [marka/local]\n      region: us-east-1\n      profile: marka\ndirectories:\n  " + repo + ":\n    project:\n      id: directory\n    agent:\n      provider: opencode\n    secrets:\n      aws:\n        names: [marka/local]\n        region: us-east-1\n        profile: marka\n"
	if err := os.WriteFile(filepath.Join(configDir, "projects.yaml"), []byte(user), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := resolveLaunch(repo, "local", "claude", true, false, false, false)
	if err != nil || got.Project != "directory" || got.Provider != "opencode" {
		t.Fatalf("user-only config: %+v %v", got, err)
	}
	userConfig, err := loadUserLaunchConfig()
	if err != nil || userConfig.Defaults.Secrets == nil || userConfig.Directories[repo].Secrets == nil {
		t.Fatalf("user secrets config failed to load: %+v, %v", userConfig, err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".bridgectl.yaml"), []byte("version: 1\nproject:\n  id: repo\nagent:\n  provider: gemini\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = resolveLaunch(repo, "local", "claude", true, false, false, false)
	if err != nil || got.Project != "repo" || got.Provider != "gemini" {
		t.Fatalf("repo override: %+v %v", got, err)
	}
	got, err = resolveLaunch(repo, "local", "claude", true, true, true, false)
	if err != nil || got.Project != "local" || got.Provider != "claude" {
		t.Fatalf("explicit default-valued flags: %+v %v", got, err)
	}
	got, err = resolveLaunch(repo, "local", "codex", true, false, false, true)
	if err != nil || got.Provider != "codex" {
		t.Fatalf("provider shortcut: %+v %v", got, err)
	}
}
