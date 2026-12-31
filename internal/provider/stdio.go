package provider

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
)

// StdioConfig configures an interactive PTY-backed provider.
type StdioConfig struct {
	ProviderID            string
	PermissionPresetAgent string // reject unprotected mode for explicit presets
	Agent                 string // use the configured agent for unprotected-mode handling
	Binary                string
	DefaultArgs           []string
	StartupTimeout        time.Duration
	StopGrace             time.Duration
	StartupProbe          string
	PromptPattern         string
	RequiredEnv           []string
	StreamJSON            bool // if true, the provider uses stream-JSON mode (no PTY)
	StripANSI             bool // if true, ANSI escape codes are stripped from PTY output
	// ProviderRoot is an optional absolute path used as the base for resolving
	// relative Binary and DefaultArgs paths. When empty, relative paths are
	// resolved against the daemon working directory (legacy behaviour).
	ProviderRoot string
	// InteractionCapabilities declares what this provider configuration can
	// authoritatively report about interaction state (see
	// bridge.InteractionCapableProvider). The zero value (all false) is
	// correct for any provider that has no wired structured signal:
	// Supervisor then only ever reports InteractionUnknown for it, never a
	// guess.
	InteractionCapabilities bridge.InteractionCapabilities
}

// StdioProvider defines how to launch and validate one interactive CLI.
type StdioProvider struct {
	cfg            StdioConfig
	promptRe       *regexp.Regexp
	mu             sync.RWMutex
	unavailableErr error
}

// SetUnavailable persists a startup-time error so that Health() reports the
// provider as unavailable until the process restarts. Used by the daemon to
// propagate startup-probe failures into the runtime health state.
func (p *StdioProvider) SetUnavailable(err error) {
	p.mu.Lock()
	p.unavailableErr = err
	p.mu.Unlock()
}

func NewStdioProvider(cfg StdioConfig) *StdioProvider {
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 45 * time.Second
	}
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = 10 * time.Second
	}
	if cfg.StartupProbe == "" {
		cfg.StartupProbe = "prompt"
	}
	p := &StdioProvider{cfg: cfg}
	if cfg.PromptPattern != "" {
		p.promptRe = regexp.MustCompile(cfg.PromptPattern)
	}
	return p
}

func (p *StdioProvider) ID() string                    { return p.cfg.ProviderID }
func (p *StdioProvider) Binary() string                { return p.cfg.Binary }
func (p *StdioProvider) PromptPattern() *regexp.Regexp { return p.promptRe }
func (p *StdioProvider) StartupTimeout() time.Duration { return p.cfg.StartupTimeout }
func (p *StdioProvider) StopGrace() time.Duration      { return p.cfg.StopGrace }

// IsStreamJSON implements bridge.StreamJSONProvider. It returns true when the
// provider is configured with StreamJSON: true (i.e. it emits JSONL on stdout
// instead of raw PTY bytes).
func (p *StdioProvider) IsStreamJSON() bool { return p.cfg.StreamJSON }

// IsStripANSI implements bridge.StripANSIProvider. It returns true when the
// provider is configured with StripANSI: true so the supervisor strips ANSI
// escape codes from PTY output before forwarding to clients.
func (p *StdioProvider) IsStripANSI() bool { return p.cfg.StripANSI }

// InteractionCapabilities implements bridge.InteractionCapableProvider. It
// returns the zero value (every field false) for any configuration that
// does not explicitly set InteractionCapabilities, which is the correct,
// honest report for a provider with no wired structured signal.
func (p *StdioProvider) InteractionCapabilities() bridge.InteractionCapabilities {
	return p.cfg.InteractionCapabilities
}

func (p *StdioProvider) BuildCommand(ctx context.Context, cfg bridge.SessionConfig) (*exec.Cmd, error) {
	binPath, err := resolveBinaryPath(p.cfg.Binary, p.cfg.ProviderRoot)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve binary %q: %v", bridge.ErrProviderUnavailable, p.cfg.Binary, err)
	}
	args, err := p.commandArgs()
	if err != nil {
		return nil, fmt.Errorf("%w: resolve args for %q: %v", bridge.ErrProviderUnavailable, p.cfg.ProviderID, err)
	}
	for key, value := range cfg.Options {
		if strings.HasPrefix(key, "arg:") {
			args = append(args, value)
		}
	}
	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Dir = cfg.RepoPath
	if cfg.Env != nil {
		cmd.Env = append([]string(nil), cfg.Env...)
	} else {
		cmd.Env = FilterEnv(os.Environ())
	}
	suppressAgentUpdates(cmd, p.configuredAgent())
	return cmd, nil
}

