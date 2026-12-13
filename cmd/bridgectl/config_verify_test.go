package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeUserLaunchConfig(t *testing.T, body string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	dir := filepath.Join(home, ".config", "bridgectl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "projects.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

// Regression: the strict loader used *yaml.Node for secrets, which yaml.v3
// treats as a plain struct under KnownFields and rejects every secrets.aws key.
func TestUserLaunchConfigAcceptsAWSSecrets(t *testing.T) {
	writeUserLaunchConfig(t, `defaults:
  secrets:
    aws:
      names: [team/default]
      region: us-east-1
      profile: work
directories:
  /tmp/work:
    agent:
      provider: claude
    secrets:
      aws:
        names: [team/work]
        region: us-east-1
        profile: work
projects:
  alpha:
    path: /tmp/alpha
    secrets:
      aws:
        names: [team/alpha]
`)
	cfg, err := loadUserLaunchConfig()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := cfg.Directories["/tmp/work"].Secrets.AWS.Names; len(got) != 1 || got[0] != "team/work" {
		t.Fatalf("directory secrets = %v", got)
	}
	if cfg.Defaults.Secrets.AWS.Profile != "work" || cfg.Projects["alpha"].Secrets.AWS.Names[0] != "team/alpha" {
		t.Fatalf("secrets not decoded: %+v", cfg)
	}
}

func TestUserLaunchConfigAcceptsEmptyFile(t *testing.T) {
	writeUserLaunchConfig(t, "# nothing yet\n")
	if _, err := loadUserLaunchConfig(); err != nil {
		t.Fatalf("empty projects.yaml must load: %v", err)
	}
}

func TestUserLaunchConfigRejectsUnknownSecretKeys(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  secrets:\n    aws:\n      name: [typo]\n")
	if _, err := loadUserLaunchConfig(); err == nil || !strings.Contains(err.Error(), "name") {
		t.Fatalf("err = %v, want unknown field error", err)
	}
}

func timeoutPolicy(fn func(serverEnvironment, string) (time.Duration, string, error)) func(serverEnvironment, string) (serverSetupPolicy, error) {
	return func(server serverEnvironment, path string) (serverSetupPolicy, error) {
		d, src, err := fn(server, path)
		return serverSetupPolicy{MaxTimeout: d, Source: src}, err
	}
}

func fakeVerifyEnv(t *testing.T) *verifyEnv {
	t.Helper()
	return &verifyEnv{
		serverEnv: func() serverEnvironment {
			// The service shares the test's HOME and XDG_CONFIG_HOME, so it
			// reads the same projects.yaml.
			return serverEnvironment{Env: []string{"PATH=/fake/bin", "HOME=" + os.Getenv("HOME"), "XDG_CONFIG_HOME=" + os.Getenv("XDG_CONFIG_HOME")}, Source: "test", Found: true, Live: true}
		},
		serverSetup: func(serverEnvironment, string) (serverSetupPolicy, error) {
			return serverSetupPolicy{MaxTimeout: 15 * time.Minute, Source: "test"}, nil
		},
		resolveWrapper: func(wrapper, env []string, workDir string) ([]string, error) {
			return append([]string{"/fake/bin/" + wrapper[0]}, wrapper[1:]...), nil
		},
		fetchSecrets: func(context.Context, []string, []string, string, map[string]string) error { return nil },
	}
}

func TestVerifyLaunchConfigReportsValidationProblems(t *testing.T) {
	writeUserLaunchConfig(t, `defaults:
  shell: zsh
  timeout: soon
  env:
    "1BAD": x
  secrets:
    aws:
      names: []
directories:
  relative/path: {}
projects:
  alpha:
    path: relative
`)
	var out bytes.Buffer
	err := runConfigVerify(&out, verifyOptions{UserFile: "", Dir: t.TempDir(), Full: false}, fakeVerifyEnv(t))
	if err == nil {
		t.Fatal("expected failure")
	}
	text := out.String()
	for _, want := range []string{
		`shell "zsh"`, "timeout", `env key "1BAD"`, "secrets.aws.names",
		`directory key "relative/path"`, `project "alpha" path`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("output missing %q:\n%s", want, text)
		}
	}
}

func TestVerifyLaunchConfigParseErrorFails(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  bogus: 1\n")
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{UserFile: "", Dir: t.TempDir(), Full: false}, fakeVerifyEnv(t)); err == nil {
		t.Fatal("expected failure")
	}
	if !strings.Contains(out.String(), "bogus") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestVerifyLaunchConfigMissingFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir()}, fakeVerifyEnv(t)); err != nil {
		t.Fatalf("missing default user file is optional: %v\n%s", err, out.String())
	}
	out.Reset()
	explicit := filepath.Join(home, "nope.yaml")
	if err := runConfigVerify(&out, verifyOptions{UserFile: explicit, Dir: t.TempDir()}, fakeVerifyEnv(t)); err == nil {
		t.Fatal("expected failure for missing explicit file")
	}
}

func TestVerifyLaunchConfigBasicDoesNotTouchEnvironment(t *testing.T) {
	writeUserLaunchConfig(t, "directories:\n  /does/not/exist:\n    secrets:\n      aws:\n        names: [a]\n")
	env := fakeVerifyEnv(t)
	env.fetchSecrets = func(context.Context, []string, []string, string, map[string]string) error {
		t.Fatal("basic verify must not fetch secrets")
		return nil
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{UserFile: "", Dir: t.TempDir(), Full: false}, env); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
}

