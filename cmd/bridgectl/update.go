package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/mod/semver"
	"gopkg.in/yaml.v3"

	"github.com/orchael/bridgectl/internal/config"
	"github.com/orchael/bridgectl/internal/localserver"
)

var updateVersionPattern = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?$`)

type updateConfig struct {
	Login  bool   `yaml:"login"`
	Doctor bool   `yaml:"doctor"`
	Bridge string `yaml:"bridge"`
}

func loadUpdateConfig(path string) (updateConfig, error) {
	cfg := updateConfig{Bridge: productionBridgeURL, Doctor: true}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return cfg, nil
	}
	var file struct {
		Version int       `yaml:"version"`
		Update  yaml.Node `yaml:"update"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if file.Version != 1 {
		return cfg, fmt.Errorf("%s: version must be 1", path)
	}
	if file.Update.Kind != 0 {
		updateData, err := yaml.Marshal(&file.Update)
		if err != nil {
			return cfg, err
		}
		decoder := yaml.NewDecoder(strings.NewReader(string(updateData)))
		decoder.KnownFields(true)
		if err := decoder.Decode(&cfg); err != nil {
			return cfg, fmt.Errorf("parse %s update: %w", path, err)
		}
	}
	if cfg.Bridge == "" {
		cfg.Bridge = productionBridgeURL
	}
	if _, err := bridgeURL(cfg.Bridge); err != nil {
		return cfg, fmt.Errorf("update bridge: %w", err)
	}
	return cfg, nil
}

func runUpdateCommand(ctx context.Context, cmd *cobra.Command, name string, args ...string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("%s is required: %w", name, err)
	}
	c := exec.CommandContext(ctx, path, args...)
	c.Stdin = cmd.InOrStdin()
	c.Stdout = cmd.OutOrStdout()
	c.Stderr = cmd.ErrOrStderr()
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return path, nil
}

func updateOutput(ctx context.Context, name string, args ...string) (string, error) {
	probe, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	command := exec.CommandContext(probe, name, args...)
	if name == "apt-cache" {
		command.Env = append(os.Environ(), "LC_ALL=C")
	}
	out, err := command.Output()
	return strings.TrimSpace(string(out)), err
}

func installedPackageManager(ctx context.Context) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	return packageManagerForBinary(ctx, resolved)
}

// packageManagerForBinary reports which package manager owns the
// symlink-resolved binary.
func packageManagerForBinary(ctx context.Context, resolved string) (string, error) {
	if _, err := exec.LookPath("dpkg-query"); err == nil {
		out, err := updateOutput(ctx, "dpkg-query", "-S", resolved)
		if err == nil && aptOwnsBinary(out) {
			return "apt", nil
		}
	}
	if _, err := exec.LookPath("brew"); err == nil {
		// The Caskroom path alone proves ownership. `brew list` is slower, and
		// its failures would misreport a cask install as unmanaged.
		prefix, err := updateOutput(ctx, "brew", "--prefix")
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
				err = fmt.Errorf("%w: %s", err, bytes.TrimSpace(exitErr.Stderr))
			}
			return "", fmt.Errorf("check whether Homebrew manages %s: brew --prefix: %w", resolved, err)
		}
		if brewOwnsBinary(prefix, resolved) {
			return "brew", nil
		}
	}
	return "", fmt.Errorf("this bridgectl binary is not managed by apt or Homebrew: %s", resolved)
}

func aptOwnsBinary(output string) bool {
	for _, line := range strings.Split(output, "\n") {
		pkg, _, ok := strings.Cut(line, ": ")
		if ok && (pkg == "bridgectl" || strings.HasPrefix(pkg, "bridgectl:")) {
			return true
		}
	}
	return false
}

