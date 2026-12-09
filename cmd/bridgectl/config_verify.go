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
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/config"
	"github.com/orchael/bridgectl/internal/provider"
	"github.com/orchael/bridgectl/internal/reposetup"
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
	var file, serverConfig string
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
			// Probes run in their own process group, which a terminal's Ctrl-C
			// does not reach; cancel them (killing the group) on interrupt.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runConfigVerify(cmd.OutOrStdout(), verifyOptions{Ctx: ctx, UserFile: file, Dir: dir, Full: full, ServerConfig: serverConfig}, defaultVerifyEnv())
		},
	}
	cmd.Flags().StringVarP(&file, "file", "f", "", "configuration file (default: projects.yaml in the bridgectl config directory)")
	cmd.Flags().BoolVar(&full, "full", false, "also check directories, timeouts, env-secrets, and secret retrieval")
	cmd.Flags().StringVar(&serverConfig, "server-config", "", "server config for repo_setup.max_timeout (default: the service's --config, else the usual discovery)")
	return cmd
}

// serverEnvironment is the environment the installed server service runs
// with. Found is false when no service was found and the caller's own
// environment stands in for it.
type serverEnvironment struct {
	Env []string
	// Args is the server's command line after the program, when known.
	Args []string
	// Dir is the server's working directory, against which a relative
	// --config resolves, when known.
	Dir    string
	Source string
	// Found means Env came from the service definition, not this shell.
	Found bool
	// Live means the service manager has the job loaded, so Env is what the
	// server uses now rather than what it would get when started.
	Live bool
}

// verifyEnv isolates the host interactions of --full so tests can run them
// without launchd, systemd, env-secrets, or AWS.
// serverSetupPolicy is the part of the server config that decides how
// launches get repo setup and secrets.
type serverSetupPolicy struct {
	MaxTimeout time.Duration
	Source     string
	// Disabled is repo_setup.enabled: false; the daemon then ignores
	// configured secrets.
	Disabled bool
	// RepoConfigPath is repo_setup.config_path, relative to the repository.
	RepoConfigPath string
}

type verifyEnv struct {
	serverEnv func() serverEnvironment
	// serverSetup returns the server's repo_setup policy and where it came
	// from: configPath when set, else the service's --config, else the
	// usual discovery evaluated with the service's environment. A selected
	// file that cannot be loaded is an error, not the default.
	serverSetup func(server serverEnvironment, configPath string) (serverSetupPolicy, error)
	// resolveWrapper selects a trusted executable for wrapper[0] the way the
	// daemon does for a session in workDir.
	resolveWrapper func(wrapper, env []string, workDir string) ([]string, error)
	// fetchSecrets runs the resolved wrapper (env-secrets ... --no-shell --)
	// around a harmless child and reports whether the secrets were retrieved.
	// configured is the launch's static env, merged as repo setup does.
	fetchSecrets func(ctx context.Context, wrapper, env []string, workDir string, configured map[string]string) error
}

