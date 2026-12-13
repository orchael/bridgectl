package bridge

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// SecretLoadFailureMarker is included in StartSession failures that are safe
// for the CLI to offer a one-launch retry without configured secret sources.
const SecretLoadFailureMarker = "configured secrets could not be loaded"

// ResolveSecretWrapper finds the wrapper on the execution host's PATH before
// repository setup. Credential-bearing wrappers may not run from the repo.
func ResolveSecretWrapper(wrapper, env []string, workDir string) ([]string, error) {
	if len(wrapper) == 0 {
		return nil, nil
	}
	name := wrapper[0]
	pathValue := ""
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "PATH="); ok {
			pathValue = value
		}
	}
	paths := []string{name}
	if !filepath.IsAbs(name) && !strings.ContainsRune(name, os.PathSeparator) {
		paths = nil
		for _, root := range filepath.SplitList(pathValue) {
			if !filepath.IsAbs(root) {
				continue
			}
			paths = append(paths, filepath.Join(root, name))
		}
	} else if !filepath.IsAbs(name) {
		return nil, fmt.Errorf("%w: secret wrapper path must be absolute or on the host PATH", exec.ErrNotFound)
	}
	for _, path := range paths {
		candidates := []string{path}
		if runtime.GOOS == "windows" && filepath.Ext(path) == "" {
			candidates = append(candidates, path+".exe")
		}
		for _, candidate := range candidates {
			info, err := os.Stat(candidate)
			if err != nil || !info.Mode().IsRegular() || runtime.GOOS != "windows" && info.Mode()&0111 == 0 {
				continue
			}
			resolved, err := filepath.EvalSymlinks(candidate)
			if err != nil {
				continue
			}
			if untrustedWrapperPath(resolved, workDir) {
				continue
			}
			return append([]string{resolved}, wrapper[1:]...), nil
		}
	}
	return nil, fmt.Errorf("%w: %s is not a trusted executable on the host PATH", exec.ErrNotFound, name)
}

func wrapperRepoRoot(workDir string) (string, bool) {
	for dir := workDir; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, true
		}
		if filepath.Dir(dir) == dir {
			return workDir, false
		}
	}
}

// untrustedWrapperPath reports whether path, which callers have already
// resolved with filepath.EvalSymlinks, lies inside the session's repository
// (or working directory). workDir and home are resolved too, so a symlinked
// spelling of the repository (e.g. /tmp vs /private/tmp on macOS) cannot hide
// a repository-provided wrapper.
func untrustedWrapperPath(path, workDir string) bool {
	if workDir == "" {
		return false
	}
	root, isRepo := wrapperRepoRoot(canonicalSessionDirectory(workDir))
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return false
	}
	if !isRepo {
		home, err := os.UserHomeDir()
		if err == nil {
			userBin := canonicalSessionDirectory(filepath.Join(home, ".local", "bin"))
			binRel, err := filepath.Rel(userBin, path)
			if err == nil && binRel != ".." && !strings.HasPrefix(binRel, ".."+string(os.PathSeparator)) {
				return false
			}
		}
	}
	return true
}

