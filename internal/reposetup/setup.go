package reposetup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"gopkg.in/yaml.v3"

	"github.com/orchael/bridgectl/internal/bridge"
)

const envMarker = "__BRIDGECTL_ENV__"
const stepMarker = "__BRIDGECTL_SETUP_STEP__"
const maxSetupOutput = 4 << 20

var ErrSetupFailed = errors.New("repo setup failed")

type Options struct {
	Enabled        bool
	ConfigPath     string
	DefaultTimeout time.Duration
	MaxTimeout     time.Duration
	Logger         *slog.Logger
	Redact         func(string) string
	BaseEnv        func() []string
}

type Coordinator struct {
	opts      Options
	group     singleflight.Group
	repoMu    sync.Mutex
	repoLocks map[string]*setupLock
}

type setupLock struct {
	sem  chan struct{}
	refs int
}

func (c *Coordinator) acquireRepoSetup(ctx context.Context, root string) (func(), error) {
	c.repoMu.Lock()
	lock := c.repoLocks[root]
	if lock == nil {
		lock = &setupLock{sem: make(chan struct{}, 1)}
		c.repoLocks[root] = lock
	}
	lock.refs++
	c.repoMu.Unlock()
	releaseRef := func() {
		c.repoMu.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(c.repoLocks, root)
		}
		c.repoMu.Unlock()
	}
	select {
	case lock.sem <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-lock.sem
			releaseRef()
			return nil, err
		}
		return func() { <-lock.sem; releaseRef() }, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

type projectSnapshot struct {
	coordinator                                 *Coordinator
	config                                      *fileConfig
	repoPath, repoRoot, configPath, fingerprint string
}

func (s *projectSnapshot) Fingerprint() string  { return s.fingerprint }
func (s *projectSnapshot) ProjectAlias() string { return s.config.selectedAlias }
func (s *projectSnapshot) BridgeRequired() bool {
	return s.config.Bridge.Required != nil && *s.config.Bridge.Required
}
func (s *projectSnapshot) BridgeURL() string { return s.config.Bridge.URL }
func (s *projectSnapshot) SecretWrapper() []string {
	if !s.coordinator.opts.Enabled {
		return nil
	}
	return secretWrapperForConfig(s.config)
}
func (s *projectSnapshot) Prepare(ctx context.Context, baseEnv []string) ([]string, error) {
	if baseEnv == nil {
		if s.coordinator.opts.BaseEnv != nil {
			baseEnv = s.coordinator.opts.BaseEnv()
		} else {
			baseEnv = os.Environ()
		}
	}
	if !s.coordinator.opts.Enabled {
		return append([]string(nil), baseEnv...), nil
	}
	envHash := sha256.Sum256([]byte(strings.Join(baseEnv, "\x00")))
	key := s.repoPath + "\x00" + s.fingerprint + "\x00" + fmt.Sprintf("%x", envHash)
	for attempt := 0; attempt < 2; attempt++ {
		result := s.coordinator.group.DoChan(key, func() (any, error) {
			return s.coordinator.prepareConfigured(ctx, s.repoPath, s.repoRoot, s.configPath, s.config, baseEnv)
		})
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: setup cancelled: %w", ErrSetupFailed, ctx.Err())
		case outcome := <-result:
			if outcome.Err == nil {
				return append([]string(nil), outcome.Val.([]string)...), nil
			}
			if errors.Is(outcome.Err, context.Canceled) && ctx.Err() == nil && attempt == 0 {
				continue
			}
			return nil, outcome.Err
		}
	}
	return nil, fmt.Errorf("%w: setup cancelled; retry", ErrSetupFailed)
}