// Managed launches and their startup probes must never compete with
// bridgectl update agents. Keep these settings local to the child process.
func suppressAgentUpdates(cmd *exec.Cmd, agent string) {
	// Explicit session environments may bypass FilterEnv. A nested daemon
	// launched by a provider must not inherit the desktop's review opt-in.
	cmd.Env = slices.DeleteFunc(slices.Clone(cmd.Env), daemonReviewSetting)
	switch agent {
	case "claude", "claude-chat":
		cmd.Env = setEnvValue(cmd.Env, "DISABLE_AUTOUPDATER", "1")
	case "opencode", "opencode-server":
		cmd.Env = setEnvValue(cmd.Env, "OPENCODE_DISABLE_AUTOUPDATE", "1")
	case "codex", "codex-app-server":
		// Last override wins. Keep the executable and any Node launcher
		// intact and leave positional text after -- untouched. The relay
		// forwards -c overrides to the companion and direct app-server.
		at := len(cmd.Args)
		prefix := codexLauncherPrefix(cmd)
		if separator := slices.Index(cmd.Args[prefix:], "--"); separator >= 0 {
			at = prefix + separator
		}
		cmd.Args = slices.Insert(cmd.Args, at, "-c", "check_for_update_on_startup=false")
	}
}

func (p *StdioProvider) validatePresetMode() error {
	if p.cfg.PermissionPresetAgent != "" {
		enabled, err := parseProviderUnprotectedMode(p.cfg.PermissionPresetAgent, os.LookupEnv)
		if err != nil {
			return err
		}
		if enabled {
			return fmt.Errorf("permission preset cannot be used with %s", providerUnprotectedModes[p.cfg.PermissionPresetAgent].envVar)
		}
	}
	return nil
}

func (p *StdioProvider) commandArgs() ([]string, error) {
	if err := p.validatePresetMode(); err != nil {
		return nil, err
	}
	if p.cfg.PermissionPresetAgent != "" {
		return resolveCommandArgs(p.cfg.DefaultArgs, p.cfg.ProviderRoot)
	}
	return commandArgsForProvider(p.configuredAgent(), p.cfg.DefaultArgs, p.cfg.ProviderRoot)
}

func (p *StdioProvider) configuredAgent() string {
	if p.cfg.Agent != "" {
		return p.cfg.Agent
	}
	return p.cfg.ProviderID
}

func (p *StdioProvider) ValidateStartup(ctx context.Context) error {
	return p.validateStartupWithEnv(ctx, filterEnv(os.Environ()))
}

func (p *StdioProvider) validateStartupWithEnv(ctx context.Context, env []string) error {
	for _, envName := range p.cfg.RequiredEnv {
		if strings.TrimSpace(envValue(env, envName)) == "" {
			return fmt.Errorf("provider %q requires env var %q", p.cfg.ProviderID, envName)
		}
	}
	if p.promptRe == nil {
		if p.cfg.StartupProbe == "prompt" {
			return nil
		}
	}
	switch p.cfg.StartupProbe {
	case "none":
		return nil
	case "output":
		return p.validateStartupOutput(ctx, env)
	case "prompt":
		return p.validateStartupPrompt(ctx, env)
	default:
		return fmt.Errorf("provider %q has unsupported startup probe %q", p.cfg.ProviderID, p.cfg.StartupProbe)
	}
}