// SecretProcessEnv gives env-secrets the execution host's AWS identity when
// that identity is provided through environment variables. The fetched secret
// values are still injected only into this session's child process.
func SecretProcessEnv(childEnv, hostEnv []string, workDir ...string) []string {
	allowed := map[string]bool{
		"AWS_ACCESS_KEY_ID": true, "AWS_SECRET_ACCESS_KEY": true,
		"AWS_SESSION_TOKEN": true, "AWS_SECURITY_TOKEN": true,
		"AWS_PROFILE": true, "AWS_REGION": true, "AWS_DEFAULT_REGION": true,
		"AWS_SHARED_CREDENTIALS_FILE": true, "AWS_CONFIG_FILE": true,
		"AWS_WEB_IDENTITY_TOKEN_FILE": true, "AWS_ROLE_ARN": true,
		"AWS_ROLE_SESSION_NAME":                  true,
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": true,
		"AWS_CONTAINER_CREDENTIALS_FULL_URI":     true,
		"AWS_CONTAINER_AUTHORIZATION_TOKEN":      true,
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": true,
		"AWS_EC2_METADATA_DISABLED":              true,
	}
	result := make([]string, 0, len(childEnv)+len(hostEnv))
	for _, entry := range childEnv {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "PATH" || key == "HOME" || strings.HasPrefix(key, "AWS_") || unsafeWrapperEnvKey(key) {
			continue
		}
		result = append(result, entry)
	}
	for _, entry := range hostEnv {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || !allowed[key] && key != "PATH" && key != "HOME" {
			continue
		}
		if key == "PATH" && len(workDir) > 0 {
			entry = "PATH=" + trustedWrapperPath(strings.TrimPrefix(entry, "PATH="), workDir[0])
		}
		prefix := key + "="
		found := false
		for i, current := range result {
			if strings.HasPrefix(current, prefix) {
				result[i] = entry
				found = true
				break
			}
		}
		if !found {
			result = append(result, entry)
		}
	}
	return result
}