func (c *Coordinator) SnapshotProject(repoPath, projectID, projectAlias string) (bridge.RepoSetupSnapshot, error) {
	if c == nil {
		return nil, nil
	}
	cleanRepo, configPath, err := resolveConfigPath(repoPath, c.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	cfg, err := effectiveConfigFor(cleanRepo, configPath, projectID, projectAlias, c.opts.Enabled)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return &projectSnapshot{coordinator: c, config: cfg, repoPath: cleanRepo, repoRoot: repositoryRoot(cleanRepo), configPath: configPath, fingerprint: fmt.Sprintf("%x", sha256.Sum256(data))}, nil
}

type fileConfig struct {
	selectedAlias string
	Version       int               `yaml:"version"`
	Shell         string            `yaml:"shell"`
	Setup         []string          `yaml:"setup"`
	Env           map[string]string `yaml:"env"`
	Timeout       string            `yaml:"timeout"`
	Secrets       *secretConfig     `yaml:"secrets"`
	Bridge        struct {
		Required *bool  `yaml:"required"`
		URL      string `yaml:"url"`
	} `yaml:"bridge"`
}

type secretConfig struct {
	AWS *awsSecretConfig `yaml:"aws"`
}

type awsSecretConfig struct {
	Names   []string `yaml:"names"`
	Region  string   `yaml:"region"`
	Profile string   `yaml:"profile"`
}

func (cfg *fileConfig) apply(override fileConfig) {
	if override.Shell != "" {
		cfg.Shell = override.Shell
	}
	if override.Setup != nil {
		cfg.Setup = override.Setup
	}
	if override.Timeout != "" {
		cfg.Timeout = override.Timeout
	}
	if override.Secrets != nil {
		cfg.Secrets = override.Secrets
	}
	if override.Bridge.Required != nil {
		cfg.Bridge.Required = override.Bridge.Required
	}
	if override.Bridge.URL != "" {
		cfg.Bridge.URL = override.Bridge.URL
	}
	if override.Env != nil {
		if cfg.Env == nil {
			cfg.Env = make(map[string]string)
		}
		for key, value := range override.Env {
			cfg.Env[key] = value
		}
	}
}

func NewCoordinator(opts Options) *Coordinator {
	if opts.ConfigPath == "" {
		opts.ConfigPath = ".bridgectl.yaml"
	}
	if opts.DefaultTimeout <= 0 {
		opts.DefaultTimeout = 2 * time.Minute
	}
	if opts.MaxTimeout <= 0 {
		opts.MaxTimeout = 15 * time.Minute
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Redact == nil {
		opts.Redact = defaultRedact
	}
	if opts.BaseEnv == nil {
		opts.BaseEnv = os.Environ
	}
	return &Coordinator{opts: opts, repoLocks: make(map[string]*setupLock)}
}

func (c *Coordinator) Prepare(ctx context.Context, repoPath string, baseEnv []string) ([]string, error) {
	return c.PrepareProject(ctx, repoPath, "", "", baseEnv)
}

func (c *Coordinator) PrepareProject(ctx context.Context, repoPath, projectID, projectAlias string, baseEnv []string) ([]string, error) {
	if c == nil {
		if baseEnv == nil {
			baseEnv = os.Environ()
		}
		return append([]string(nil), baseEnv...), nil
	}
	if baseEnv == nil {
		if c.opts.BaseEnv != nil {
			baseEnv = c.opts.BaseEnv()
		} else {
			baseEnv = os.Environ()
		}
	}
	if !c.opts.Enabled {
		return append([]string(nil), baseEnv...), nil
	}
	snapshot, err := c.SnapshotProject(repoPath, projectID, projectAlias)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSetupFailed, err)
	}
	return snapshot.Prepare(ctx, baseEnv)
}