func (p *StdioProvider) Version(ctx context.Context) (string, error) {
	path, err := resolveBinaryPath(p.cfg.Binary, p.cfg.ProviderRoot)
	if err != nil {
		return "", fmt.Errorf("binary %q not found: %w", p.cfg.Binary, err)
	}
	cmd := exec.CommandContext(ctx, path, "--version")
	// Use a minimal environment for version probes. Passing auth tokens (e.g.
	// CLAUDE_CODE_OAUTH_TOKEN) causes some provider binaries to make network
	// round-trips to validate credentials before printing their version, which
	// can exceed the startup timeout.
	cmd.Env = versionProbeEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("version check: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (p *StdioProvider) Health(ctx context.Context) error {
	return p.HealthWithEnv(ctx, FilterEnv(os.Environ()))
}

func (p *StdioProvider) HealthWithEnv(ctx context.Context, env []string) error {
	p.mu.RLock()
	unavailErr := p.unavailableErr
	p.mu.RUnlock()
	if unavailErr != nil {
		return unavailErr
	}
	if err := p.validatePresetMode(); err != nil {
		return err
	}
	if err := validateProviderUnprotectedEnv(p.configuredAgent(), env); err != nil {
		return err
	}
	path, err := resolveBinaryPath(p.cfg.Binary, p.cfg.ProviderRoot)
	if err != nil {
		return fmt.Errorf("binary %q not found: %w", p.cfg.Binary, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat %q: %w", path, err)
	}
	if info.Mode()&0o111 == 0 {
		return fmt.Errorf("binary %q is not executable", path)
	}
	for _, envName := range p.cfg.RequiredEnv {
		if strings.TrimSpace(envValue(env, envName)) == "" {
			return fmt.Errorf("required env var %s not set", envName)
		}
	}
	return nil
}

// absRoot returns root as an absolute path. If root is already absolute it is
// returned unchanged. If root is relative it is made absolute relative to the
// process working directory. This ensures that binary and arg paths joined
// against root do not accidentally resolve relative to cmd.Dir (the session
// repo path) when the process working directory differs.
func absRoot(root string) (string, error) {
	if filepath.IsAbs(root) {
		return root, nil
	}
	return filepath.Abs(root)
}

// resolveBinaryPath resolves a provider binary to an absolute path. When root
// is non-empty and binary is a relative path containing a slash, binary is
// resolved relative to root instead of the process working directory.
func resolveBinaryPath(binary, root string) (string, error) {
	if strings.Contains(binary, "/") {
		if filepath.IsAbs(binary) {
			return binary, nil
		}
		if root != "" {
			absR, err := absRoot(root)
			if err != nil {
				return "", fmt.Errorf("absolutize provider root: %w", err)
			}
			return filepath.Join(absR, binary), nil
		}
		return filepath.Abs(binary)
	}
	return exec.LookPath(binary)
}

// resolveCommandArgs converts standalone relative path arguments to absolute
// paths. Only bare path arguments (e.g. "./foo" or "../foo") are rewritten;
// command names resolved via PATH and embedded flag values (e.g.
// "--config=./foo") are left unchanged. When root is non-empty, relative paths
// are resolved against root instead of the process working directory.
func resolveCommandArgs(args []string, root string) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}

	resolved := append([]string(nil), args...)
	for i, arg := range resolved {
		if !isStandaloneRelativePathArg(arg) {
			continue
		}
		var abs string
		var err error
		if root != "" {
			absR, err := absRoot(root)
			if err != nil {
				return nil, fmt.Errorf("absolutize provider root: %w", err)
			}
			abs = filepath.Join(absR, arg)
		} else {
			abs, err = filepath.Abs(arg)
			if err != nil {
				return nil, err
			}
		}
		resolved[i] = abs
	}
	return resolved, nil
}

func isStandaloneRelativePathArg(arg string) bool {
	if arg == "." || arg == ".." {
		return true
	}
	return strings.HasPrefix(arg, "./") || strings.HasPrefix(arg, "../")
}

type unprotectedModeConfig struct {
	envVar string
	args   []string
}

var providerUnprotectedModes = map[string]unprotectedModeConfig{
	"codex": {
		envVar: "BRIDGE_CODEX_UNPROTECTED",
		args:   []string{"--dangerously-bypass-approvals-and-sandbox"},
	},
	"claude": {
		envVar: "BRIDGE_CLAUDE_UNPROTECTED",
		args:   []string{"--dangerously-skip-permissions"},
	},
	"opencode": {
		envVar: "BRIDGE_OPENCODE_UNPROTECTED",
		args:   []string{"--auto"},
	},
	"gemini": {
		envVar: "BRIDGE_GEMINI_UNPROTECTED",
		args:   []string{"--yolo"},
	},
}