func TestVerifyLaunchConfigFullChecksDirsBinaryAndSecrets(t *testing.T) {
	home := writeUserLaunchConfig(t, "")
	present := filepath.Join(home, "present")
	if err := os.MkdirAll(present, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := `defaults:
  secrets:
    aws:
      names: [shared]
      region: us-east-1
      profile: p
directories:
  ` + present + `:
    secrets:
      aws:
        names: [good]
        region: us-east-1
        profile: p
  ` + filepath.Join(home, "missing") + `:
    secrets:
      aws:
        names: [bad]
        region: us-east-1
        profile: p
projects:
  same:
    path: ` + present + `
    secrets:
      aws:
        names: [shared]
        region: us-east-1
        profile: p
`
	path := filepath.Join(home, "custom.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	env := fakeVerifyEnv(t)
	var fetched []string
	workDirs := map[string]string{}
	env.fetchSecrets = func(_ context.Context, wrapper, serverEnv []string, workDir string, _ map[string]string) error {
		if serverEnv[0] != "PATH=/fake/bin" || wrapper[0] != "/fake/bin/env-secrets" {
			t.Errorf("wrapper %v run with env %q", wrapper, serverEnv)
		}
		workDirs[wrapper[3]] = workDir
		joined := strings.Join(wrapper, " ")
		fetched = append(fetched, joined)
		if strings.Contains(joined, "--secret bad") {
			return errors.New("exit status 1")
		}
		return nil
	}
	var out bytes.Buffer
	err := runConfigVerify(&out, verifyOptions{UserFile: path, Dir: t.TempDir(), Full: true}, env)
	if err == nil {
		t.Fatalf("expected failure:\n%s", out.String())
	}
	text := out.String()
	if !strings.Contains(text, filepath.Join(home, "missing")) || !strings.Contains(text, "does not exist") {
		t.Errorf("missing directory not reported:\n%s", text)
	}
	if !strings.Contains(text, "/fake/bin/env-secrets") {
		t.Errorf("env-secrets location not reported:\n%s", text)
	}
	// Each existing launch location is probed with its effective settings:
	// the requested directory gets defaults; present is both a directory
	// entry and project "same", and the directory entry wins, as in a launch.
	// The missing directory cannot be launched in and is reported as missing.
	if workDirs["good"] != canonicalLaunchPath(present) {
		t.Errorf("good source workDir = %q, want %q", workDirs["good"], present)
	}
	if len(fetched) != 2 || !strings.Contains(fetched[0], "--secret shared") {
		t.Errorf("fetched %v, want shared (requested directory) then good", fetched)
	}
	for _, f := range fetched {
		if !strings.Contains(f, "--no-shell --") {
			t.Errorf("wrapper %q must not start a shell", f)
		}
	}
}

func TestVerifyLaunchConfigFullMissingEnvSecrets(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  secrets:\n    aws:\n      names: [a]\n")
	env := fakeVerifyEnv(t)
	env.resolveWrapper = func([]string, []string, string) ([]string, error) {
		return nil, errors.New("env-secrets is not a trusted executable on the host PATH: not found")
	}
	env.fetchSecrets = func(context.Context, []string, []string, string, map[string]string) error {
		t.Fatal("must not fetch without env-secrets")
		return nil
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{UserFile: "", Dir: t.TempDir(), Full: true}, env); err == nil {
		t.Fatal("expected failure")
	}
	if !strings.Contains(out.String(), "env-secrets") || !strings.Contains(out.String(), "not found") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestLaunchAgentEnvFromPlist(t *testing.T) {
	spec, err := newLaunchAgentSpec("/opt/bin/bridgectl", "/Users/me", "/a&b:/usr/bin")
	if err != nil {
		t.Fatal(err)
	}
	data, err := renderLaunchAgentPlist(spec)
	if err != nil {
		t.Fatal(err)
	}
	env, args, workDir := launchAgentEnvFromPlist(data)
	if workDir != "/Users/me" {
		t.Fatalf("WorkingDirectory = %q", workDir)
	}
	if got := strings.Join(env, "\n"); got != "PATH=/opt/bin:/a&b:/usr/bin\nHOME=/Users/me" {
		t.Fatalf("env = %q", got)
	}
	if got := strings.Join(args, " "); got != "server start --direct" {
		t.Fatalf("args = %q", got)
	}
	if env, _, _ := launchAgentEnvFromPlist([]byte("<plist/>")); len(env) != 0 {
		t.Fatalf("env from empty plist = %q", env)
	}
}

func TestConfigVerifyCommandWiring(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  agent:\n    provider: claude\n")
	cmd := newConfigCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"verify", t.TempDir()})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "valid") {
		t.Fatalf("output = %s", out.String())
	}
}

func writeRepoConfig(t *testing.T, body string) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".bridgectl.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(repo, "pkg", "inner")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	return sub
}

func TestVerifyRepoConfigFoundFromSubdirectory(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  agent:\n    provider: claude\n")
	dir := writeRepoConfig(t, "version: 1\nproject:\n  id: crew\nagent:\n  provider: codex\nsecrets:\n  aws:\n    names: [repo/secret]\n")
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: dir}, fakeVerifyEnv(t)); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), ".bridgectl.yaml") {
		t.Fatalf("repository file not reported:\n%s", out.String())
	}
}