func (c *Coordinator) prepareConfigured(ctx context.Context, repoPath, repoRoot, configPath string, cfg *fileConfig, baseEnv []string) ([]string, error) {
	if len(cfg.Setup) == 0 && len(cfg.Env) == 0 {
		return append([]string(nil), baseEnv...), nil
	}
	timeout, err := effectiveTimeout(cfg.Timeout, c.opts.DefaultTimeout, c.opts.MaxTimeout)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSetupFailed, err)
	}
	setupCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	release, err := c.acquireRepoSetup(setupCtx, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("%w: setup cancelled while waiting for repository: %w", ErrSetupFailed, err)
	}
	defer release()
	env := mergeEnv(baseEnv, cfg.Env)

	c.opts.Logger.Info("repo setup starting", "repo_path", repoPath, "config_path", configPath, "timeout", timeout.String(), "shell", cfg.Shell)
	cmd := exec.CommandContext(setupCtx, cfg.Shell, "-lc", setupScript(cfg.Setup))
	cmd.Dir = repoPath
	cmd.Env = env
	setProcessGroup(cmd)

	output := &boundedOutput{limit: maxSetupOutput}
	cmd.Stdout, cmd.Stderr = output, output
	runErr := cmd.Run()
	out := output.buffer.Bytes()
	if setupCtx.Err() == context.DeadlineExceeded {
		killProcessGroup(cmd)
		msg := fmt.Sprintf("setup timed out after %s%s; agent not started", timeout, failedStep(out))
		c.opts.Logger.Warn("repo setup failed", "repo_path", repoPath, "error", msg)
		return nil, fmt.Errorf("%w: %s", ErrSetupFailed, msg)
	}
	if setupCtx.Err() != nil {
		killProcessGroup(cmd)
		return nil, fmt.Errorf("%w: setup cancelled%s: %w; agent not started", ErrSetupFailed, failedStep(out), setupCtx.Err())
	}
	if runErr != nil {
		killProcessGroup(cmd)
		// Script output may contain credentials. Never put it in logs or RPC
		// errors, even after best-effort redaction.
		c.opts.Logger.Warn("repo setup failed", "repo_path", repoPath, "error", runErr)
		return nil, fmt.Errorf("%w: command failed%s: %v; agent not started", ErrSetupFailed, failedStep(out), runErr)
	}
	if output.truncated {
		return nil, fmt.Errorf("%w: setup output exceeded %d bytes; agent not started", ErrSetupFailed, maxSetupOutput)
	}

	captured, err := parseCapturedEnv(out)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSetupFailed, err)
	}
	c.opts.Logger.Info("repo setup succeeded", "repo_path", repoPath)
	return captured, nil
}

func effectiveConfigFor(repoPath, configPath, projectID, projectAlias string, setupEnabled bool) (*fileConfig, error) {
	cfg, err := loadUserSetupConfigFor(repoPath, projectID, projectAlias)
	if err != nil {
		return nil, err
	}
	return mergeRepoConfig(cfg, configPath, setupEnabled)
}

// Effective is the repo setup configuration a launch receives, resolved
// without running anything.
type Effective struct {
	// SecretWrapper is nil when no secrets are configured.
	SecretWrapper []string
	Env           map[string]string
	Setup         []string
}

// ResolveEffective resolves the configuration the daemon applies to a launch
// in repoPath, reading user configuration from userConfigPath rather than the
// default location, and the repository file at repoConfigPath (the server's
// repo_setup.config_path; empty means .bridgectl.yaml).
func ResolveEffective(userConfigPath, repoConfigPath, repoPath, projectID, projectAlias string) (Effective, error) {
	if repoConfigPath == "" {
		repoConfigPath = ".bridgectl.yaml"
	}
	cleanRepo, configPath, err := resolveConfigPath(repoPath, repoConfigPath)
	if err != nil {
		return Effective{}, err
	}
	cfg, err := loadUserSetupConfigFrom(userConfigPath, cleanRepo, projectID, projectAlias)
	if err != nil {
		return Effective{}, err
	}
	if cfg, err = mergeRepoConfig(cfg, configPath, true); err != nil {
		return Effective{}, err
	}
	return Effective{SecretWrapper: secretWrapperForConfig(cfg), Env: cfg.Env, Setup: cfg.Setup}, nil
}

// MergeEnv overlays configured variables on a base environment, as repo setup
// does before running.
func MergeEnv(base []string, extra map[string]string) []string {
	return mergeEnv(base, extra)
}