// brewOwnsBinary reports whether binary lives in the bridgectl Caskroom under
// prefix. Callers pass a symlink-resolved binary, so the prefix is resolved
// too in case `brew --prefix` reports a path that goes through a symlink.
func brewOwnsBinary(prefix, binary string) bool {
	if prefix == "" {
		return false
	}
	for _, p := range []string{prefix, canonicalLaunchPath(prefix)} {
		if strings.HasPrefix(binary, filepath.Join(p, "Caskroom", "bridgectl")+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func newUpdateCmd() *cobra.Command {
	var versionFlag, configPath, bridgeFlag string
	var loginFlag, doctorFlag, forceFlag bool
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update the installed bridgectl package and restart the server on it",
		Long: `Update the installed bridgectl package, restart the server on the new
version, and run doctor.

update refuses to run while sessions are active, because restarting the server
ends them. Pass --force to update and restart anyway.

The server is restarted through whatever supervises it: the active systemd user
unit on Linux (bridge.service or bridgectl.service), the launch agent on macOS,
A server that no service owns is not restarted, because its original
settings cannot be reconstructed; update reports how to restart it by hand.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadUpdateConfig(configPath)
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("login") {
				cfg.Login = loginFlag
			}
			if cmd.Flags().Changed("doctor") {
				cfg.Doctor = doctorFlag
			}
			if cmd.Flags().Changed("bridge") {
				cfg.Bridge = bridgeFlag
			}
			origin, err := bridgeURL(cfg.Bridge)
			if err != nil {
				return err
			}
			cfg.Bridge = origin
			if versionFlag != "" && !updateVersionPattern.MatchString(versionFlag) {
				return fmt.Errorf("invalid version %q", versionFlag)
			}
			manager, err := installedPackageManager(cmd.Context())
			if err != nil {
				return err
			}
			plan, err := prepareUpdate(cmd, forceFlag)
			if err != nil {
				return err
			}
			defer plan.release()
			if err := updateSelfWithManager(cmd, manager, versionFlag); err != nil {
				return err
			}
			binary, err := packageBinary(cmd.Context(), manager)
			if err != nil {
				return err
			}
			if err := restartServerAfterUpdate(cmd, plan, binary, forceFlag); err != nil {
				return err
			}
			if cfg.Login {
				if enrollment, err := readEnrollmentMetadata(); err == nil && strings.TrimRight(enrollment.BridgeURL, "/") != strings.TrimRight(cfg.Bridge, "/") {
					return fmt.Errorf("already enrolled with %s; use bridgectl login %s --force to change Bridge", enrollment.BridgeURL, cfg.Bridge)
				}
				if _, err := runUpdateCommand(cmd.Context(), cmd, binary, "login", cfg.Bridge); err != nil {
					return fmt.Errorf("bridge login: %w", err)
				}
			}
			if cfg.Doctor {
				if _, err := runUpdateCommand(cmd.Context(), cmd, binary, "doctor"); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&versionFlag, "version", "", "package version to install (default: latest)")
	cmd.Flags().StringVar(&configPath, "config", ".bridgectl.yaml", "repository setup configuration file")
	cmd.Flags().BoolVar(&loginFlag, "login", false, "log into Bridge after updating")
	cmd.Flags().BoolVar(&doctorFlag, "doctor", true, "run doctor after updating (--doctor=false to skip)")
	cmd.Flags().BoolVar(&forceFlag, "force", false, "update and restart the server even when sessions are active (ends them)")
	cmd.Flags().StringVar(&bridgeFlag, "bridge", "", "Bridge HTTPS origin for login")
	cmd.AddCommand(newUpdateAgentsCmd())
	return cmd
}

func updateSelf(cmd *cobra.Command, requested string) error {
	if requested != "" && !updateVersionPattern.MatchString(requested) {
		return fmt.Errorf("invalid version %q", requested)
	}
	manager, err := installedPackageManager(cmd.Context())
	if err != nil {
		return err
	}
	return updateSelfWithManager(cmd, manager, requested)
}

func updateSelfWithManager(cmd *cobra.Command, manager, requested string) error {
	ctx := cmd.Context()
	switch manager {
	case "apt":
		privilege := ""
		if os.Geteuid() != 0 {
			privilege = "sudo"
		}
		run := func(name string, args ...string) error {
			if privilege != "" {
				args = append([]string{name}, args...)
				name = privilege
			}
			_, err := runUpdateCommand(ctx, cmd, name, args...)
			return err
		}
		if err := run("apt-get", "update"); err != nil {
			return err
		}
		policy, err := updateOutput(ctx, "apt-cache", "policy", "bridgectl")
		if err != nil {
			return err
		}
		installed, available := aptPolicyVersions(policy)
		candidate := strings.TrimPrefix(requested, "v")
		if candidate == "" {
			candidate = available
			if candidate == "" || candidate == "(none)" {
				return errors.New("no bridgectl candidate in configured apt repositories")
			}
		}
		if installed == candidate {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "bridgectl %s is already installed with apt.\n", installed)
			return nil
		}
		if requested == "" && installed != "" && installed != "(none)" {
			newer, err := aptVersionIsNewer(ctx, installed, candidate)
			if err != nil {
				return err
			}
			if newer {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "bridgectl %s is newer than the apt repository candidate %s; leaving it installed.\n", installed, candidate)
				return nil
			}
		}
		if requested != "" {
			out, err := updateOutput(ctx, "apt-cache", "madison", "bridgectl")
			if err != nil {
				return err
			}
			found := false
			for _, line := range strings.Split(out, "\n") {
				fields := strings.Split(line, "|")
				if len(fields) >= 2 && strings.TrimSpace(fields[1]) == candidate {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("bridgectl version %s is unavailable in configured apt repositories", candidate)
			}
		}
		installArgs := []string{"install", "-y"}
		if requested != "" {
			installArgs = append(installArgs, "--allow-downgrades")
		}
		installArgs = append(installArgs, "bridgectl="+candidate)
		if err := run("apt-get", installArgs...); err != nil {
			return err
		}
	case "brew":
		if _, err := runUpdateCommand(ctx, cmd, "brew", "update"); err != nil {
			return err
		}
		info, err := updateOutput(ctx, "brew", "info", "--json=v2", "--cask", "orchael/bridgectl/bridgectl")
		if err != nil {
			return err
		}
		installed, available, err := brewCaskVersions(info)
		if err != nil {
			return err
		}
		target := strings.TrimPrefix(requested, "v")
		if target == "" {
			target = available
		}
		if installed == target {
			if err := refreshLaunchAgentAfterBrew(cmd); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "bridgectl %s is already installed with Homebrew.\n", installed)
			return nil
		}
		if requested != "" {
			if err := checkLaunchAgentSupportsVersion(target); err != nil {
				return err
			}
			if err := keepLaunchAgentPlist(func() error { return installVersionedBrewCask(cmd, target) }); err != nil {
				return err
			}
			if err := refreshLaunchAgentAfterBrew(cmd); err != nil {
				return err
			}
			break
		}
		out, err := updateOutput(ctx, "brew", "outdated", "--cask", "--quiet", "bridgectl")
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || out == "" {
				return err
			}
		}
		if out == "" {
			if err := refreshLaunchAgentAfterBrew(cmd); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Homebrew reports bridgectl %s is current (tap version %s).\n", installed, available)
			return nil
		}
		if err := keepLaunchAgentPlist(func() error {
			_, err := runUpdateCommand(ctx, cmd, "brew", "upgrade", "--cask", "orchael/bridgectl/bridgectl")
			return err
		}); err != nil {
			return err
		}
		if err := refreshLaunchAgentAfterBrew(cmd); err != nil {
			return err
		}
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "bridgectl package updated with %s.\n", manager)
	return nil
}

func aptPolicyVersions(policy string) (installed, candidate string) {
	for _, line := range strings.Split(policy, "\n") {
		line = strings.TrimSpace(line)
		if value, ok := strings.CutPrefix(line, "Installed:"); ok {
			installed = strings.TrimSpace(value)
		}
		if value, ok := strings.CutPrefix(line, "Candidate:"); ok {
			candidate = strings.TrimSpace(value)
		}
	}
	return installed, candidate
}

func aptVersionIsNewer(ctx context.Context, installed, candidate string) (bool, error) {
	err := exec.CommandContext(ctx, "dpkg", "--compare-versions", installed, "gt", candidate).Run()
	if err == nil {
		return true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("compare installed and apt candidate versions: %w", err)
}

func brewCaskVersions(output string) (installed, available string, err error) {
	var info struct {
		Casks []struct {
			Version   string `json:"version"`
			Installed string `json:"installed"`
		} `json:"casks"`
	}
	if err := json.Unmarshal([]byte(output), &info); err != nil {
		return "", "", fmt.Errorf("parse Homebrew cask info: %w", err)
	}
	if len(info.Casks) != 1 || info.Casks[0].Version == "" || info.Casks[0].Installed == "" {
		return "", "", errors.New("homebrew did not report installed and available bridgectl cask versions")
	}
	return info.Casks[0].Installed, info.Casks[0].Version, nil
}

var launchAgentProgramPattern = regexp.MustCompile(`(?s)(<key>ProgramArguments</key>\s*<array>\s*<string>)([^<]*)(</string>)`)

var brewReleaseBaseURL = "https://github.com/orchael/bridgectl/releases/download"

func replaceLaunchAgentProgram(plist []byte, binary string) ([]byte, error) {
	match := launchAgentProgramPattern.FindSubmatchIndex(plist)
	if match == nil {
		return nil, errors.New("launch agent plist has no ProgramArguments binary")
	}
	var escaped bytes.Buffer
	if err := xml.EscapeText(&escaped, []byte(binary)); err != nil {
		return nil, err
	}
	updated := make([]byte, 0, len(plist)+escaped.Len())
	updated = append(updated, plist[:match[4]]...)
	updated = append(updated, escaped.Bytes()...)
	updated = append(updated, plist[match[5]:]...)
	return updated, nil
}

// launchAgentDirectMinVersion is the first release whose `server start`
// accepts --direct, which generated launch agents pass.
const launchAgentDirectMinVersion = "1.9.4"

// checkLaunchAgentSupportsVersion refuses a Homebrew downgrade to a release
// that cannot run the installed launch agent. The plist refresh keeps the
// agent's arguments, so an older binary would reject --direct and leave the
// server down after the restart.
func checkLaunchAgentSupportsVersion(target string) error {
	v := "v" + strings.TrimPrefix(target, "v")
	if !semver.IsValid(v) || semver.Compare(v, "v"+launchAgentDirectMinVersion) >= 0 {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	plist, err := os.ReadFile(launchAgentPlistPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !bytes.Contains(plist, []byte("<string>--direct</string>")) {
		return nil
	}
	return fmt.Errorf("bridgectl %s cannot run the installed launch agent, which starts the server with --direct (added in %s). Choose %s or newer, or remove the agent first with bridgectl server uninstall-agent", target, launchAgentDirectMinVersion, launchAgentDirectMinVersion)
}

// keepLaunchAgentPlist runs a Homebrew install and puts the launch agent plist
// back if the install removed it. The cask's `uninstall launchctl:` step also
// runs on upgrade, and it deletes the plist as well as booting the agent out.
// The plist is restored even when the install fails, so the user's settings
// survive.
func keepLaunchAgentPlist(install func() error) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	plistPath := launchAgentPlistPath(home)
	info, err := os.Lstat(plistPath)
	if errors.Is(err, os.ErrNotExist) {
		return install()
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("launch agent plist is not a regular file: %s", plistPath)
	}
	plist, err := os.ReadFile(plistPath)
	if err != nil {
		return err
	}
	installErr := install()
	if _, err := os.Lstat(plistPath); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(installErr, err)
	}
	if err := os.WriteFile(plistPath, plist, info.Mode().Perm()); err != nil {
		return errors.Join(installErr, fmt.Errorf("restore launch agent plist: %w", err))
	}
	return installErr
}

func refreshLaunchAgentAfterBrew(cmd *cobra.Command) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	plistPath := launchAgentPlistPath(home)
	info, err := os.Lstat(plistPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("launch agent plist is not a regular file: %s", plistPath)
	}
	// Resolve the cask's binary through the Homebrew prefix, not PATH, so a
	// different bridgectl earlier on PATH cannot stand in for the package.
	binary, err := packageBinary(cmd.Context(), "brew")
	if err != nil {
		return err
	}
	plist, err := os.ReadFile(plistPath)
	if err != nil {
		return err
	}
	updated, err := replaceLaunchAgentProgram(plist, binary)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(plistPath), ".bridgectl-plist-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(updated); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), plistPath); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Updated launch agent binary to %s.\n", binary)
	return nil
}

func installVersionedBrewCask(cmd *cobra.Command, v string) error {
	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		return fmt.Errorf("no Homebrew release archive for %s", arch)
	}
	archive := fmt.Sprintf("bridgectl_%s_darwin_%s.tar.gz", v, arch)
	base := strings.TrimRight(brewReleaseBaseURL, "/") + "/v" + v + "/"
	client := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, base+"checksums.txt", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("release v%s checksums: %s", v, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	sha := ""
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == archive && regexp.MustCompile(`^[a-fA-F0-9]{64}$`).MatchString(fields[0]) {
			sha = fields[0]
			break
		}
	}
	if sha == "" {
		return fmt.Errorf("release v%s has no checksum for %s", v, archive)
	}
	dir, err := os.MkdirTemp("", "bridgectl-cask-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "bridgectl.rb")
	content := fmt.Sprintf("cask \"bridgectl\" do\n  version \"%s\"\n  sha256 \"%s\"\n  url \"%s%s\"\n  name \"bridgectl\"\n  homepage \"https://github.com/orchael/bridgectl\"\n  binary \"bridgectl\"\nend\n", v, sha, base, archive)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	_, err = runUpdateCommand(cmd.Context(), cmd, "brew", "install", "--cask", "--force", path)
	return err
}

var agentPackages = map[string]string{"claude": "@anthropic-ai/claude-code", "codex": "@openai/codex", "opencode": "@opencode/cli"}

var agentBinaries = map[string]string{"@anthropic-ai/claude-code": "claude", "@openai/codex": "codex", "@opencode/cli": "opencode"}

var npmRegistryURL = "https://registry.npmjs.org"

const initialAgentRuntimeManifest = "{\n  \"name\": \"bridgectl-provider-runtime\",\n  \"private\": true,\n  \"version\": \"0.0.0\"\n}\n"

func copyRuntimeFile(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("runtime file is not regular: %s", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func removeLegacyOpenCodePackage(manifestPath string) error {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	var manifest map[string]json.RawMessage
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("parse provider runtime manifest: %w", err)
	}
	changed := false
	for _, section := range []string{"dependencies", "devDependencies", "optionalDependencies"} {
		if len(manifest[section]) == 0 {
			continue
		}
		var deps map[string]json.RawMessage
		if err := json.Unmarshal(manifest[section], &deps); err != nil {
			return fmt.Errorf("parse provider runtime %s: %w", section, err)
		}
		if _, exists := deps["opencode-ai"]; !exists {
			continue
		}
		delete(deps, "opencode-ai")
		manifest[section], err = json.Marshal(deps)
		if err != nil {
			return err
		}
		changed = true
	}
	if !changed {
		return nil
	}
	updated, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(manifestPath, append(updated, '\n'), 0o600)
}

func verifyStagedOpenCode(ctx context.Context, stage, expected string) error {
	output, err := stagedVersionOutput(ctx, stage, "opencode")
	if err != nil {
		return fmt.Errorf("run staged OpenCode --version: %w", err)
	}
	version := strings.TrimPrefix(strings.TrimPrefix(output, "opencode "), "v")
	if version != expected {
		return fmt.Errorf("staged OpenCode version %q, want %q", version, expected)
	}
	return nil
}

// verifyStagedClaude rejects an install whose postinstall did not run: its
// launcher exists but only prints an error.
func verifyStagedClaude(ctx context.Context, stage, expected string) error {
	output, err := stagedVersionOutput(ctx, stage, "claude")
	if err != nil {
		return fmt.Errorf("run staged Claude --version: %w", err)
	}
	version, _, _ := strings.Cut(output, " ")
	if version != expected {
		return fmt.Errorf("staged Claude version %q, want %q", version, expected)
	}
	return nil
}

// stagedVersionTimeout and stagedVersionWaitDelay bound a staged CLI's version
// check, which runs while the runtime update lock is held.
var (
	stagedVersionTimeout   = 30 * time.Second
	stagedVersionWaitDelay = 2 * time.Second
)

func stagedVersionOutput(ctx context.Context, stage, binary string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, stagedVersionTimeout)
	defer cancel()
	path := filepath.Join(stage, "node_modules", ".bin", binary)
	var command *exec.Cmd
	if runtime.GOOS == "windows" {
		command = exec.CommandContext(ctx, "cmd", "/c", path+".cmd", "--version")
	} else {
		command = exec.CommandContext(ctx, path, "--version")
	}
	command.Dir = stage
	// Do not wait for a descendant that keeps the output open.
	command.WaitDelay = stagedVersionWaitDelay
	// Keep only the start of the output, so a noisy launcher cannot grow memory.
	output := localserver.NewCappedBuffer(4 << 10)
	command.Stdout = output
	tree := localserver.NewProbeTree(command)
	err := command.Run()
	// Nothing the check started may outlive it: the stage is about to move.
	tree.Close()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("no answer within %s: %w", stagedVersionTimeout, ctx.Err())
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // The launcher itself exited successfully.
	}
	return strings.TrimSpace(output.String()), err
}

// stagedPackageVersion reads the version pnpm installed for pkg.
func stagedPackageVersion(stage, pkg string) (string, error) {
	data, err := os.ReadFile(filepath.Join(stage, "node_modules", filepath.FromSlash(pkg), "package.json"))
	if err != nil {
		return "", err
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return "", fmt.Errorf("parse %s package.json: %w", pkg, err)
	}
	return manifest.Version, nil
}

// runtimeHasPackage reports whether the staged manifest already lists pkg.
func runtimeHasPackage(manifestPath, pkg string) (bool, error) {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return false, err
	}
	var manifest struct {
		Dependencies map[string]json.RawMessage `json:"dependencies"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return false, fmt.Errorf("parse provider runtime manifest: %w", err)
	}
	_, ok := manifest.Dependencies[pkg]
	return ok, nil
}

// requestedVersion returns the version of pkg in "name@version" specs.
func requestedVersion(packages []string, pkg string) string {
	for _, spec := range packages {
		if version, ok := strings.CutPrefix(spec, pkg+"@"); ok {
			return version
		}
	}
	return ""
}

func installAgentPackages(cmd *cobra.Command, runtimeDir string, selected []string, packages []string) error {
	return withAgentRuntimeLock(cmd.Context(), runtimeDir, func(lockedDir string) error {
		if err := recoverAgentRuntime(lockedDir); err != nil {
			return err
		}
		return installAgentPackagesLocked(cmd, lockedDir, selected, packages)
	})
}

func installAgentPackagesLocked(cmd *cobra.Command, runtimeDir string, selected []string, packages []string) error {
	parent := filepath.Dir(runtimeDir)
	stage, err := os.MkdirTemp(parent, ".bridgectl-agents-stage-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	for _, name := range []string{"package.json", "pnpm-lock.yaml", "pnpm-workspace.yaml", ".nvmrc", ".npmrc", ".pnpmfile.cjs"} {
		src := filepath.Join(runtimeDir, name)
		if err := copyRuntimeFile(src, filepath.Join(stage, name)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if name != "package.json" {
					continue
				}
				entries, readErr := os.ReadDir(runtimeDir)
				if readErr != nil {
					return fmt.Errorf("inspect provider runtime: %w", readErr)
				}
				if len(entries) != 0 {
					return fmt.Errorf("provider runtime at %s has files but no package.json", runtimeDir)
				}
				if writeErr := os.WriteFile(filepath.Join(stage, name), []byte(initialAgentRuntimeManifest), 0o600); writeErr != nil {
					return fmt.Errorf("initialize provider runtime: %w", writeErr)
				}
				continue
			}
			return fmt.Errorf("stage %s: %w", name, err)
		}
	}
	for _, name := range selected {
		if name == "opencode" {
			if err := removeLegacyOpenCodePackage(filepath.Join(stage, "package.json")); err != nil {
				return err
			}
			break
		}
	}
	installArgs := []string{"pnpm", "add", "--save-exact", "--prod"}
	// Claude Code links its native executable in postinstall. The stage starts
	// without node_modules, so any update reinstalls an existing Claude too.
	claudePackage := agentPackages["claude"]
	hasClaude, err := runtimeHasPackage(filepath.Join(stage, "package.json"), claudePackage)
	if err != nil {
		return err
	}
	claudeVersion := requestedVersion(packages, claudePackage)
	if hasClaude || claudeVersion != "" {
		installArgs = append(installArgs, "--allow-build="+claudePackage)
	}
	for _, name := range selected {
		if name == "opencode" {
			// OpenCode v2 selects its native executable in postinstall.
			installArgs = append(installArgs, "--allow-build=@opencode/cli")
			break
		}
	}
	if _, err := os.Stat(filepath.Join(stage, "pnpm-workspace.yaml")); err == nil {
		installArgs = append(installArgs, "--workspace-root")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	installArgs = append(installArgs, packages...)
	c := exec.CommandContext(cmd.Context(), "corepack", installArgs...)
	c.Dir = stage
	c.Stdin, c.Stdout, c.Stderr = cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr()
	if err := c.Run(); err != nil {
		return fmt.Errorf("stage agents: %w", err)
	}
	for _, name := range selected {
		binary := agentBinaries[agentPackages[name]]
		path := filepath.Join(stage, "node_modules", ".bin", binary)
		if _, err := os.Stat(path); err != nil {
			if runtime.GOOS != "windows" {
				return fmt.Errorf("staged %s binary: %w", name, err)
			}
			if _, cmdErr := os.Stat(path + ".cmd"); cmdErr != nil {
				return fmt.Errorf("staged %s binary: %w", name, cmdErr)
			}
		}
		if name == "opencode" {
			expected := requestedVersion(packages, agentPackages[name])
			if expected == "" {
				return errors.New("missing requested OpenCode version")
			}
			if err := verifyStagedOpenCode(cmd.Context(), stage, expected); err != nil {
				return err
			}
		}
	}
	if hasClaude || claudeVersion != "" {
		if claudeVersion == "" {
			if claudeVersion, err = stagedPackageVersion(stage, claudePackage); err != nil {
				return fmt.Errorf("inspect reinstalled Claude: %w", err)
			}
		}
		if err := verifyStagedClaude(cmd.Context(), stage, claudeVersion); err != nil {
			return err
		}
	}
	return swapAgentRuntime(runtimeDir, stage)
}

func swapAgentRuntime(runtimeDir, stage string) error {
	backup, err := os.MkdirTemp(filepath.Dir(runtimeDir), ".bridgectl-agents-backup-")
	if err != nil {
		return err
	}
	txn := agentUpdateTransaction{Backup: backup, State: "in_progress", Had: map[string]bool{}}
	for _, name := range agentRuntimeItems {
		_, err := os.Lstat(filepath.Join(runtimeDir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			_ = os.RemoveAll(backup)
			return err
		}
		txn.Had[name] = err == nil
	}
	marker := agentUpdateMarker(runtimeDir)
	if err := atomicJSON(marker, txn); err != nil {
		_ = os.RemoveAll(backup)
		return err
	}
	rollback := func(cause error) error {
		return errors.Join(cause, recoverAgentRuntime(runtimeDir))
	}
	for _, name := range agentRuntimeItems {
		livePath, backupPath, stagePath := filepath.Join(runtimeDir, name), filepath.Join(backup, name), filepath.Join(stage, name)
		if txn.Had[name] {
			if err := os.Rename(livePath, backupPath); err != nil {
				return rollback(fmt.Errorf("replace provider runtime: %w", err))
			}
		}
		if name == "pnpm-workspace.yaml" {
			if _, err := os.Lstat(stagePath); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return rollback(fmt.Errorf("inspect staged provider workspace: %w", err))
			}
		}
		if err := os.Rename(stagePath, livePath); err != nil {
			return rollback(fmt.Errorf("replace provider runtime: %w", err))
		}
	}
	txn.State = "committed"
	if err := atomicJSON(marker, txn); err != nil {
		return rollback(fmt.Errorf("mark provider runtime updated: %w", err))
	}
	return recoverAgentRuntime(runtimeDir)
}

func npmVersion(ctx context.Context, client *http.Client, registry, pkg, version string) (string, error) {
	path := strings.ReplaceAll(pkg, "/", "%2F")
	if version == "" {
		version = "latest"
	} else {
		version = strings.TrimPrefix(version, "v")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, registry+"/"+path+"/"+version, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("npm registry returned %s for %s@%s", resp.Status, pkg, version)
	}
	var result struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return "", err
	}
	if !updateVersionPattern.MatchString(result.Version) {
		return "", fmt.Errorf("npm returned invalid version %q for %s", result.Version, pkg)
	}
	return result.Version, nil
}

func defaultAgentRuntimeDir() string {
	if path := defaultServerConfigPath(localserver.StateDir()); path != "" {
		if cfg, err := config.Load(path); err == nil && cfg.Runtime.ProviderRoot != "" {
			return cfg.Runtime.ProviderRoot
		}
	}
	if root := config.DefaultProviderRoot(); root != "" {
		return root
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "bridgectl", "providers")
}

func validateOpenCodeConfigForAgentUpdate(configPath, runtimeDir string, explicitRuntimeDir bool) error {
	if configPath == "" {
		return nil
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("read server config before OpenCode update: %w", err)
	}
	if explicitRuntimeDir && (cfg.Runtime.ProviderRoot == "" || canonicalLaunchPath(cfg.Runtime.ProviderRoot) != canonicalLaunchPath(runtimeDir)) {
		return nil // This update targets a different provider runtime.
	}
	providerCfg, configured := cfg.Providers["opencode"]
	if !configured {
		return nil
	}
	legacyBinary := strings.Contains(providerCfg.Binary, "opencode-ai")
	standalone := false
	for _, arg := range providerCfg.Args {
		if arg == "--standalone" {
			standalone = true
			break
		}
	}
	if legacyBinary || (providerCfg.Transport != "opencode_server" && !standalone) {
		return fmt.Errorf("OpenCode config %s still uses a v1 binary or shared-service args; set providers.opencode.binary to ./node_modules/.bin/opencode and providers.opencode.args to [\"--standalone\"], then retry the agent update and restart the daemon", configPath)
	}
	return nil
}

func newUpdateAgentsCmd() *cobra.Command {
	var versionFlag, runtimeDir string
	var claudeVersion, codexVersion, opencodeVersion string
	cmd := &cobra.Command{Use: "agents [all|claude|codex|opencode]", Short: "Install npm agent versions into the provider runtime", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		selection := "all"
		if len(args) > 0 {
			selection = args[0]
		}
		if selection != "all" && agentPackages[selection] == "" {
			return fmt.Errorf("unknown npm agent %q (choose claude, codex, opencode, or all)", selection)
		}
		if versionFlag != "" && !updateVersionPattern.MatchString(versionFlag) {
			return fmt.Errorf("invalid version %q", versionFlag)
		}
		if versionFlag != "" && selection == "all" {
			return errors.New("--version requires a specific agent; use per-agent version flags with all")
		}
		versions := map[string]string{"claude": claudeVersion, "codex": codexVersion, "opencode": opencodeVersion}
		for name, v := range versions {
			if v != "" && !updateVersionPattern.MatchString(v) {
				return fmt.Errorf("invalid %s version %q", name, v)
			}
			if selection != "all" && name != selection && v != "" {
				return fmt.Errorf("--%s-version requires %s or all", name, name)
			}
		}
		if versionFlag != "" && versions[selection] != "" {
			return fmt.Errorf("use either --version or --%s-version", selection)
		}
		explicitRuntimeDir := runtimeDir != ""
		if runtimeDir == "" {
			runtimeDir = defaultAgentRuntimeDir()
		}
		if !filepath.IsAbs(runtimeDir) {
			return errors.New("--runtime-dir must be absolute")
		}
		if err := withAgentRuntimeLock(cmd.Context(), runtimeDir, recoverAgentRuntime); err != nil {
			return err
		}
		if _, err := exec.LookPath("corepack"); err != nil {
			return errors.New("corepack is required; install Node.js 24")
		}
		client := &http.Client{Timeout: 15 * time.Second}
		selected := []string{selection}
		if selection == "all" {
			selected = []string{"claude", "codex", "opencode"}
		}
		for _, name := range selected {
			if name == "opencode" {
				if err := validateOpenCodeConfigForAgentUpdate(defaultServerConfigPath(localserver.StateDir()), runtimeDir, explicitRuntimeDir); err != nil {
					return err
				}
				break
			}
		}
		var packages []string
		for _, name := range selected {
			pkg := agentPackages[name]
			requested := versions[name]
			if versionFlag != "" {
				requested = versionFlag
			}
			ver, err := npmVersion(cmd.Context(), client, npmRegistryURL, pkg, requested)
			if err != nil {
				return err
			}
			packages = append(packages, pkg+"@"+ver)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Installing %s in %s\n", strings.Join(packages, ", "), runtimeDir)
		return installAgentPackages(cmd, runtimeDir, selected, packages)
	}}
	cmd.Flags().StringVar(&versionFlag, "version", "", "exact npm version for one agent (default: latest)")
	cmd.Flags().StringVar(&claudeVersion, "claude-version", "", "exact Claude version for an all-agent update")
	cmd.Flags().StringVar(&codexVersion, "codex-version", "", "exact Codex version for an all-agent update")
	cmd.Flags().StringVar(&opencodeVersion, "opencode-version", "", "exact OpenCode version for an all-agent update")
	cmd.Flags().StringVar(&runtimeDir, "runtime-dir", "", "provider runtime directory (default: user data directory)")
	return cmd
}
