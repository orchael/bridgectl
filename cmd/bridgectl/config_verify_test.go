package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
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

func fakeVerifyEnv(t *testing.T) *verifyEnv {
	t.Helper()
	return &verifyEnv{
		serverEnv: func() serverEnvironment {
			return serverEnvironment{Env: []string{"PATH=/fake/bin", "HOME=/fake/home"}, Source: "test", Found: true}
		},
		maxSetupTimeout: func(serverEnvironment, string) (time.Duration, string, error) {
			return 15 * time.Minute, "test", nil
		},
		resolveWrapper: func(wrapper, env []string, workDir string) ([]string, error) {
			return append([]string{"/fake/bin/" + wrapper[0]}, wrapper[1:]...), nil
		},
		fetchSecrets: func(context.Context, []string, []string, string) error { return nil },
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
	env.fetchSecrets = func(context.Context, []string, []string, string) error {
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
	env.fetchSecrets = func(_ context.Context, wrapper, serverEnv []string, workDir string) error {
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
	if !strings.Contains(text, "bad") || !strings.Contains(text, "could not be retrieved") {
		t.Errorf("secret failure not reported:\n%s", text)
	}
	// A directory-scoped source is resolved from that directory.
	if workDirs["good"] != canonicalLaunchPath(present) {
		t.Errorf("good source workDir = %q, want %q", workDirs["good"], present)
	}
	// defaults and project "same" share a source but run in different
	// directories, so each directory is probed: shared x2, good, bad.
	if len(fetched) != 4 {
		t.Errorf("fetched %d times, want 4: %v", len(fetched), fetched)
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
	env.fetchSecrets = func(context.Context, []string, []string, string) error {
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
	env.fetchSecrets = func(_ context.Context, wrapper, _ []string, _ string) error {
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
	env.maxSetupTimeout = func(serverEnvironment, string) (time.Duration, string, error) {
		return 30 * time.Minute, "bridge.yaml", nil
	}
	out.Reset()
	if err := runConfigVerify(&out, verifyOptions{Dir: t.TempDir(), Full: true}, env); err != nil {
		t.Fatalf("20m within a 30m server limit: %v\n%s", err, out.String())
	}
	env.maxSetupTimeout = func(serverEnvironment, string) (time.Duration, string, error) {
		return 10 * time.Minute, "bridge.yaml", nil
	}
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
	env.maxSetupTimeout = func(_ serverEnvironment, path string) (time.Duration, string, error) {
		if path != "/override.yaml" {
			t.Errorf("override not passed: %q", path)
		}
		return 0, path, errors.New("read config: no such file")
	}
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
	env.fetchSecrets = func(context.Context, []string, []string, string) error { fetches++; return nil }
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
	env.fetchSecrets = func(_ context.Context, _, _ []string, workDir string) error {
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
	ok := []string{script, "aws", "--secret", "good", "--no-shell", "--"}
	if err := fetchSecretSource(context.Background(), ok, serverEnv, work); err != nil {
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
	if err := fetchSecretSource(context.Background(), bad, serverEnv, work); err == nil {
		t.Fatal("expected failure for nonzero exit")
	}
}