func trustedWrapperPath(pathValue, workDir string) string {
	var trusted []string
	for _, dir := range filepath.SplitList(pathValue) {
		if !filepath.IsAbs(dir) {
			continue
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		if untrustedWrapperPath(resolved, workDir) {
			continue
		}
		trusted = append(trusted, resolved)
	}
	return strings.Join(trusted, string(os.PathListSeparator))
}

func unsafeWrapperEnvKey(key string) bool {
	if strings.HasPrefix(key, "LD_") || strings.HasPrefix(key, "DYLD_") {
		return true
	}
	switch key {
	case "BASH_ENV", "ENV", "GODEBUG", "GOTOOLCHAIN", "NODE_OPTIONS", "PYTHONPATH", "RUBYOPT":
		return true
	}
	return false
}

// Provider describes an interactive PTY-backed CLI provider.
type Provider interface {
	ID() string
	Binary() string
	PromptPattern() *regexp.Regexp
	StartupTimeout() time.Duration
	StopGrace() time.Duration
	BuildCommand(ctx context.Context, cfg SessionConfig) (*exec.Cmd, error)
	ValidateStartup(ctx context.Context) error
	Health(ctx context.Context) error
	Version(ctx context.Context) (string, error)
}

// EnvHealthProvider is implemented by providers that can evaluate runtime
// availability against a prepared session environment.
type EnvHealthProvider interface {
	HealthWithEnv(ctx context.Context, env []string) error
}

// RepoSetupRunner prepares a repository-specific environment before provider
// selection and launch.
type RepoSetupRunner interface {
	Prepare(ctx context.Context, repoPath string, baseEnv []string) ([]string, error)
}

// RepoSetupFingerprinter detects changed launch setup without rerunning scripts
// when a caller resumes an existing session.
type RepoSetupFingerprinter interface {
	Fingerprint(repoPath string) (string, error)
}

type RepoSecretWrapper interface {
	SecretWrapper(repoPath string) ([]string, error)
}

// RepoProjectSetup lets a coordinator select project-specific user settings
// when multiple named projects share a directory or Git remote.
type RepoProjectSetup interface {
	PrepareProject(ctx context.Context, repoPath, projectID, projectAlias string, baseEnv []string) ([]string, error)
	FingerprintProject(repoPath, projectID, projectAlias string) (string, error)
	SecretWrapperProject(repoPath, projectID, projectAlias string) ([]string, error)
}

// RepoSetupSnapshot keeps one validated configuration for policy, setup,
// secret wrapping and reuse identity throughout a single launch.
type RepoSetupSnapshot interface {
	Fingerprint() string
	Prepare(ctx context.Context, baseEnv []string) ([]string, error)
	SecretWrapper() []string
	BridgeRequired() bool
	BridgeURL() string
}

type RepoProjectSnapshotter interface {
	SnapshotProject(repoPath, projectID, projectAlias string) (RepoSetupSnapshot, error)
}

// SessionConfig holds configuration for starting a new provider session.
type SessionConfig struct {
	ProjectID         string
	ProjectAlias      string
	SessionID         string
	RepoPath          string
	Options           map[string]string
	Env               []string
	SetupFingerprint  string
	launchFingerprint string            // digest of caller options and environment before setup
	SetupSnapshot     RepoSetupSnapshot // transient; never stored with session metadata
	CheckBridgeReady  func() error      // transient execution-host readiness check
	SecretWrapped     bool
	SecretWrapper     []string // transient execution-host arguments; never secret values
	SkipSecrets       bool     // one-launch user-approved bypass for configured secret sources
	// Fallbacks is an ordered list of provider IDs to try if the primary
	// provider (Options["provider"]) is unavailable. At most 2 entries are
	// meaningful; extras are silently ignored.
	Fallbacks   []string
	InitialCols uint32
	InitialRows uint32
}

// SessionState represents the lifecycle state of a session.
type SessionState int

const (
	SessionStateStarting SessionState = iota + 1
	SessionStateRunning
	SessionStateAttached
	SessionStateStopping
	SessionStateStopped
	SessionStateFailed
)

// SessionInfo holds metadata about a running session.
type SessionInfo struct {
	SessionID        string
	ProjectID        string
	Provider         string
	RepoPath         string
	State            SessionState
	ProcessID        int
	CreatedAt        time.Time
	StoppedAt        time.Time
	Error            string
	Attached         bool
	AttachedClientID string
	Recovered        bool
	ExitRecorded     bool
	ExitCode         int
	OldestSeq        uint64
	LastSeq          uint64
	Cols             uint32
	Rows             uint32
	// ActiveWriterClientID is the client currently holding the writer slot.
	// Empty when no writer is attached.
	ActiveWriterClientID string
	// ObserverCount is the number of read-only observer clients currently attached.
	ObserverCount int
	// ActiveTurnID is a live provider identifier for request-bound interruption.
	// It is never persisted as a resumable turn after process restart.
	ActiveTurnID string `json:"-"`
	// Interaction is the session's current authoritative interaction state.
	// It is a distinct axis from State (runtime lifecycle) and is never
	// inferred from it; see interaction.go.
	Interaction Interaction
	// InteractionCapabilities is the reporting provider's declared
	// capability for Interaction, duplicated onto SessionInfo so consumers
	// (doctor, the control client, Bridge) don't need a separate provider
	// lookup to know how much to trust Interaction.
	InteractionCapabilities InteractionCapabilities
}

// ChunkType classifies an OutputChunk's content.
type ChunkType uint8

const (
	// ChunkTypeOutput is raw terminal/text output (default, zero value).
	ChunkTypeOutput ChunkType = 0
	// ChunkTypeThinking carries a thinking block from a stream-JSON provider.
	ChunkTypeThinking ChunkType = 1
	// ChunkTypeWriterClaimed is a control event broadcast when a client claims
	// the writer role. It is never appended to the replay buffer.
	ChunkTypeWriterClaimed ChunkType = 2
	// ChunkTypeWriterReleased is a control event broadcast when the writer
	// releases its role. It is never appended to the replay buffer.
	ChunkTypeWriterReleased ChunkType = 3
)

// OutputChunk is one retained output chunk from an agent session.
type OutputChunk struct {
	Cols      uint32 `json:",omitempty"`
	Rows      uint32 `json:",omitempty"`
	Seq       uint64
	Timestamp time.Time
	Payload   []byte
	Type      ChunkType // defaults to ChunkTypeOutput
}

// StreamJSONProvider is implemented by providers that emit structured JSONL
// (e.g. claude --output-format stream-json) instead of raw PTY bytes.
// These providers run without a PTY and have their stdout parsed for typed
// events (text, thinking).
type StreamJSONProvider interface {
	IsStreamJSON() bool
}

// StripANSIProvider is implemented by providers that should have ANSI escape
// codes stripped from their PTY output before forwarding to clients.
type StripANSIProvider interface {
	IsStripANSI() bool
}