func mergeRepoConfig(cfg *fileConfig, configPath string, setupEnabled bool) (*fileConfig, error) {
	repoCfg, err := loadConfig(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if repoCfg != nil {
		if repoCfg.Version != 1 {
			return nil, fmt.Errorf("version must be 1")
		}
		cfg.apply(*repoCfg)
	}
	if !setupEnabled {
		// Bridge policy and project identity still apply when script execution
		// is disabled. Ignored setup fields must not block launch or reuse.
		cfg.Shell = ""
		cfg.Setup = nil
		cfg.Env = nil
		cfg.Timeout = ""
		cfg.Secrets = nil
	}
	if err := validateFileConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Fingerprint only hashes configuration; it does not run setup commands or
// expose their output. This lets resume reject stale secret configuration.
func (c *Coordinator) Fingerprint(repoPath string) (string, error) {
	return c.FingerprintProject(repoPath, "", "")
}

func (c *Coordinator) FingerprintProject(repoPath, projectID, projectAlias string) (string, error) {
	if c == nil || !c.opts.Enabled {
		return "disabled", nil
	}
	cleanRepo, configPath, err := resolveConfigPath(repoPath, c.opts.ConfigPath)
	if err != nil {
		return "", err
	}
	cfg, err := effectiveConfigFor(cleanRepo, configPath, projectID, projectAlias, c.opts.Enabled)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

// SecretWrapper returns only nonsecret command arguments. env-secrets fetches
// values on the agent execution host and injects them into its child process.
func (c *Coordinator) SecretWrapper(repoPath string) ([]string, error) {
	return c.SecretWrapperProject(repoPath, "", "")
}

func (c *Coordinator) SecretWrapperProject(repoPath, projectID, projectAlias string) ([]string, error) {
	if c == nil || !c.opts.Enabled {
		return nil, nil
	}
	cleanRepo, configPath, err := resolveConfigPath(repoPath, c.opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	cfg, err := effectiveConfigFor(cleanRepo, configPath, projectID, projectAlias, c.opts.Enabled)
	if err != nil {
		return nil, err
	}
	return secretWrapperForConfig(cfg), nil
}

func secretWrapperForConfig(cfg *fileConfig) []string {
	if cfg.Secrets == nil || cfg.Secrets.AWS == nil {
		return nil
	}
	aws := cfg.Secrets.AWS
	args := []string{"env-secrets", "aws"}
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

func (c *Coordinator) BridgeRequiredProject(repoPath, projectID, projectAlias string) (bool, error) {
	if c == nil {
		return false, nil
	}
	cleanRepo, configPath, err := resolveConfigPath(repoPath, c.opts.ConfigPath)
	if err != nil {
		return false, err
	}
	cfg, err := effectiveConfigFor(cleanRepo, configPath, projectID, projectAlias, c.opts.Enabled)
	if err != nil {
		return false, err
	}
	return cfg.Bridge.Required != nil && *cfg.Bridge.Required, nil
}

func (c *Coordinator) BridgeURLProject(repoPath, projectID, projectAlias string) (string, error) {
	if c == nil {
		return "", nil
	}
	cleanRepo, configPath, err := resolveConfigPath(repoPath, c.opts.ConfigPath)
	if err != nil {
		return "", err
	}
	cfg, err := effectiveConfigFor(cleanRepo, configPath, projectID, projectAlias, c.opts.Enabled)
	if err != nil {
		return "", err
	}
	return cfg.Bridge.URL, nil
}

func loadConfig(path string) (*fileConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	cfg := &fileConfig{}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return cfg, nil
}

func validateFileConfig(cfg *fileConfig) error {
	if cfg.Version != 1 {
		return fmt.Errorf("version must be 1")
	}
	if cfg.Shell == "" {
		cfg.Shell = "bash"
	}
	switch cfg.Shell {
	case "bash", "sh":
	default:
		return fmt.Errorf("unsupported shell %q", cfg.Shell)
	}
	for i, line := range cfg.Setup {
		if strings.TrimSpace(line) == "" {
			return fmt.Errorf("setup[%d] must not be empty", i)
		}
	}
	for key := range cfg.Env {
		if !validEnvKey(key) {
			return fmt.Errorf("env key %q is invalid", key)
		}
	}
	if cfg.Secrets != nil && cfg.Secrets.AWS != nil {
		if len(cfg.Secrets.AWS.Names) == 0 {
			return fmt.Errorf("secrets.aws.names must contain at least one secret name")
		}
		for _, name := range cfg.Secrets.AWS.Names {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("secrets.aws.names must not contain empty names")
			}
		}
	}
	return nil
}

func resolveConfigPath(repoPath, configPath string) (string, string, error) {
	if filepath.IsAbs(configPath) {
		return "", "", fmt.Errorf("%w: config_path must be relative", ErrSetupFailed)
	}
	repoAbs, err := filepath.Abs(repoPath)
	if err != nil {
		return "", "", fmt.Errorf("%w: resolve repo path: %v", ErrSetupFailed, err)
	}
	repoReal, err := filepath.EvalSymlinks(repoAbs)
	if err != nil {
		repoReal = filepath.Clean(repoAbs)
	}
	candidate := filepath.Join(repoReal, configPath)
	cleanCandidate := filepath.Clean(candidate)
	rel, err := filepath.Rel(repoReal, cleanCandidate)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", "", fmt.Errorf("%w: config path escapes repo root", ErrSetupFailed)
	}
	root := repositoryRoot(repoReal)
	for current := repoReal; ; current = filepath.Dir(current) {
		path := filepath.Join(current, configPath)
		if _, err := os.Stat(path); err == nil {
			return repoReal, path, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return repoReal, path, nil
		}
		if current == root {
			break
		}
	}
	return repoReal, cleanCandidate, nil
}

func repositoryRoot(path string) string {
	for current := path; ; current = filepath.Dir(current) {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			return current
		}
		if filepath.Dir(current) == current {
			return path
		}
	}
}

func effectiveTimeout(raw string, def, max time.Duration) (time.Duration, error) {
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("timeout: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("timeout must be > 0")
	}
	if d > max {
		return 0, fmt.Errorf("timeout %s exceeds max_timeout %s", d, max)
	}
	return d, nil
}

func setupScript(lines []string) string {
	var b strings.Builder
	b.WriteString("set -e\n")
	for i, line := range lines {
		fmt.Fprintf(&b, "printf '%s%d\\n' >&2\n", stepMarker, i)
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteString("printf '\\n")
	b.WriteString(envMarker)
	b.WriteString("\\n'\n")
	b.WriteString("env -0\n")
	return b.String()
}

type boundedOutput struct {
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - b.buffer.Len()
	if n > remaining {
		b.truncated = true
	}
	if remaining > 0 {
		if n < remaining {
			remaining = n
		}
		_, _ = b.buffer.Write(p[:remaining])
	}
	return n, nil
}

func failedStep(out []byte) string {
	idx := bytes.LastIndex(out, []byte(stepMarker))
	if idx < 0 {
		return ""
	}
	raw := out[idx+len(stepMarker):]
	end := bytes.IndexByte(raw, '\n')
	if end < 0 {
		return ""
	}
	step, err := strconv.Atoi(string(raw[:end]))
	if err != nil || step < 0 {
		return ""
	}
	return fmt.Sprintf(" at setup[%d]", step)
}

func parseCapturedEnv(out []byte) ([]string, error) {
	marker := []byte("\n" + envMarker + "\n")
	idx := bytes.LastIndex(out, marker)
	if idx < 0 {
		return nil, fmt.Errorf("environment marker missing from setup output")
	}
	raw := out[idx+len(marker):]
	parts := bytes.Split(raw, []byte{0})
	env := make([]string, 0, len(parts))
	for _, part := range parts {
		if len(part) == 0 {
			continue
		}
		if !bytes.Contains(part, []byte("=")) {
			continue
		}
		env = append(env, string(part))
	}
	return env, nil
}

func mergeEnv(base []string, extra map[string]string) []string {
	out := append([]string(nil), base...)
	for key, value := range extra {
		out = setEnv(out, key, value)
	}
	return out
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	item := prefix + value
	for i, existing := range env {
		if strings.HasPrefix(existing, prefix) {
			env[i] = item
			return env
		}
	}
	return append(env, item)
}

func validEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		if i == 0 {
			if r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') {
				return false
			}
			continue
		}
		if r != '_' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func defaultRedact(s string) string {
	for _, key := range []string{"TOKEN", "SECRET", "PASSWORD", "API_KEY"} {
		s = redactAssignments(s, key)
	}
	return s
}

func redactAssignments(s, contains string) string {
	fields := strings.Fields(s)
	for i, field := range fields {
		key, _, ok := strings.Cut(field, "=")
		if ok && strings.Contains(strings.ToUpper(key), contains) {
			fields[i] = key + "=" + strconv.Quote("[REDACTED]")
		}
	}
	if len(fields) == 0 {
		return s
	}
	return strings.Join(fields, " ")
}