func commandArgsForProvider(providerID string, args []string, root string) ([]string, error) {
	resolved, err := resolveCommandArgs(args, root)
	if err != nil {
		return nil, err
	}

	mode, ok := providerUnprotectedModes[providerID]
	if !ok {
		return resolved, nil
	}

	enabled, err := parseProviderUnprotectedMode(providerID, os.LookupEnv)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return resolved, nil
	}
	return append(resolved, mode.args...), nil
}

func validateProviderUnprotectedEnv(providerID string, env []string) error {
	_, err := parseProviderUnprotectedMode(providerID, func(key string) (string, bool) {
		value := envValue(env, key)
		return value, strings.TrimSpace(value) != ""
	})
	return err
}

func parseProviderUnprotectedMode(providerID string, lookup func(string) (string, bool)) (bool, error) {
	mode, ok := providerUnprotectedModes[providerID]
	if !ok {
		return false, nil
	}
	raw, ok := lookup(mode.envVar)
	if !ok || strings.TrimSpace(raw) == "" {
		return false, nil
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", mode.envVar, err)
	}
	return enabled, nil
}

// versionProbeEnv returns a minimal environment for --version checks.
// It deliberately excludes auth tokens and API keys so that provider binaries
// that make network calls when credentials are present (e.g. token validation)
// do not time out during the startup version probe.
func versionProbeEnv() []string {
	// Use the parent PATH when set; fall back to a safe minimal default so
	// that binaries can still locate their dynamic linker and helpers.
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	env := []string{
		"PATH=" + path,
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
	}
	// Only set HOME when non-empty; leaving it unset lets the OS fall back to
	// the passwd database, which is preferable to forcing an empty value that
	// can confuse CLIs expecting a writable home directory.
	if home := os.Getenv("HOME"); home != "" {
		env = append(env, "HOME="+home)
	} else if home, err := os.UserHomeDir(); err == nil {
		env = append(env, "HOME="+home)
	}
	// Preserve NO_COLOR and temp-dir hints if set.
	for _, key := range []string{"NO_COLOR", "TMPDIR", "TMP", "TEMP"} {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	return env
}

func daemonReviewSetting(entry string) bool {
	key, _, _ := strings.Cut(entry, "=")
	switch key {
	case "BRIDGECTL_VERIFIED_CODEX_APPROVALS", "BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "BRIDGECTL_CLAUDE_EXACT_APPROVALS":
		return true
	}
	return false
}

// FilterEnv returns a filtered environment excluding sensitive variables and
// variables that interfere with subprocess behaviour.
func FilterEnv(env []string) []string {
	blocked := map[string]bool{
		"AWS_SECRET_ACCESS_KEY": true,
		"AWS_SESSION_TOKEN":     true,
		"SLACK_BOT_TOKEN":       true,
		"SLACK_SIGNING_SECRET":  true,
		"DISCORD_TOKEN":         true,
		"CLAUDECODE":            true,
		// Machine-enrollment credentials are scoped to `bridgectl login`.
		"BRIDGECTL_CLIENT_SECRET": true,
		"BRIDGECTL_ENROLL_KEY":    true,
	}
	filtered := make([]string, 0, len(env))
	for _, e := range env {
		key, _, ok := strings.Cut(e, "=")
		if ok && (blocked[key] || daemonReviewSetting(e)) {
			continue
		}
		filtered = append(filtered, e)
	}
	if !hasEnvKey(filtered, "TERM") {
		filtered = append(filtered, "TERM=xterm-256color")
	}
	if !hasEnvKey(filtered, "COLORTERM") {
		filtered = append(filtered, "COLORTERM=truecolor")
	}
	return filtered
}

func filterEnv(env []string) []string {
	return FilterEnv(env)
}

func envValue(env []string, key string) string {
	prefix := key + "="
	value := ""
	for _, item := range env {
		if strings.HasPrefix(item, prefix) {
			value = strings.TrimPrefix(item, prefix)
		}
	}
	return value
}

func hasEnvKey(env []string, key string) bool {
	for _, e := range env {
		k, _, ok := strings.Cut(e, "=")
		if ok && k == key {
			return true
		}
	}
	return false
}

// VersionProbeEnv returns the minimal, credential-free environment used for
// provider --version checks, so probes never trigger credential validation.
func VersionProbeEnv() []string {
	return versionProbeEnv()
}