func TestVerifyRepoConfigProblems(t *testing.T) {
	writeUserLaunchConfig(t, "")
	for name, body := range map[string]string{
		"unknown key":   "version: 1\nsetpu: []\n",
		"version":       "version: 2\n",
		"missing names": "version: 1\nsecrets:\n  aws:\n    region: us-east-1\n",
		"bad shell":     "version: 1\nshell: fish\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := writeRepoConfig(t, body)
			var out bytes.Buffer
			if err := runConfigVerify(&out, verifyOptions{Dir: dir}, fakeVerifyEnv(t)); err == nil {
				t.Fatalf("expected failure:\n%s", out.String())
			}
		})
	}
}

func TestVerifyNoRepoConfigIsNotAProblem(t *testing.T) {
	writeUserLaunchConfig(t, "")
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir()}, fakeVerifyEnv(t)); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "no .bridgectl.yaml") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestVerifyMissingUserFileWithRepoFileIsValid(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	dir := writeRepoConfig(t, "version: 1\n")
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: dir}, fakeVerifyEnv(t)); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
}

func TestVerifyFullChecksRepoSecrets(t *testing.T) {
	writeUserLaunchConfig(t, "")
	dir := writeRepoConfig(t, "version: 1\nsecrets:\n  aws:\n    names: [repo/secret]\n    profile: p\n")
	env := fakeVerifyEnv(t)
	var fetched []string
	env.fetchSecrets = func(_ context.Context, wrapper, _ []string, _ string, _ map[string]string) error {
		fetched = append(fetched, strings.Join(wrapper, " "))
		return errors.New("exit status 1")
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: dir, Full: true}, env); err == nil {
		t.Fatalf("expected failure:\n%s", out.String())
	}
	if len(fetched) != 1 || !strings.Contains(fetched[0], "--secret repo/secret") {
		t.Fatalf("fetched = %v", fetched)
	}
	if !strings.Contains(out.String(), ".bridgectl.yaml") {
		t.Fatalf("source user not reported:\n%s", out.String())
	}
}

func TestVerifyAllowsPathlessProjectAlias(t *testing.T) {
	writeUserLaunchConfig(t, "projects:\n  crew:\n    id: crew\n    provider: claude\n")
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir()}, fakeVerifyEnv(t)); err != nil {
		t.Fatalf("pathless alias must verify: %v\n%s", err, out.String())
	}
}

func TestVerifyTimeoutUsesServerMaximum(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  timeout: 20m\ndirectories:\n  /tmp:\n    timeout: 5m\n")
	var out bytes.Buffer
	// No upper bound without --full: the limit belongs to the server.
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir()}, fakeVerifyEnv(t)); err != nil {
		t.Fatalf("basic verify: %v\n%s", err, out.String())
	}
	env := fakeVerifyEnv(t)
	env.serverSetup = timeoutPolicy(func(serverEnvironment, string) (time.Duration, string, error) {
		return 30 * time.Minute, "bridge.yaml", nil
	})
	out.Reset()
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir(), Full: true}, env); err != nil {
		t.Fatalf("20m within a 30m server limit: %v\n%s", err, out.String())
	}
	env.serverSetup = timeoutPolicy(func(serverEnvironment, string) (time.Duration, string, error) {
		return 10 * time.Minute, "bridge.yaml", nil
	})
	out.Reset()
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir(), Full: true}, env); err == nil {
		t.Fatalf("20m must exceed a 10m server limit:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "defaults: timeout 20m0s exceeds") || strings.Contains(out.String(), "5m0s exceeds") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestVerifyWithoutServerServiceSaysCredentialsUnverified(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  secrets:\n    aws:\n      names: [a]\n")
	env := fakeVerifyEnv(t)
	env.serverEnv = func() serverEnvironment {
		return serverEnvironment{Env: []string{"PATH=/fake/bin"}, Source: "current shell"}
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir(), Full: true}, env); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Server credentials are not verified") {
		t.Fatalf("output = %s", out.String())
	}
}

