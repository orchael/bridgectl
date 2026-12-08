package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		daemonPath: func() (string, string) { return "/fake/bin", "test" },
		lookPath: func(name, path string) (string, error) {
			return "/fake/bin/" + name, nil
		},
		fetchSecrets: func(ctx context.Context, wrapper []string, path string) error { return nil },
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
	env.fetchSecrets = func(context.Context, []string, string) error {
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
	env.fetchSecrets = func(_ context.Context, wrapper []string, daemonPath string) error {
		if daemonPath != "/fake/bin" || wrapper[0] != "/fake/bin/env-secrets" {
			t.Errorf("wrapper %v run with PATH %q", wrapper, daemonPath)
		}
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
	// defaults and project "same" share a source; it is fetched once.
	if len(fetched) != 3 {
		t.Errorf("fetched %d sources, want 3: %v", len(fetched), fetched)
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
	env.lookPath = func(string, string) (string, error) { return "", errors.New("not found") }
	env.fetchSecrets = func(context.Context, []string, string) error {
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

func TestLaunchAgentPathFromPlist(t *testing.T) {
	spec, err := newLaunchAgentSpec("/opt/bin/bridgectl", "/Users/me", "/a&b:/usr/bin")
	if err != nil {
		t.Fatal(err)
	}
	data, err := renderLaunchAgentPlist(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := launchAgentPathFromPlist(data); got != "/opt/bin:/a&b:/usr/bin" {
		t.Fatalf("PATH = %q", got)
	}
	if got := launchAgentPathFromPlist([]byte("<plist/>")); got != "" {
		t.Fatalf("PATH from empty plist = %q", got)
	}
}

func TestConfigVerifyCommandWiring(t *testing.T) {
	writeUserLaunchConfig(t, "defaults:\n  agent:\n    provider: claude\n")
	cmd := newConfigCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"verify"})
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
	env.fetchSecrets = func(_ context.Context, wrapper []string, _ string) error {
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

func TestLookPathIn(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tool")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plain"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := lookPathIn("tool", "::"+dir); err != nil || got != bin {
		t.Fatalf("lookPathIn = %q, %v", got, err)
	}
	if _, err := lookPathIn("plain", dir); err == nil {
		t.Fatal("non-executable file must not match")
	}
}

func TestFetchSecretSourceUsesServerPathAndExitStatus(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "path.txt")
	script := filepath.Join(dir, "env-secrets")
	// Keep this POSIX: dash (Linux /bin/sh) aborts on a bare shift past $#.
	body := "#!/bin/sh\nprintf '%s' \"$PATH\" > " + marker + "\ncase \" $* \" in *\" --secret bad \"*) exit 3 ;; esac\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	ok := []string{script, "aws", "--secret", "good", "--no-shell", "--"}
	if err := fetchSecretSource(context.Background(), ok, "/server/bin:/usr/bin:/bin"); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got, _ := os.ReadFile(marker); string(got) != "/server/bin:/usr/bin:/bin" {
		t.Fatalf("env-secrets ran with PATH %q", got)
	}
	bad := []string{script, "aws", "--secret", "bad", "--no-shell", "--"}
	if err := fetchSecretSource(context.Background(), bad, "/usr/bin:/bin"); err == nil {
		t.Fatal("expected failure for nonzero exit")
	}
}