func defaultVerifyEnv() *verifyEnv {
	return &verifyEnv{
		serverEnv:      installedServerEnvironment,
		serverSetup:    serverSetupFromConfig,
		resolveWrapper: bridge.ResolveSecretWrapper,
		fetchSecrets:   fetchSecretSource,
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
	// Ctx cancels running probes; nil means context.Background().
	Ctx context.Context
	// UserFile overrides the projects.yaml location; a missing file is then
	// an error rather than the optional default.
	UserFile string
	// Dir selects the repository file the same way a launch in Dir would.
	Dir  string
	Full bool
	// ServerConfig overrides which server config supplies max_timeout.
	ServerConfig string
}

// verifyPlan accumulates what --full checks across both files.
type verifyPlan struct {
	dir      string
	paths    []verifyPath
	timeouts []verifyTimeout
	// user is nil when the user file did not load; userPath is the file the
	// daemon-side resolution reads.
	user             *userLaunchConfig
	userPath         string
	userPathExplicit bool
	// daemonUserPath and repoConfigPath are what the server reads: its own
	// projects.yaml and repo_setup.config_path.
	daemonUserPath string
	repoConfigPath string
	// launchDirs are configured launch locations besides dir, canonical.
	launchDirs []string
}

type verifyPath struct{ label, path string }

type verifyTimeout struct {
	label string
	value time.Duration
}

// addSettings records the timeout --full checks for one settings block.
func (p *verifyPlan) addSettings(label string, s launchSettings) {
	if d, err := time.ParseDuration(s.Timeout); err == nil && d > 0 {
		p.timeouts = append(p.timeouts, verifyTimeout{label, d})
	}
}

// addLaunchDir records a configured launch location, once.
func (p *verifyPlan) addLaunchDir(dir string) {
	if dir == p.dir {
		return
	}
	for _, existing := range p.launchDirs {
		if existing == dir {
			return
		}
	}
	p.launchDirs = append(p.launchDirs, dir)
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
	plan := &verifyPlan{dir: canonicalLaunchPath(abs)}
	if err := verifyUserFile(r, plan, opts.UserFile); err != nil {
		return err
	}
	verifyRepoFile(r, plan, abs)
	if opts.Full {
		_, _ = fmt.Fprintln(out, "environment")
		ctx := opts.Ctx
		if ctx == nil {
			ctx = context.Background()
		}
		verifyEnvironment(ctx, r, plan, env, opts.ServerConfig)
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
	plan.userPath = path
	plan.userPathExplicit = file != ""
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && file == "" {
		r.note("not present; launch uses built-in defaults")
		plan.user = &userLaunchConfig{}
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
	plan.user = cfg

	before := r.problems
	validateLaunchSettings(r, "defaults", cfg.Defaults)
	plan.addSettings("defaults", cfg.Defaults)
	dirKeys := sortedKeys(cfg.Directories)
	seen := make(map[string]string, len(dirKeys))
	for _, key := range dirKeys {
		label := fmt.Sprintf("directories[%q]", key)
		path, err := expandProjectPath(key)
		if err != nil || !filepath.IsAbs(path) {
			r.fail("directory key %q must be absolute or start with ~/", key)
		} else {
			canonical := canonicalLaunchPath(path)
			if previous, dup := seen[canonical]; dup {
				r.fail("directory keys %q and %q resolve to the same path", previous, key)
			}
			seen[canonical] = key
			plan.addLaunchDir(canonical)
			plan.paths = append(plan.paths, verifyPath{"directory " + path, path})
		}
		validateLaunchSettings(r, label, cfg.Directories[key])
		plan.addSettings(label, cfg.Directories[key])
	}
	projectNames := sortedKeys(cfg.Projects)
	for _, name := range projectNames {
		entry := cfg.Projects[name]
		label := fmt.Sprintf("projects[%q]", name)
		// A project without a path is a valid alias used with an explicit
		// directory (bridgectl --project name DIR).
		if entry.Path != "" {
			path, err := expandProjectPath(entry.Path)
			if err != nil || !filepath.IsAbs(path) {
				r.fail("project %q path %q must be absolute or start with ~/", name, entry.Path)
			} else {
				plan.addLaunchDir(canonicalLaunchPath(path))
				plan.paths = append(plan.paths, verifyPath{fmt.Sprintf("project %q path %s", name, path), path})
			}
		}
		validateLaunchSettings(r, label, entry.launchSettings)
		plan.addSettings(label, entry.launchSettings)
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
	// The repository file also carries the `bridgectl update` settings.
	var cfg struct {
		launchConfig `yaml:",inline"`
		Update       *updateConfig `yaml:"update"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decodeSingleYAMLDocument(decoder, &cfg); err != nil {
		r.fail("parse: %v", err)
		return
	}
	r.ok("YAML parses")
	before := r.problems
	if cfg.Version != 1 {
		r.fail("version must be 1 (got %d)", cfg.Version)
	}
	if cfg.Update != nil && cfg.Update.Bridge != "" {
		if _, err := bridgeURL(cfg.Update.Bridge); err != nil {
			r.fail("update.bridge: %v", err)
		}
	}
	validateLaunchSettings(r, ".bridgectl.yaml", cfg.launchSettings)
	plan.addSettings(".bridgectl.yaml", cfg.launchSettings)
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

func verifyEnvironment(ctx context.Context, r *verifyReport, plan *verifyPlan, env *verifyEnv, serverConfig string) {
	for _, p := range plan.paths {
		checkDirectory(r, p.label, p.path)
	}
	server := env.serverEnv()
	switch {
	case server.Found && server.Live:
		r.ok("server environment from %s", server.Source)
	case server.Found:
		r.note("server environment from %s; the service is not loaded, so this is what it gets when started", server.Source)
	default:
		r.note("server environment unavailable (%s); using this shell's environment. Server credentials are not verified", server.Source)
	}
	// The server config is always loaded: it decides the timeout limit, which
	// repository file the daemon reads, and whether secrets apply at all.
	policy, err := env.serverSetup(server, serverConfig)
	if err != nil {
		r.fail("server config: %v; checking with the server's defaults", err)
		policy = serverSetupPolicy{MaxTimeout: 15 * time.Minute, Source: "built-in default", RepoConfigPath: ".bridgectl.yaml"}
	}
	if len(plan.timeouts) > 0 {
		before := r.problems
		for _, t := range plan.timeouts {
			if t.value > policy.MaxTimeout {
				r.fail("%s: timeout %s exceeds the server's repo_setup.max_timeout %s (%s)", t.label, t.value, policy.MaxTimeout, policy.Source)
			}
		}
		if r.problems == before {
			r.ok("setup timeouts fit repo_setup.max_timeout %s (%s)", policy.MaxTimeout, policy.Source)
		}
	}
	if policy.Disabled {
		r.note("repo_setup.enabled is false (%s): the server ignores configured setup, env and secrets, so none are probed", policy.Source)
		return
	}
	if policy.RepoConfigPath == "" {
		policy.RepoConfigPath = ".bridgectl.yaml"
	}
	plan.repoConfigPath = policy.RepoConfigPath
	daemonPath, err := daemonUserConfigPath(server.Env)
	if err != nil && !plan.userPathExplicit {
		r.fail("server user configuration: %v; secrets not checked", err)
		return
	}
	plan.daemonUserPath = daemonPath
	if plan.daemonUserPath != plan.userPath {
		if plan.userPathExplicit {
			r.note("secrets are resolved from %s as if the server loaded it; the server reads %s", plan.userPath, plan.daemonUserPath)
			plan.daemonUserPath = plan.userPath
		} else {
			r.note("the server reads its user configuration from %s, not %s; secrets are resolved from the server's file", plan.daemonUserPath, plan.userPath)
		}
	}
	verifySecrets(ctx, r, plan, server, env)
}

// verifySecrets resolves, for the requested directory and every configured
// launch location, the settings a launch there receives (defaults, project
// matched by path or remote, directory entry, repository file) with the
// daemon's own resolver, then trust-checks and fetches the effective source
// in that directory: wrapper trust and PATH filtering depend on it.
func verifySecrets(ctx context.Context, r *verifyReport, plan *verifyPlan, server serverEnvironment, env *verifyEnv) {
	if plan.user == nil {
		r.note("secrets not checked: the user configuration did not load")
		return
	}
	probed := 0
	for _, dir := range append([]string{plan.dir}, plan.launchDirs...) {
		if ctx.Err() != nil {
			r.fail("interrupted; remaining secret checks skipped")
			return
		}
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue // reported by the directory checks
		}
		launch, err := resolveLaunchFor(plan.user, dir, "", "", true, false, false, false)
		if err != nil {
			r.fail("launch in %s: %v", dir, err)
			continue
		}
		eff, err := reposetup.ResolveEffective(plan.daemonUserPath, plan.repoConfigPath, dir, launch.Project, launch.ProjectAlias)
		if err != nil {
			r.fail("launch in %s: %v", dir, err)
			continue
		}
		if eff.SecretWrapper == nil {
			continue
		}
		probed++
		verifyLaunchSecrets(ctx, r, dir, eff, server, env)
	}
	if probed == 0 {
		r.note("no secret sources configured")
	}
}

func verifyLaunchSecrets(parent context.Context, r *verifyReport, dir string, eff reposetup.Effective, server serverEnvironment, env *verifyEnv) {
	desc, profile := describeSecretWrapper(eff.SecretWrapper)
	wrapper, err := env.resolveWrapper(eff.SecretWrapper, server.Env, dir)
	if err != nil {
		r.fail("secrets %s for launches in %s: %v; install env-secrets outside the repository (`npm install -g env-secrets`), then reinstall the server service so it picks up the PATH", desc, dir, err)
		return
	}
	if len(eff.Setup) > 0 || len(eff.Env) > 0 {
		r.note("launches in %s run setup in a login shell first; its output can change the environment env-secrets sees and is not verified (configured env is applied)", dir)
	}
	// The daemon's secret preflight allows 30s; slower retrieval fails a launch.
	ctx, cancel := context.WithTimeout(parent, secretProbeTimeout)
	err = env.fetchSecrets(ctx, wrapper, server.Env, dir, eff.Env)
	cancel()
	if err != nil {
		hint := ""
		if profile != "" {
			hint = " --profile " + profile
		}
		r.fail("secrets %s could not be retrieved with %s for launches in %s: %v; check `aws sts get-caller-identity%s` as the server's user and that the secret exists in that region", desc, wrapper[0], dir, err, hint)
		return
	}
	r.ok("secrets %s retrieved with %s for launches in %s", desc, wrapper[0], dir)
}

// secretProbeTimeout matches the daemon's secret preflight deadline.
const secretProbeTimeout = 30 * time.Second

// describeSecretWrapper names the secrets, region and profile of an
// env-secrets aws wrapper.
func describeSecretWrapper(wrapper []string) (desc, profile string) {
	var names []string
	region := ""
	for i := 0; i+1 < len(wrapper); i++ {
		switch wrapper[i] {
		case "--secret":
			names = append(names, wrapper[i+1])
		case "--region":
			region = wrapper[i+1]
		case "--profile":
			profile = wrapper[i+1]
		}
	}
	desc = strings.Join(names, ", ")
	var extra []string
	if region != "" {
		extra = append(extra, "region "+region)
	}
	if profile != "" {
		extra = append(extra, "profile "+profile)
	}
	if len(extra) > 0 {
		desc += " (" + strings.Join(extra, ", ") + ")"
	}
	return desc, profile
}

// serverConfigArg returns the --config value from a server command line.
func serverConfigArg(args []string) string {
	for i, arg := range args {
		if value, ok := strings.CutPrefix(arg, "--config="); ok {
			return value
		}
		if arg == "--config" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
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

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// serverMaxSetupTimeout returns the max_timeout part of serverSetupFromConfig.
func serverMaxSetupTimeout(server serverEnvironment, path string) (time.Duration, string, error) {
	policy, err := serverSetupFromConfig(server, path)
	return policy.MaxTimeout, policy.Source, err
}

// serverSetupFromConfig resolves the server config the service would load
// and returns its repo_setup policy.
func serverSetupFromConfig(server serverEnvironment, path string) (serverSetupPolicy, error) {
	const fallback = 15 * time.Minute
	if path == "" {
		if arg := serverConfigArg(server.Args); arg != "" {
			path = arg
			if !filepath.IsAbs(path) && server.Dir != "" {
				path = filepath.Join(server.Dir, path)
			}
		}
	}
	if path == "" {
		for _, candidate := range serverConfigCandidatesFor(server.Env, runtime.GOOS) {
			if _, err := os.Stat(candidate); err == nil {
				path = candidate
				break
			}
		}
	}
	if path == "" {
		return serverSetupPolicy{MaxTimeout: fallback, Source: "built-in default; no server config found", RepoConfigPath: ".bridgectl.yaml"}, nil
	}
	cfg, err := config.LoadWithEnv(path, envLookup(server.Env))
	if err != nil {
		return serverSetupPolicy{Source: path}, fmt.Errorf("%s: %w", path, err)
	}
	return serverSetupPolicy{
		MaxTimeout:     config.ParseDuration(cfg.RepoSetup.MaxTimeout, fallback),
		Source:         path,
		Disabled:       !cfg.RepoSetup.IsEnabled(),
		RepoConfigPath: cfg.RepoSetup.ConfigPath,
	}, nil
}

// daemonUserConfigPath is reposetup's projects.yaml location evaluated with
// the service's environment.
func daemonUserConfigPath(env []string) (string, error) {
	get := envLookup(env)
	if xdg := get("XDG_CONFIG_HOME"); xdg != "" {
		if !filepath.IsAbs(xdg) {
			return "", fmt.Errorf("the service's XDG_CONFIG_HOME %q is not absolute, so the server cannot load projects.yaml", xdg)
		}
		return filepath.Join(xdg, "bridgectl", "projects.yaml"), nil
	}
	home := get("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".config", "bridgectl", "projects.yaml"), nil
}

// envLookup reads a variable from an environment list, last entry winning.
func envLookup(env []string) func(string) string {
	return func(name string) string {
		value := ""
		for _, entry := range env {
			if v, ok := strings.CutPrefix(entry, name+"="); ok {
				value = v
			}
		}
		return value
	}
}

// serverConfigCandidatesFor mirrors defaultServerConfigCandidates and
// localserver.StateDir, evaluated with the service's environment rather than
// the caller's.
func serverConfigCandidatesFor(env []string, goos string) []string {
	get := func(key string) string {
		value := ""
		for _, entry := range env {
			if v, ok := strings.CutPrefix(entry, key+"="); ok {
				value = v
			}
		}
		return value
	}
	home := get("HOME")
	stateDir := get("BRIDGECTL_STATE_DIR")
	if stateDir == "" && home != "" {
		stateDir = filepath.Join(home, ".config", "bridgectl")
	}
	var candidates []string
	add := func(path string) {
		if path != "" && !stringSliceContains(candidates, path) {
			candidates = append(candidates, path)
		}
	}
	if stateDir != "" {
		add(filepath.Join(stateDir, "bridge.yaml"))
	}
	xdg := get("XDG_CONFIG_HOME")
	if xdg != "" {
		add(filepath.Join(xdg, "bridgectl", "config.yaml"))
	}
	// os.UserConfigDir: ~/Library/Application Support on macOS, otherwise
	// $XDG_CONFIG_HOME or ~/.config.
	switch {
	case goos == "darwin" && home != "":
		add(filepath.Join(home, "Library", "Application Support", "bridgectl", "config.yaml"))
	case goos != "darwin" && xdg == "" && home != "":
		add(filepath.Join(home, ".config", "bridgectl", "config.yaml"))
	}
	return candidates
}

// installedServerEnvironment returns the environment the installed server
// service runs with, because that, not the caller's shell, is what launches
// resolve env-secrets and AWS credentials from.
func installedServerEnvironment() serverEnvironment {
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			break
		}
		return launchAgentEnvironment(launchAgentPlistPath(home), os.ReadFile, func() ([]byte, error) {
			return exec.Command("launchctl", "print", launchctlDomain()+"/"+launchAgentLabel).Output()
		})
	case "linux":
		return systemdServiceEnvironment(systemctlOutput, os.ReadFile, os.Readlink)
	}
	return serverEnvironment{Env: os.Environ(), Source: "no supported service manager"}
}

func systemctlOutput(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "systemctl", args...).Output()
}

// systemdServiceEnvironment selects the server's user unit the way
// `bridgectl server start` does and reads the running process's actual
// environment, which already reflects Environment=, EnvironmentFile= and
// UnsetEnvironment=. A stopped or ambiguous service is reported as
// unavailable rather than reconstructed.
func systemdServiceEnvironment(run func(args ...string) ([]byte, error), readFile func(string) ([]byte, error), readLink func(string) (string, error)) serverEnvironment {
	fallback := func(reason string) serverEnvironment {
		return serverEnvironment{Env: os.Environ(), Source: reason}
	}
	type unitInfo struct{ name, active, pid, fragmentPath string }
	var loaded []unitInfo
	for _, unit := range []string{"bridge.service", "bridgectl.service"} {
		out, err := run("--user", "show", unit, "-p", "LoadState", "-p", "ActiveState", "-p", "MainPID", "-p", "FragmentPath")
		if err != nil {
			continue
		}
		props := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
				props[key] = value
			}
		}
		if props["LoadState"] == "loaded" {
			loaded = append(loaded, unitInfo{unit, props["ActiveState"], props["MainPID"], props["FragmentPath"]})
		}
	}
	var selected unitInfo
	switch {
	case len(loaded) == 0:
		return fallback("no bridge.service or bridgectl.service user unit")
	case len(loaded) == 1:
		selected = loaded[0]
	case loaded[0].fragmentPath != "" && loaded[0].fragmentPath == loaded[1].fragmentPath:
		// Both names resolve to the same unit. Prefer its canonical name.
		selected = loaded[1]
	case systemdUnitOperating(loaded[0].active) && !systemdUnitOperating(loaded[1].active):
		selected = loaded[0]
	case systemdUnitOperating(loaded[1].active) && !systemdUnitOperating(loaded[0].active):
		selected = loaded[1]
	default:
		return fallback("both bridge.service and bridgectl.service are configured")
	}
	if selected.pid == "" || selected.pid == "0" {
		return fallback(selected.name + " is not running; start it to verify with its environment")
	}
	environ, err := readFile("/proc/" + selected.pid + "/environ")
	if err != nil {
		return fallback(fmt.Sprintf("cannot read %s environment: %v", selected.name, err))
	}
	var env []string
	for _, entry := range strings.Split(string(environ), "\x00") {
		if entry != "" {
			env = append(env, entry)
		}
	}
	var args []string
	if cmdline, err := readFile("/proc/" + selected.pid + "/cmdline"); err == nil {
		parts := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
		if len(parts) > 1 {
			args = parts[1:]
		}
	}
	dir, _ := readLink("/proc/" + selected.pid + "/cwd")
	return serverEnvironment{Env: env, Args: args, Dir: dir, Source: fmt.Sprintf("running systemd user unit %s (pid %s)", selected.name, selected.pid), Found: true, Live: true}
}

// launchAgentEnvironment prefers the loaded launchd job's environment, which
// is what the running server has even if the plist was edited since, and
// falls back to the plist (what the server gets when started) when the job
// is not loaded.
func launchAgentEnvironment(plist string, readFile func(string) ([]byte, error), launchctlPrint func() ([]byte, error)) serverEnvironment {
	var env, args []string
	dir := ""
	data, readErr := readFile(plist)
	if readErr == nil {
		env, args, dir = launchAgentEnvFromPlist(data)
	}
	// The loaded job is authoritative, even if the plist is gone or edited.
	if out, err := launchctlPrint(); err == nil {
		job := launchdJobFromPrint(out)
		if len(job.env) > 0 {
			env = job.env
		}
		if len(job.args) > 1 {
			args = job.args[1:]
		}
		if job.dir != "" {
			dir = job.dir
		}
		if len(env) > 0 {
			return serverEnvironment{Env: env, Args: args, Dir: dir, Source: "loaded launchd job " + launchAgentLabel, Found: true, Live: true}
		}
	}
	if readErr != nil {
		return serverEnvironment{Env: os.Environ(), Source: "no launch agent at " + plist}
	}
	if len(env) == 0 {
		return serverEnvironment{Env: os.Environ(), Source: plist + " has no EnvironmentVariables"}
	}
	return serverEnvironment{Env: env, Args: args, Dir: dir, Source: plist, Found: true}
}

type launchdJob struct {
	env, args []string
	dir       string
}

// launchdJobFromPrint reads `launchctl print` output: the job's arguments and
// working directory, and its environment, which is the default and inherited
// environments overlaid by the job's own variables.
func launchdJobFromPrint(out []byte) launchdJob {
	var job launchdJob
	layers := map[string][]string{}
	block := ""
	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, "\t"))
		if indent == 1 {
			block = ""
			switch {
			case trimmed == "environment = {", trimmed == "inherited environment = {", trimmed == "default environment = {":
				block = strings.TrimSuffix(trimmed, " = {")
			case trimmed == "arguments = {":
				block = "arguments"
			case strings.HasPrefix(trimmed, "working directory = "):
				job.dir = strings.TrimPrefix(trimmed, "working directory = ")
			}
			continue
		}
		if indent != 2 || trimmed == "" || block == "" {
			continue
		}
		if block == "arguments" {
			job.args = append(job.args, trimmed)
		} else if key, value, ok := strings.Cut(trimmed, " => "); ok {
			layers[block] = append(layers[block], key+"="+value)
		}
	}
	if len(layers["environment"]) == 0 {
		return job
	}
	index := map[string]int{}
	for _, layer := range []string{"default environment", "inherited environment", "environment"} {
		for _, entry := range layers[layer] {
			key, _, _ := strings.Cut(entry, "=")
			if i, ok := index[key]; ok {
				job.env[i] = entry
				continue
			}
			index[key] = len(job.env)
			job.env = append(job.env, entry)
		}
	}
	return job
}

// launchAgentEnvFromPlist extracts the EnvironmentVariables dict as
// KEY=VALUE entries, the ProgramArguments after the program, and the
// WorkingDirectory from a plist rendered by renderLaunchAgentPlist.
func launchAgentEnvFromPlist(data []byte) (env, args []string, dir string) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	inEnv, inArgs, lastKey, envKey := false, false, "", ""
	var program []string
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				inEnv = lastKey == "EnvironmentVariables"
			case "array":
				inArgs = lastKey == "ProgramArguments"
			case "key", "string":
				var text string
				if dec.DecodeElement(&text, &t) != nil {
					return env, nil, dir
				}
				switch {
				case t.Name.Local == "key":
					lastKey, envKey = text, ""
					if inEnv {
						envKey = text
					}
				case inArgs:
					program = append(program, text)
				case !inEnv && lastKey == "WorkingDirectory":
					dir, lastKey = text, ""
				case inEnv && envKey != "":
					env = append(env, envKey+"="+text)
					envKey = ""
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "dict":
				inEnv = false
			case "array":
				inArgs = false
			}
		}
	}
	if len(program) > 1 {
		args = program[1:]
	}
	return env, args, dir
}

// fetchSecretSource runs the resolved wrapper around this binary's --version,
// with the environment and working directory a launch would use, so retrieval
// is proven without the values reaching any output.
func fetchSecretSource(ctx context.Context, wrapper, serverEnv []string, workDir string, configured map[string]string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	args := append(append([]string(nil), wrapper[1:]...), self, "--version")
	cmd := exec.CommandContext(ctx, wrapper[0], args...)
	cmd.Dir = workDir
	// Same composition as a launch: the provider-filtered server environment
	// with the configured env merged (repo setup's base), then the wrapper's
	// host PATH, HOME and AWS identity.
	child := reposetup.MergeEnv(provider.FilterEnv(serverEnv), configured)
	cmd.Env = bridge.SecretProcessEnv(child, serverEnv, workDir)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	// On timeout kill the whole process group, so a hung credential helper
	// started by env-secrets does not outlive the check, and bound the wait
	// for anything still holding the output pipes.
	setDetachedProcess(cmd)
	cmd.Cancel = func() error { return killProcessTree(cmd) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("timed out")
		}
		return fmt.Errorf("env-secrets exited with %v", err)
	}
	return nil
}