// The real resolver must refuse an env-secrets that lives in the repository,
// even when the server PATH points into it, and never run it.
func TestVerifyRefusesRepositoryEnvSecrets(t *testing.T) {
	writeUserLaunchConfig(t, "")
	dir := writeRepoConfig(t, "version: 1\nsecrets:\n  aws:\n    names: [repo/secret]\n")
	repoBin := filepath.Join(filepath.Dir(filepath.Dir(dir)), "bin")
	if err := os.MkdirAll(repoBin, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	if err := os.WriteFile(filepath.Join(repoBin, "env-secrets"), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := fakeVerifyEnv(t)
	env.serverEnv = func() serverEnvironment {
		return serverEnvironment{Env: []string{"PATH=" + repoBin}, Source: "test", Found: true}
	}
	env.resolveWrapper = defaultVerifyEnv().resolveWrapper
	env.fetchSecrets = fetchSecretSource
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: dir, Full: true}, env); err == nil {
		t.Fatalf("repository env-secrets must be refused:\n%s", out.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("repository env-secrets was executed")
	}
}

func systemdFake(units map[string]string) func(args ...string) ([]byte, error) {
	return func(args ...string) ([]byte, error) {
		if len(args) > 2 && args[1] == "show" {
			if out, ok := units[args[2]]; ok {
				return []byte(out), nil
			}
			return []byte("LoadState=not-found\n"), nil
		}
		return nil, errors.New("unexpected " + strings.Join(args, " "))
	}
}

func TestSystemdServiceEnvironmentReadsRunningProcess(t *testing.T) {
	procs := map[string]string{
		"/proc/42/environ": "PATH=/svc/bin\x00AWS_PROFILE=work\x00HOME=/home/me\x00",
		"/proc/42/cmdline": "/usr/bin/bridgectl\x00server\x00start\x00--config\x00/etc/bridge.yaml\x00",
	}
	link := func(path string) (string, error) {
		if path == "/proc/42/cwd" {
			return "/srv/bridge", nil
		}
		return "", os.ErrNotExist
	}
	read := func(path string) ([]byte, error) {
		if v, ok := procs[path]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
	// bridge.service is loaded but inactive; the running bridgectl.service wins.
	got := systemdServiceEnvironment(systemdFake(map[string]string{
		"bridge.service":    "LoadState=loaded\nActiveState=inactive\nMainPID=0\n",
		"bridgectl.service": "LoadState=loaded\nActiveState=active\nMainPID=42\n",
	}), read, link)
	if !got.Found || !strings.Contains(got.Source, "bridgectl.service") {
		t.Fatalf("selected %+v", got)
	}
	if strings.Join(got.Env, ",") != "PATH=/svc/bin,AWS_PROFILE=work,HOME=/home/me" {
		t.Fatalf("env = %q", got.Env)
	}
	if serverConfigArg(got.Args) != "/etc/bridge.yaml" || got.Dir != "/srv/bridge" {
		t.Fatalf("args = %q, dir = %q", got.Args, got.Dir)
	}
}

func TestSystemdServiceEnvironmentReadsAliasedUnit(t *testing.T) {
	const fragment = "/usr/lib/systemd/user/bridgectl.service"
	unit := "LoadState=loaded\nActiveState=active\nMainPID=42\nFragmentPath=" + fragment + "\n"
	read := func(path string) ([]byte, error) {
		if path == "/proc/42/environ" {
			return []byte("CLAUDE_CODE_OAUTH_TOKEN=loaded\x00PATH=/svc/bin\x00"), nil
		}
		return nil, os.ErrNotExist
	}
	got := systemdServiceEnvironment(systemdFake(map[string]string{
		"bridge.service":    unit,
		"bridgectl.service": unit,
	}), read, func(string) (string, error) { return "", os.ErrNotExist })
	if !got.Found || !got.Live || !strings.Contains(got.Source, "bridgectl.service") {
		t.Fatalf("aliased service environment unavailable: %+v", got)
	}
	if strings.Join(got.Env, ",") != "CLAUDE_CODE_OAUTH_TOKEN=loaded,PATH=/svc/bin" {
		t.Fatalf("environment = %q", got.Env)
	}
}

func TestSystemdServiceEnvironmentUnavailable(t *testing.T) {
	read := func(string) ([]byte, error) { return nil, os.ErrPermission }
	for name, units := range map[string]map[string]string{
		"none":       {},
		"stopped":    {"bridge.service": "LoadState=loaded\nActiveState=inactive\nMainPID=0\n"},
		"ambiguous":  {"bridge.service": "LoadState=loaded\nActiveState=active\nMainPID=1\n", "bridgectl.service": "LoadState=loaded\nActiveState=active\nMainPID=2\n"},
		"unreadable": {"bridge.service": "LoadState=loaded\nActiveState=active\nMainPID=7\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := systemdServiceEnvironment(systemdFake(units), read, os.Readlink); got.Found {
				t.Fatalf("must be unavailable: %+v", got)
			}
		})
	}
}

func TestServerConfigArg(t *testing.T) {
	for args, want := range map[string]string{
		"server start --direct":                  "",
		"server start --config /a.yaml":          "/a.yaml",
		"server start --config=/b.yaml --direct": "/b.yaml",
		"server start --config":                  "",
	} {
		if got := serverConfigArg(strings.Fields(args)); got != want {
			t.Errorf("%q: got %q, want %q", args, got, want)
		}
	}
}

