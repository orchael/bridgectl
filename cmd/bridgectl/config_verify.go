package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/config"
	"github.com/orchael/bridgectl/internal/localserver"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect launch configuration (projects.yaml, .bridgectl.yaml)",
	}
	cmd.AddCommand(newConfigVerifyCmd())
	return cmd
}

func newConfigVerifyCmd() *cobra.Command {
	var file string
	var full bool
	cmd := &cobra.Command{
		Use:   "verify [directory]",
		Short: "Check projects.yaml and the repository .bridgectl.yaml",
		Long: `Check the user launch configuration (projects.yaml) and the repository
.bridgectl.yaml that a launch in [directory] (default: the current directory)
would use: the nearest one from that directory up to its Git root. Both are
parsed strictly, so unknown or misspelled keys are reported, and their
settings are validated.

With --full, also check the environment the server will launch agents in:
configured directories and project paths exist, setup timeouts fit the
server's repo_setup.max_timeout, a trusted env-secrets is on the server's
PATH, and every configured AWS secret source, from either file, can be
retrieved with the server's environment. Secret values are never printed.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			return runConfigVerify(cmd.OutOrStdout(), verifyOptions{UserFile: file, Dir: dir, Full: full}, defaultVerifyEnv())
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "configuration file (default: projects.yaml in the bridgectl config directory)")
	cmd.Flags().BoolVar(&full, "full", false, "also check directories, timeouts, env-secrets, and secret retrieval")
	return cmd
}

// serverEnvironment is the environment the installed server service runs
// with. Found is false when no service was found and the caller's own
// environment stands in for it.
type serverEnvironment struct {
	Env    []string
	Source string
	Found  bool
}

// verifyEnv isolates the host interactions of --full so tests can run them
// without launchd, systemd, env-secrets, or AWS.
type verifyEnv struct {
	serverEnv func() serverEnvironment
	// maxSetupTimeout returns the server's repo_setup.max_timeout and where
	// it came from.
	maxSetupTimeout func() (time.Duration, string)
	// resolveWrapper selects a trusted executable for wrapper[0] the way the
	// daemon does for a session in workDir.
	resolveWrapper func(wrapper, env []string, workDir string) ([]string, error)
	// fetchSecrets runs the resolved wrapper (env-secrets ... --no-shell --)
	// around a harmless child and reports whether the secrets were retrieved.
	fetchSecrets func(ctx context.Context, wrapper, env []string, workDir string) error
}

func defaultVerifyEnv() *verifyEnv {
	return &verifyEnv{
		serverEnv:       installedServerEnvironment,
		maxSetupTimeout: serverMaxSetupTimeout,
		resolveWrapper:  bridge.ResolveSecretWrapper,
		fetchSecrets:    fetchSecretSource,
	}
}

type verifyReport struct {
	out      io.Writer
	problems int
}

func (r *verifyReport) ok(format string, args ...any) {
	_, _ = fmt.Fprintf(r.out, "  ✓ "+format+"\n", args...)
}

func (r *verifyReport) note(format string, args ...any) {
	_, _ = fmt.Fprintf(r.out, "  - "+format+"\n", args...)
}

func (r *verifyReport) fail(format string, args ...any) {
	r.problems++
	_, _ = fmt.Fprintf(r.out, "  ✗ "+format+"\n", args...)
}

type verifyOptions struct {
	// UserFile overrides the projects.yaml location; a missing file is then
	// an error rather than the optional default.
	UserFile string
	// Dir selects the repository file the same way a launch in Dir would.
	Dir  string
	Full bool
}

// verifyPlan accumulates what --full checks across both files.
type verifyPlan struct {
	dir      string
	paths    []verifyPath
	timeouts []verifyTimeout
	order    []string
	sources  map[string]*verifySource
}

type verifyPath struct{ label, path string }

type verifyTimeout struct {
	label string
	value time.Duration
}

type verifySource struct {
	labels []string
	aws    *launchAWSSecrets
	// workDir is where a launch using this source runs; the daemon refuses a
	// wrapper that resolves inside that repository.
	workDir string
}

// addSettings records what --full must check for one settings block. workDir
// is the directory a launch using these settings runs in.
func (p *verifyPlan) addSettings(label, workDir string, s launchSettings) {
	if d, err := time.ParseDuration(s.Timeout); err == nil && d > 0 {
		p.timeouts = append(p.timeouts, verifyTimeout{label, d})
	}
	if s.Secrets == nil || s.Secrets.AWS == nil || len(s.Secrets.AWS.Names) == 0 {
		return
	}
	key := strings.Join(secretWrapperArgs(s.Secrets.AWS), "\x00")
	if p.sources[key] == nil {
		p.sources[key] = &verifySource{aws: s.Secrets.AWS, workDir: workDir}
		p.order = append(p.order, key)
	}
	p.sources[key].labels = append(p.sources[key].labels, label)
}

func runConfigVerify(out io.Writer, opts verifyOptions, env *verifyEnv) error {
	r := &verifyReport{out: out}
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("directory %q: %w", abs, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%q is not a directory", abs)
	}
	plan := &verifyPlan{dir: canonicalLaunchPath(abs), sources: map[string]*verifySource{}}
	if err := verifyUserFile(r, plan, opts.UserFile); err != nil {
		return err
	}
	verifyRepoFile(r, plan, abs)
	if opts.Full {
		_, _ = fmt.Fprintln(out, "environment")
		verifyEnvironment(r, plan, env)
	}
	return verifyResult(r)
}

func verifyUserFile(r *verifyReport, plan *verifyPlan, file string) error {
	path := file
	if path == "" {
		var err error
		if path, err = userLaunchConfigPath(); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(r.out, "user configuration %s\n", path)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && file == "" {
		r.note("not present; launch uses built-in defaults")
		return nil
	}
	if err != nil {
		r.fail("read: %v", err)
		return nil
	}
	cfg, err := parseUserLaunchConfig(path, data)
	if err != nil {
		r.fail("%v", err)
		return nil
	}
	r.ok("YAML parses")

	before := r.problems
	validateLaunchSettings(r, "defaults", cfg.Defaults)
	plan.addSettings("defaults", plan.dir, cfg.Defaults)
	dirKeys := sortedKeys(cfg.Directories)
	seen := make(map[string]string, len(dirKeys))
	for _, key := range dirKeys {
		label := fmt.Sprintf("directories[%q]", key)
		workDir := plan.dir
		path, err := expandProjectPath(key)
		if err != nil || !filepath.IsAbs(path) {
			r.fail("directory key %q must be absolute or start with ~/", key)
		} else {
			canonical := canonicalLaunchPath(path)
			if previous, dup := seen[canonical]; dup {
				r.fail("directory keys %q and %q resolve to the same path", previous, key)
			}
			seen[canonical] = key
			workDir = canonical
			plan.paths = append(plan.paths, verifyPath{"directory " + path, path})
		}
		validateLaunchSettings(r, label, cfg.Directories[key])
		plan.addSettings(label, workDir, cfg.Directories[key])
	}
	projectNames := sortedKeys(cfg.Projects)
	for _, name := range projectNames {
		entry := cfg.Projects[name]
		label := fmt.Sprintf("projects[%q]", name)
		workDir := plan.dir
		// A project without a path is a valid alias used with an explicit
		// directory (bridgectl --project name DIR).
		if entry.Path != "" {
			path, err := expandProjectPath(entry.Path)
			if err != nil || !filepath.IsAbs(path) {
				r.fail("project %q path %q must be absolute or start with ~/", name, entry.Path)
			} else {
				workDir = canonicalLaunchPath(path)
				plan.paths = append(plan.paths, verifyPath{fmt.Sprintf("project %q path %s", name, path), path})
			}
		}
		validateLaunchSettings(r, label, entry.launchSettings)
		plan.addSettings(label, workDir, entry.launchSettings)
	}
	if r.problems == before {
		r.ok("settings valid (%d directories, %d projects)", len(dirKeys), len(projectNames))
	}
	return nil
}

func verifyRepoFile(r *verifyReport, plan *verifyPlan, abs string) {
	path, data, err := findLaunchConfigFile(plan.dir)
	if err != nil {
		_, _ = fmt.Fprintf(r.out, "repository configuration for %s\n", abs)
		r.fail("%v", err)
		return
	}
	if path == "" {
		_, _ = fmt.Fprintln(r.out, "repository configuration")
		r.note("no .bridgectl.yaml for %s", abs)
		return
	}
	_, _ = fmt.Fprintf(r.out, "repository configuration %s\n", path)
	var cfg launchConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		r.fail("parse: %v", err)
		return
	}
	r.ok("YAML parses")
	before := r.problems
	if cfg.Version != 1 {
		r.fail("version must be 1 (got %d)", cfg.Version)
	}
	validateLaunchSettings(r, ".bridgectl.yaml", cfg.launchSettings)
	plan.addSettings(".bridgectl.yaml", plan.dir, cfg.launchSettings)
	if r.problems == before {
		r.ok("settings valid")
	}
}

func verifyResult(r *verifyReport) error {
	if r.problems == 0 {
		_, _ = fmt.Fprintln(r.out, "configuration is valid")
		return nil
	}
	return fmt.Errorf("configuration has %d problem(s)", r.problems)
}

// validateLaunchSettings checks what can be known from the file alone. The
// timeout's upper bound is the server's repo_setup.max_timeout, checked by
// --full.
func validateLaunchSettings(r *verifyReport, label string, s launchSettings) {
	switch s.Shell {
	case "", "bash", "sh":
	default:
		r.fail("%s: shell %q is not supported (use bash or sh)", label, s.Shell)
	}
	if s.Timeout != "" {
		if d, err := time.ParseDuration(s.Timeout); err != nil || d <= 0 {
			r.fail("%s: timeout %q is not a positive duration such as 30s", label, s.Timeout)
		}
	}
	for i, line := range s.Setup {
		if strings.TrimSpace(line) == "" {
			r.fail("%s: setup[%d] must not be empty", label, i)
		}
	}
	for _, key := range sortedKeys(s.Env) {
		if !validLaunchEnvKey(key) {
			r.fail("%s: env key %q is invalid", label, key)
		}
	}
	if s.Secrets != nil && s.Secrets.AWS != nil {
		if len(s.Secrets.AWS.Names) == 0 {
			r.fail("%s: secrets.aws.names must contain at least one secret name", label)
		}
		for _, name := range s.Secrets.AWS.Names {
			if strings.TrimSpace(name) == "" {
				r.fail("%s: secrets.aws.names must not contain empty names", label)
			}
		}
	}
}

func validLaunchEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, c := range key {
		letter := c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		if !letter && (i == 0 || c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func verifyEnvironment(r *verifyReport, plan *verifyPlan, env *verifyEnv) {
	for _, p := range plan.paths {
		checkDirectory(r, p.label, p.path)
	}
	if len(plan.timeouts) > 0 {
		limit, source := env.maxSetupTimeout()
		for _, t := range plan.timeouts {
			if t.value > limit {
				r.fail("%s: timeout %s exceeds the server's repo_setup.max_timeout %s (%s)", t.label, t.value, limit, source)
			}
		}
	}

	server := env.serverEnv()
	if server.Found {
		r.ok("server environment from %s", server.Source)
	} else {
		r.note("no installed server service found; using this shell's environment (%s). Server credentials are not verified", server.Source)
	}
	if len(plan.order) == 0 {
		r.note("no secret sources configured")
		return
	}
	for _, key := range plan.order {
		src := plan.sources[key]
		desc := describeSecretSource(src.aws)
		users := strings.Join(src.labels, ", ")
		wrapper, err := env.resolveWrapper(append([]string{"env-secrets"}, secretWrapperArgs(src.aws)...), server.Env, src.workDir)
		if err != nil {
			r.fail("secrets %s (used by %s): %v; install it with `npm install -g env-secrets` outside the repository, then reinstall the server service so it picks up the PATH", desc, users, err)
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		err = env.fetchSecrets(ctx, wrapper, server.Env, src.workDir)
		cancel()
		if err != nil {
			r.fail("secrets %s could not be retrieved with %s (used by %s): %v; check `aws sts get-caller-identity%s` as the server's user and that the secret exists in that region", desc, wrapper[0], users, err, profileFlag(src.aws))
			continue
		}
		r.ok("secrets %s retrieved with %s (used by %s)", desc, wrapper[0], users)
	}
}

func checkDirectory(r *verifyReport, label, path string) {
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		r.fail("%s does not exist", label)
	case err != nil:
		r.fail("%s: %v", label, err)
	case !info.IsDir():
		r.fail("%s is not a directory", label)
	default:
		r.ok("%s exists", label)
	}
}

// secretWrapperArgs matches reposetup.secretWrapperForConfig, without the
// binary name, so verification runs exactly what a launch runs.
func secretWrapperArgs(aws *launchAWSSecrets) []string {
	args := []string{"aws"}
	for _, name := range aws.Names {
		args = append(args, "--secret", name)
	}
	if aws.Region != "" {
		args = append(args, "--region", aws.Region)
	}
	if aws.Profile != "" {
		args = append(args, "--profile", aws.Profile)
	}
	return append(args, "--no-shell", "--")
}

func describeSecretSource(aws *launchAWSSecrets) string {
	desc := strings.Join(aws.Names, ", ")
	var extra []string
	if aws.Region != "" {
		extra = append(extra, "region "+aws.Region)
	}
	if aws.Profile != "" {
		extra = append(extra, "profile "+aws.Profile)
	}
	if len(extra) > 0 {
		desc += " (" + strings.Join(extra, ", ") + ")"
	}
	return desc
}

func profileFlag(aws *launchAWSSecrets) string {
	if aws.Profile == "" {
		return ""
	}
	return " --profile " + aws.Profile
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// serverMaxSetupTimeout reads repo_setup.max_timeout from the server config
// the local server would load, falling back to the built-in default.
func serverMaxSetupTimeout() (time.Duration, string) {
	const fallback = 15 * time.Minute
	path := defaultServerConfigPath(localserver.StateDir())
	if path == "" {
		return fallback, "built-in default"
	}
	cfg, err := config.Load(path)
	if err != nil {
		return fallback, "built-in default; " + path + " did not load"
	}
	return config.ParseDuration(cfg.RepoSetup.MaxTimeout, fallback), path
}

// installedServerEnvironment returns the environment the installed server
// service runs with, because that, not the caller's shell, is what launches
// resolve env-secrets and AWS credentials from.
func installedServerEnvironment() serverEnvironment {
	switch runtime.GOOS {
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			plist := launchAgentPlistPath(home)
			if data, err := os.ReadFile(plist); err == nil {
				if env := launchAgentEnvFromPlist(data); len(env) > 0 {
					return serverEnvironment{Env: env, Source: plist, Found: true}
				}
			}
		}
	case "linux":
		if env, unit, ok := systemdServiceEnvironment(systemctlOutput); ok {
			return serverEnvironment{Env: env, Source: "systemd user unit " + unit, Found: true}
		}
	}
	return serverEnvironment{Env: os.Environ(), Source: "current shell"}
}

func systemctlOutput(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "systemctl", args...).Output()
}

// systemdServiceEnvironment selects the loaded bridge.service or
// bridgectl.service and returns the user manager's environment overlaid with
// that unit's Environment= settings.
func systemdServiceEnvironment(run func(args ...string) ([]byte, error)) ([]string, string, bool) {
	for _, unit := range []string{"bridge.service", "bridgectl.service"} {
		out, err := run("--user", "show", unit, "-p", "LoadState", "-p", "Environment")
		if err != nil {
			continue
		}
		var loaded bool
		var unitEnv []string
		for _, line := range strings.Split(string(out), "\n") {
			if v, ok := strings.CutPrefix(line, "LoadState="); ok {
				loaded = strings.TrimSpace(v) == "loaded"
			}
			if v, ok := strings.CutPrefix(line, "Environment="); ok {
				unitEnv = splitSystemdEnvironment(v)
			}
		}
		if !loaded {
			continue
		}
		base, err := run("--user", "show-environment")
		if err != nil {
			continue
		}
		merged := map[string]string{}
		var order []string
		for _, entry := range append(strings.Split(strings.TrimSpace(string(base)), "\n"), unitEnv...) {
			key, value, ok := strings.Cut(entry, "=")
			if !ok || key == "" {
				continue
			}
			if _, seen := merged[key]; !seen {
				order = append(order, key)
			}
			merged[key] = value
		}
		env := make([]string, 0, len(order))
		for _, key := range order {
			env = append(env, key+"="+merged[key])
		}
		return env, unit, true
	}
	return nil, "", false
}

// splitSystemdEnvironment splits `systemctl show -p Environment` output,
// which separates assignments by spaces and double-quotes those containing
// spaces.
func splitSystemdEnvironment(value string) []string {
	var out []string
	var cur strings.Builder
	quoted, escaped := false, false
	for _, c := range value {
		switch {
		case escaped:
			cur.WriteRune(c)
			escaped = false
		case c == '\\':
			escaped = true
		case c == '"':
			quoted = !quoted
		case c == ' ' && !quoted:
			if cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(c)
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// launchAgentEnvFromPlist extracts the EnvironmentVariables dict from a plist
// rendered by renderLaunchAgentPlist as KEY=VALUE entries.
func launchAgentEnvFromPlist(data []byte) []string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var env []string
	inEnv, lastKey, envKey := false, "", ""
	for {
		tok, err := dec.Token()
		if err != nil {
			return env
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				inEnv = lastKey == "EnvironmentVariables"
			case "key", "string":
				var text string
				if dec.DecodeElement(&text, &t) != nil {
					return env
				}
				if t.Name.Local == "key" {
					lastKey, envKey = text, ""
					if inEnv {
						envKey = text
					}
				} else if inEnv && envKey != "" {
					env = append(env, envKey+"="+text)
					envKey = ""
				}
			}
		case xml.EndElement:
			if t.Name.Local == "dict" && inEnv {
				return env
			}
		}
	}
}

// fetchSecretSource runs the resolved wrapper around this binary's --version,
// with the environment and working directory a launch would use, so retrieval
// is proven without the values reaching any output.
func fetchSecretSource(ctx context.Context, wrapper, serverEnv []string, workDir string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	args := append(append([]string(nil), wrapper[1:]...), self, "--version")
	cmd := exec.CommandContext(ctx, wrapper[0], args...)
	cmd.Dir = workDir
	cmd.Env = bridge.SecretProcessEnv(nil, serverEnv, workDir)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("timed out")
		}
		return fmt.Errorf("env-secrets exited with %v", err)
	}
	return nil
}