func writeServerConfig(t *testing.T, path, maxTimeout string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("repo_setup:\n  max_timeout: "+maxTimeout+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestServerMaxSetupTimeoutResolution(t *testing.T) {
	callerHome := t.TempDir()
	t.Setenv("HOME", callerHome)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("BRIDGECTL_STATE_DIR", "")
	// The caller's own config must not be consulted for the service.
	writeServerConfig(t, filepath.Join(callerHome, ".config", "bridgectl", "bridge.yaml"), "1m")

	serviceHome := t.TempDir()
	writeServerConfig(t, filepath.Join(serviceHome, ".config", "bridgectl", "bridge.yaml"), "40m")
	server := serverEnvironment{Env: []string{"HOME=" + serviceHome}}
	if d, src, err := serverMaxSetupTimeout(server, ""); err != nil || d != 40*time.Minute || !strings.HasPrefix(src, serviceHome) {
		t.Fatalf("discovery with service env = %v, %q, %v", d, src, err)
	}

	// A relative --config resolves against the service's working directory.
	writeServerConfig(t, filepath.Join(serviceHome, "conf", "b.yaml"), "3m")
	server.Args, server.Dir = []string{"server", "start", "--config", "conf/b.yaml"}, serviceHome
	if d, _, err := serverMaxSetupTimeout(server, ""); err != nil || d != 3*time.Minute {
		t.Fatalf("service --config = %v, %v", d, err)
	}

	// An explicit override wins; one that cannot load is an error.
	override := filepath.Join(t.TempDir(), "o.yaml")
	writeServerConfig(t, override, "7m")
	if d, _, err := serverMaxSetupTimeout(server, override); err != nil || d != 7*time.Minute {
		t.Fatalf("override = %v, %v", d, err)
	}
	if _, _, err := serverMaxSetupTimeout(server, filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("missing --server-config must be an error")
	}
	broken := filepath.Join(t.TempDir(), "broken.yaml")
	if err := os.WriteFile(broken, []byte("repo_setup: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := serverMaxSetupTimeout(server, broken); err == nil {
		t.Fatal("invalid server config must be an error")
	}

	// No config anywhere: the built-in default, said so.
	if d, src, err := serverMaxSetupTimeout(serverEnvironment{Env: []string{"HOME=" + t.TempDir()}}, ""); err != nil || d != 15*time.Minute || !strings.Contains(src, "default") {
		t.Fatalf("default = %v, %q, %v", d, src, err)
	}
}

func TestServerConfigCandidatesFor(t *testing.T) {
	got := serverConfigCandidatesFor([]string{"HOME=/h", "BRIDGECTL_STATE_DIR=/state", "XDG_CONFIG_HOME=/x"}, "linux")
	if strings.Join(got, ",") != "/state/bridge.yaml,/x/bridgectl/config.yaml" {
		t.Fatalf("linux = %v", got)
	}
	got = serverConfigCandidatesFor([]string{"HOME=/h"}, "darwin")
	if strings.Join(got, ",") != "/h/.config/bridgectl/bridge.yaml,/h/Library/Application Support/bridgectl/config.yaml" {
		t.Fatalf("darwin = %v", got)
	}
	got = serverConfigCandidatesFor([]string{"HOME=/h"}, "linux")
	if strings.Join(got, ",") != "/h/.config/bridgectl/bridge.yaml,/h/.config/bridgectl/config.yaml" {
		t.Fatalf("linux default = %v", got)
	}
}

func TestVerifyServerConfigFailureIsReported(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  timeout: 1m\n")
	env := fakeVerifyEnv(t)
	env.serverSetup = timeoutPolicy(func(_ serverEnvironment, path string) (time.Duration, string, error) {
		if path != "/override.yaml" {
			t.Errorf("override not passed: %q", path)
		}
		return 0, path, errors.New("read config: no such file")
	})
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir(), Full: true, ServerConfig: "/override.yaml"}, env); err == nil {
		t.Fatalf("unloadable server config must fail:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "server config") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestVerifyRepoConfigAcceptsUpdateSection(t *testing.T) {
	writeUserLaunchConfig(t, "")
	dir := writeRepoConfig(t, "version: 1\nsetup:\n  - echo \"repository ready\"\nupdate:\n  login: true\n  doctor: true\n  bridge: https://bridge.orchael.com\n")
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: dir}, fakeVerifyEnv(t)); err != nil {
		t.Fatalf("documented update example must verify: %v\n%s", err, out.String())
	}
	for _, body := range []string{"version: 1\nupdate:\n  logn: true\n", "version: 1\nupdate:\n  bridge: not a url\n"} {
		dir := writeRepoConfig(t, body)
		out.Reset()
		if err := runConfigVerify(&out, verifyOptions{Dir: dir}, fakeVerifyEnv(t)); err == nil {
			t.Fatalf("%q must fail:\n%s", body, out.String())
		}
	}
}

// A source shared by two repositories is trust-checked in each; one
// repository's local wrapper must not be hidden by the other's success.
func TestVerifySharedSourceTrustCheckedPerDirectory(t *testing.T) {
	home := writeUserLaunchConfig(t, "")
	good, bad := filepath.Join(home, "good"), filepath.Join(home, "bad")
	for _, d := range []string{good, bad} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := "directories:\n  " + good + ":\n    secrets: {aws: {names: [shared]}}\n  " + bad + ":\n    secrets: {aws: {names: [shared]}}\n"
	path := filepath.Join(home, "p.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	env := fakeVerifyEnv(t)
	var checked []string
	env.resolveWrapper = func(wrapper, _ []string, workDir string) ([]string, error) {
		checked = append(checked, workDir)
		if workDir == canonicalLaunchPath(bad) {
			return nil, errors.New("env-secrets is not a trusted executable on the host PATH")
		}
		return append([]string{"/fake/bin/env-secrets"}, wrapper[1:]...), nil
	}
	fetches := 0
	env.fetchSecrets = func(context.Context, []string, []string, string, map[string]string) error { fetches++; return nil }
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{UserFile: path, Dir: t.TempDir(), Full: true}, env); err == nil {
		t.Fatalf("bad directory must fail:\n%s", out.String())
	}
	if len(checked) != 2 || fetches != 1 {
		t.Fatalf("checked %v, fetched %d times (only the trusted directory fetches)", checked, fetches)
	}
	if !strings.Contains(out.String(), bad) {
		t.Fatalf("failing directory not named:\n%s", out.String())
	}
}

// The same wrapper is probed in each directory, because the daemon filters
// PATH per repository and retrieval can differ.
func TestVerifySharedSourceFetchedPerDirectory(t *testing.T) {
	home := writeUserLaunchConfig(t, "")
	one, two := filepath.Join(home, "one"), filepath.Join(home, "two")
	for _, d := range []string{one, two} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := "directories:\n  " + one + ":\n    secrets: {aws: {names: [shared]}}\n  " + two + ":\n    secrets: {aws: {names: [shared]}}\n"
	path := filepath.Join(home, "p.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	env := fakeVerifyEnv(t)
	env.fetchSecrets = func(_ context.Context, _, _ []string, workDir string, _ map[string]string) error {
		if workDir == canonicalLaunchPath(two) {
			return errors.New("env-secrets exited with exit status 127")
		}
		return nil
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{UserFile: path, Dir: t.TempDir(), Full: true}, env); err == nil {
		t.Fatalf("second directory's failure must be reported:\n%s", out.String())
	}
	if !strings.Contains(out.String(), two) || !strings.Contains(out.String(), "retrieved") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestVerifyRejectsTrailingYAMLDocuments(t *testing.T) {
	writeUserLaunchConfig(t, "defaults: {}\n---\ndefaults:\n  bogus: 1\n")
	if _, err := loadUserLaunchConfig(); err == nil {
		t.Fatal("trailing document must be rejected by the launch loader")
	}
	dir := writeRepoConfig(t, "version: 1\n---\nsetpu: []\n")
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: dir}, fakeVerifyEnv(t)); err == nil {
		t.Fatalf("trailing repository document must fail:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "multiple YAML documents") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestFetchSecretSourceUsesServerPathAndExitStatus(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "path.txt")
	script := filepath.Join(dir, "env-secrets")
	// Keep this POSIX: dash (Linux /bin/sh) aborts on a bare shift past $#.
	// SSL_CERT_FILE stands in for non-AWS settings a credential helper needs.
	body := "#!/bin/sh\nprintf '%s' \"$PATH\" > " + marker + "\n[ -n \"$SSL_CERT_FILE\" ] || exit 4\ncase \" $* \" in *\" --secret bad \"*) exit 3 ;; esac\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	serverBin, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	serverEnv := []string{"PATH=" + serverBin + ":/missing/bin:/bin", "HOME=" + dir, "SSL_CERT_FILE=/etc/ssl/cert.pem"}
	work := t.TempDir()
	// Keep the test's trust boundary independent of unrelated .git markers in
	// the temporary-directory parent, which can appear in concurrent suites.
	if err := os.Mkdir(filepath.Join(work, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	ok := []string{script, "aws", "--secret", "good", "--no-shell", "--"}
	if err := fetchSecretSource(context.Background(), ok, serverEnv, work, nil); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	// The daemon's PATH filtering applies: missing entries are dropped.
	sysBin, err := filepath.EvalSymlinks("/bin")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(marker); string(got) != serverBin+":"+sysBin {
		t.Fatalf("env-secrets ran with PATH %q", got)
	}
	bad := []string{script, "aws", "--secret", "bad", "--no-shell", "--"}
	if err := fetchSecretSource(context.Background(), bad, serverEnv, work, nil); err == nil {
		t.Fatal("expected failure for nonzero exit")
	}
}

// Entries without their own secrets inherit defaults; each launch location is
// probed in its own directory, since wrapper trust and PATH depend on it.
func TestVerifyInheritedSecretsProbedPerLaunchDirectory(t *testing.T) {
	home := writeUserLaunchConfig(t, "")
	a, b := filepath.Join(home, "a"), filepath.Join(home, "b")
	for _, d := range []string{a, b} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := "defaults:\n  secrets: {aws: {names: [base]}}\ndirectories:\n  " + a + ":\n    agent: {provider: claude}\nprojects:\n  bee:\n    path: " + b + "\n"
	path := filepath.Join(home, "p.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	env := fakeVerifyEnv(t)
	var dirs []string
	env.fetchSecrets = func(_ context.Context, wrapper, _ []string, workDir string, _ map[string]string) error {
		if !strings.Contains(strings.Join(wrapper, " "), "--secret base") {
			t.Errorf("wrapper %v", wrapper)
		}
		dirs = append(dirs, workDir)
		return nil
	}
	requested := t.TempDir()
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{UserFile: path, Dir: requested, Full: true}, env); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
	want := []string{canonicalLaunchPath(requested), canonicalLaunchPath(a), canonicalLaunchPath(b)}
	if strings.Join(dirs, "|") != strings.Join(want, "|") {
		t.Fatalf("probed %v, want %v", dirs, want)
	}
}

// A project matched by remote applies to any clone; the requested clone is
// probed with that project's settings.
func TestVerifyRemoteMatchedProjectProbedInRequestedDirectory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	home := writeUserLaunchConfig(t, "")
	clone := filepath.Join(home, "clone")
	if err := os.MkdirAll(clone, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/acme/widget.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = clone
		// Hooks export GIT_DIR and friends; never touch the enclosing repo.
		cmd.Env = isolatedGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	elsewhere := filepath.Join(home, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := "projects:\n  widget:\n    path: " + elsewhere + "\n    remote: git@github.com:acme/widget.git\n    secrets: {aws: {names: [widget/secret]}}\n"
	path := filepath.Join(home, "p.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	env := fakeVerifyEnv(t)
	probed := map[string]string{}
	env.fetchSecrets = func(_ context.Context, wrapper, _ []string, workDir string, _ map[string]string) error {
		probed[workDir] = strings.Join(wrapper, " ")
		return nil
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{UserFile: path, Dir: clone, Full: true}, env); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
	for _, dir := range []string{clone, elsewhere} {
		if !strings.Contains(probed[canonicalLaunchPath(dir)], "--secret widget/secret") {
			t.Fatalf("%s not probed with the project's secrets: %v", dir, probed)
		}
	}
}

// Configured env reaches the probe; setup output is reported as unverified.
func TestVerifyProbeCarriesConfiguredEnv(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  env: {SSL_CERT_FILE: /etc/custom.pem}\n  secrets: {aws: {names: [s]}}\n")
	env := fakeVerifyEnv(t)
	var got map[string]string
	env.fetchSecrets = func(_ context.Context, _, _ []string, _ string, configured map[string]string) error {
		got = configured
		return nil
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir(), Full: true}, env); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
	if got["SSL_CERT_FILE"] != "/etc/custom.pem" {
		t.Fatalf("configured env = %v", got)
	}
	if !strings.Contains(out.String(), "not verified") {
		t.Fatalf("setup environment not reported as unverified:\n%s", out.String())
	}
}

func TestVerifyExplicitServerConfigLoadedWithoutTimeouts(t *testing.T) {
	writeUserLaunchConfig(t, "")
	env := fakeVerifyEnv(t)
	called := false
	env.serverSetup = timeoutPolicy(func(_ serverEnvironment, path string) (time.Duration, string, error) {
		called = true
		return 0, path, errors.New("read config: no such file")
	})
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir(), Full: true, ServerConfig: "/missing.yaml"}, env); err == nil || !called {
		t.Fatalf("explicit server config must be loaded and fail (called=%v):\n%s", called, out.String())
	}
}

func TestServerMaxSetupTimeoutExpandsWithServerEnvironment(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "")
	path := filepath.Join(t.TempDir(), "bridge.yaml")
	body := "server:\n  listen: \"127.0.0.1:9445\"\nruntime:\n  provider_root: \"$XDG_DATA_HOME/bridgectl\"\nrepo_setup:\n  max_timeout: 3m\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	server := serverEnvironment{Env: []string{"XDG_DATA_HOME=/srv/data"}}
	limit, _, err := serverMaxSetupTimeout(server, path)
	if err != nil || limit != 3*time.Minute {
		t.Fatalf("limit = %v, err = %v", limit, err)
	}
}

func TestFetchSecretSourceKillsDescendantsOnTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups are POSIX")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := filepath.Join(dir, "env-secrets")
	// The helper keeps stdout open and outlives a killed parent unless its
	// process group is killed.
	body := "#!/bin/sh\nsleep 60 &\necho $! > " + pidFile + "\nwait\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	err := fetchSecretSource(ctx, []string{script, "aws", "--no-shell", "--"}, []string{"PATH=/bin:/usr/bin", "HOME=" + dir}, dir, nil)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("returned after %s", elapsed)
	}
	data, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatal(readErr)
	}
	pid := strings.TrimSpace(string(data))
	deadline := time.Now().Add(3 * time.Second)
	for exec.Command("kill", "-0", pid).Run() == nil {
		if time.Now().After(deadline) {
			_ = exec.Command("kill", "-9", pid).Run()
			t.Fatalf("descendant %s survived the timeout", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestLaunchAgentEnvironmentPrefersLoadedJob(t *testing.T) {
	spec, err := newLaunchAgentSpec("/opt/bin/bridgectl", "/Users/me", "/usr/bin")
	if err != nil {
		t.Fatal(err)
	}
	plist, err := renderLaunchAgentPlist(spec)
	if err != nil {
		t.Fatal(err)
	}
	read := func(string) ([]byte, error) { return plist, nil }
	notLoaded := launchAgentEnvironment("/p.plist", read, func() ([]byte, error) { return nil, errors.New("exit status 113") })
	if !notLoaded.Found || notLoaded.Live || notLoaded.Env[0] != "PATH=/opt/bin:/usr/bin" {
		t.Fatalf("not loaded = %+v", notLoaded)
	}
	printed := "gui/501/com.orchael.bridgectl = {\n\tstate = running\n\n\tprogram = /opt/bin/bridgectl\n\targuments = {\n\t\t/opt/bin/bridgectl\n\t\tserver\n\t\tstart\n\t\t--config=/etc/b.yaml\n\t}\n\n\tworking directory = /Users/me\n\n\tinherited environment = {\n\t\tSSH_AUTH_SOCK => /x\n\t}\n\n\tenvironment = {\n\t\tPATH => /old/bin:/usr/bin\n\t\tHOME => /Users/me\n\t}\n}\n"
	loaded := launchAgentEnvironment("/p.plist", read, func() ([]byte, error) { return []byte(printed), nil })
	// Inherited variables survive; the job's own values take precedence.
	if !loaded.Live || strings.Join(loaded.Env, ",") != "SSH_AUTH_SOCK=/x,PATH=/old/bin:/usr/bin,HOME=/Users/me" {
		t.Fatalf("loaded env = %+v", loaded)
	}
	if serverConfigArg(loaded.Args) != "/etc/b.yaml" || loaded.Dir != "/Users/me" {
		t.Fatalf("loaded args = %v dir = %q", loaded.Args, loaded.Dir)
	}
	// A loaded job is used even when its plist is gone.
	gone := func(string) ([]byte, error) { return nil, os.ErrNotExist }
	if noPlist := launchAgentEnvironment("/p.plist", gone, func() ([]byte, error) { return []byte(printed), nil }); !noPlist.Live {
		t.Fatalf("loaded job without plist = %+v", noPlist)
	}
	missing := launchAgentEnvironment("/p.plist", gone, func() ([]byte, error) { return nil, errors.New("exit status 113") })
	if missing.Found {
		t.Fatalf("missing plist = %+v", missing)
	}
}

func TestVerifySkipsSecretsWhenServerDisablesRepoSetup(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  secrets: {aws: {names: [s]}}\n")
	env := fakeVerifyEnv(t)
	env.serverSetup = func(serverEnvironment, string) (serverSetupPolicy, error) {
		return serverSetupPolicy{MaxTimeout: time.Minute, Source: "bridge.yaml", Disabled: true}, nil
	}
	env.fetchSecrets = func(context.Context, []string, []string, string, map[string]string) error {
		t.Fatal("secrets probed although the server ignores them")
		return nil
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir(), Full: true}, env); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "repo_setup.enabled is false") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestVerifyResolvesSecretsFromServersUserFileAndRepoConfigPath(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  secrets: {aws: {names: [caller]}}\n")
	serviceConfig := t.TempDir()
	if err := os.MkdirAll(filepath.Join(serviceConfig, "bridgectl"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serviceConfig, "bridgectl", "projects.yaml"), []byte("defaults:\n  secrets: {aws: {names: [service]}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := writeRepoConfig(t, "version: 1\n")
	if err := os.WriteFile(filepath.Join(repo, "alt.yaml"), []byte("version: 1\nenv: {X: y}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := fakeVerifyEnv(t)
	env.serverEnv = func() serverEnvironment {
		return serverEnvironment{Env: []string{"PATH=/fake/bin", "HOME=" + os.Getenv("HOME"), "XDG_CONFIG_HOME=" + serviceConfig}, Source: "test", Found: true, Live: true}
	}
	env.serverSetup = func(serverEnvironment, string) (serverSetupPolicy, error) {
		return serverSetupPolicy{MaxTimeout: time.Minute, Source: "bridge.yaml", RepoConfigPath: "alt.yaml"}, nil
	}
	var wrapper string
	var configured map[string]string
	env.fetchSecrets = func(_ context.Context, w, _ []string, _ string, c map[string]string) error {
		wrapper, configured = strings.Join(w, " "), c
		return nil
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: repo, Full: true}, env); err != nil {
		t.Fatalf("verify: %v\n%s", err, out.String())
	}
	if !strings.Contains(wrapper, "--secret service") || configured["X"] != "y" {
		t.Fatalf("wrapper %q, env %v: want the server's projects.yaml and repo_setup.config_path", wrapper, configured)
	}
	if !strings.Contains(out.String(), "the server reads its user configuration from") {
		t.Fatalf("output = %s", out.String())
	}
}

func TestVerifyRejectsRelativeServiceXDGConfigHome(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  secrets: {aws: {names: [s]}}\n")
	env := fakeVerifyEnv(t)
	env.serverEnv = func() serverEnvironment {
		return serverEnvironment{Env: []string{"PATH=/fake/bin", "XDG_CONFIG_HOME=relative"}, Source: "test", Found: true, Live: true}
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir(), Full: true}, env); err == nil || !strings.Contains(out.String(), "not absolute") {
		t.Fatalf("relative service XDG_CONFIG_HOME must fail: %v\n%s", err, out.String())
	}
}

func TestVerifyStopsProbingWhenInterrupted(t *testing.T) {
	home := writeUserLaunchConfig(t, "")
	a := filepath.Join(home, "a")
	if err := os.MkdirAll(a, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "p.yaml")
	if err := os.WriteFile(path, []byte("defaults:\n  secrets: {aws: {names: [s]}}\ndirectories:\n  "+a+": {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	env := fakeVerifyEnv(t)
	probes := 0
	env.fetchSecrets = func(probeCtx context.Context, _, _ []string, _ string, _ map[string]string) error {
		probes++
		cancel() // the user presses Ctrl-C during the first probe
		if probeCtx.Err() == nil {
			t.Error("probe context not derived from the command context")
		}
		return errors.New("timed out")
	}
	var out bytes.Buffer
	if err := runConfigVerify(&out, verifyOptions{Ctx: ctx, UserFile: path, Dir: t.TempDir(), Full: true}, env); err == nil {
		t.Fatalf("interrupted verify must fail:\n%s", out.String())
	}
	if probes != 1 || !strings.Contains(out.String(), "interrupted") {
		t.Fatalf("probes = %d:\n%s", probes, out.String())
	}
}
