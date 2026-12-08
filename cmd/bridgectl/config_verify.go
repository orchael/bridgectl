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

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect launch configuration (projects.yaml)",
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
configured directories and project paths exist, env-secrets is on the
server's PATH, and every configured AWS secret source, from either file, can
be retrieved. Secret values are never printed.`,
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
	cmd.Flags().BoolVar(&full, "full", false, "also check directories, env-secrets, and secret retrieval")
	return cmd
}

// verifyEnv isolates the host interactions of --full so tests can run them
// without launchd, systemd, env-secrets, or AWS.
type verifyEnv struct {
	// daemonPath returns the PATH the server launches agents with and where
	// that value came from.
	daemonPath func() (path, source string)
	// lookPath resolves name against an explicit PATH list.
	lookPath func(name, path string) (string, error)
	// fetchSecrets runs wrapper (env-secrets ... --no-shell --) around a
	// harmless child and reports whether the secrets were retrieved.
	fetchSecrets func(ctx context.Context, wrapper []string, path string) error
}

func defaultVerifyEnv() *verifyEnv {
	return &verifyEnv{daemonPath: serverDaemonPath, lookPath: lookPathIn, fetchSecrets: fetchSecretSource}
}

type verifyReport struct {
	out      io.Writer
	problems int
}

func (r *verifyReport) ok(format string, args ...any) {
	_, _ = fmt.Fprintf(r.out, "  ✓ "+format+"\n", args...)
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
	paths   []verifyPath
	order   []string
	sources map[string]*verifySource
}

type verifyPath struct{ label, path string }

type verifySource struct {
	labels []string
	aws    *launchAWSSecrets
}

func (p *verifyPlan) addSecrets(label string, s launchSettings) {
	if s.Secrets == nil || s.Secrets.AWS == nil || len(s.Secrets.AWS.Names) == 0 {
		return
	}
	key := strings.Join(secretWrapperArgs(s.Secrets.AWS), "\x00")
	if p.sources[key] == nil {
		p.sources[key] = &verifySource{aws: s.Secrets.AWS}
		p.order = append(p.order, key)
	}
	p.sources[key].labels = append(p.sources[key].labels, label)
}

func runConfigVerify(out io.Writer, opts verifyOptions, env *verifyEnv) error {
	r := &verifyReport{out: out}
	plan := &verifyPlan{sources: map[string]*verifySource{}}
	if err := verifyUserFile(r, plan, opts.UserFile); err != nil {
		return err
	}
	if err := verifyRepoFile(r, plan, opts.Dir); err != nil {
		return err
	}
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
		_, _ = fmt.Fprintln(r.out, "  - not present; launch uses built-in defaults")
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
	plan.addSecrets("defaults", cfg.Defaults)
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
			plan.paths = append(plan.paths, verifyPath{"directory " + path, path})
		}
		validateLaunchSettings(r, label, cfg.Directories[key])
		plan.addSecrets(label, cfg.Directories[key])
	}
	projectNames := sortedKeys(cfg.Projects)
	for _, name := range projectNames {
		entry := cfg.Projects[name]
		label := fmt.Sprintf("projects[%q]", name)
		if entry.Path != "" {
			path, err := expandProjectPath(entry.Path)
			if err != nil || !filepath.IsAbs(path) {
				r.fail("project %q path %q must be absolute or start with ~/", name, entry.Path)
			} else {
				plan.paths = append(plan.paths, verifyPath{fmt.Sprintf("project %q path %s", name, path), path})
			}
		} else if entry.Remote == "" {
			r.fail("project %q needs a path or a remote", name)
		}
		validateLaunchSettings(r, label, entry.launchSettings)
		plan.addSecrets(label, entry.launchSettings)
	}
	if r.problems == before {
		r.ok("settings valid (%d directories, %d projects)", len(dirKeys), len(projectNames))
	}
	return nil
}

func verifyRepoFile(r *verifyReport, plan *verifyPlan, dir string) error {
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
	path, data, err := findLaunchConfigFile(canonicalLaunchPath(abs))
	if err != nil {
		_, _ = fmt.Fprintf(r.out, "repository configuration for %s\n", abs)
		r.fail("%v", err)
		return nil
	}
	if path == "" {
		_, _ = fmt.Fprintf(r.out, "repository configuration\n  - no .bridgectl.yaml for %s\n", abs)
		return nil
	}
	_, _ = fmt.Fprintf(r.out, "repository configuration %s\n", path)
	var cfg launchConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		r.fail("parse: %v", err)
		return nil
	}
	r.ok("YAML parses")
	before := r.problems
	if cfg.Version != 1 {
		r.fail("version must be 1 (got %d)", cfg.Version)
	}
	validateLaunchSettings(r, ".bridgectl.yaml", cfg.launchSettings)
	plan.addSecrets(".bridgectl.yaml", cfg.launchSettings)
	if r.problems == before {
		r.ok("settings valid")
	}
	return nil
}

func verifyResult(r *verifyReport) error {
	if r.problems == 0 {
		_, _ = fmt.Fprintln(r.out, "configuration is valid")
		return nil
	}
	return fmt.Errorf("configuration has %d problem(s)", r.problems)
}

func validateLaunchSettings(r *verifyReport, label string, s launchSettings) {
	switch s.Shell {
	case "", "bash", "sh":
	default:
		r.fail("%s: shell %q is not supported (use bash or sh)", label, s.Shell)
	}
	if s.Timeout != "" {
		if d, err := time.ParseDuration(s.Timeout); err != nil || d <= 0 {
			r.fail("%s: timeout %q is not a positive duration such as 30s", label, s.Timeout)
		} else if d > 15*time.Minute {
			r.fail("%s: timeout %q exceeds the 15m maximum", label, s.Timeout)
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
	path, pathSource := env.daemonPath()
	bin, err := env.lookPath("env-secrets", path)
	if err != nil {
		if len(plan.order) == 0 {
			_, _ = fmt.Fprintf(r.out, "  - env-secrets not found on the server PATH (%s); not needed, no secrets configured\n", pathSource)
			return
		}
		r.fail("env-secrets not found on the server PATH (%s); install it with `npm install -g env-secrets`, then reinstall the server service so it picks up the PATH", pathSource)
		return
	}
	r.ok("env-secrets found at %s (server PATH from %s)", bin, pathSource)

	for _, key := range plan.order {
		src := plan.sources[key]
		wrapper := append([]string{bin}, secretWrapperArgs(src.aws)...)
		desc := describeSecretSource(src.aws)
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		err := env.fetchSecrets(ctx, wrapper, path)
		cancel()
		if err != nil {
			r.fail("secrets %s could not be retrieved (used by %s): %v; check `aws sts get-caller-identity%s` and that the secret exists in that region", desc, strings.Join(src.labels, ", "), err, profileFlag(src.aws))
			continue
		}
		r.ok("secrets %s retrieved (used by %s)", desc, strings.Join(src.labels, ", "))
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

func lookPathIn(name, pathList string) (string, error) {
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s not found", name)
}

// serverDaemonPath reports the PATH the installed server service runs with,
// because that, not the caller's shell PATH, is what env-secrets must be on.
func serverDaemonPath() (string, string) {
	if runtime.GOOS == "darwin" {
		if home, err := os.UserHomeDir(); err == nil {
			plist := launchAgentPlistPath(home)
			if data, err := os.ReadFile(plist); err == nil {
				if path := launchAgentPathFromPlist(data); path != "" {
					return path, plist
				}
			}
		}
	}
	if runtime.GOOS == "linux" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if out, err := exec.CommandContext(ctx, "systemctl", "--user", "show-environment").Output(); err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				if path, ok := strings.CutPrefix(line, "PATH="); ok && path != "" {
					return path, "systemd user manager"
				}
			}
		}
	}
	return os.Getenv("PATH"), "current shell; no installed server service found"
}

// launchAgentPathFromPlist extracts EnvironmentVariables.PATH from a plist
// rendered by renderLaunchAgentPlist: the <string> following <key>PATH</key>
// inside the EnvironmentVariables dict.
func launchAgentPathFromPlist(data []byte) string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	inEnv, wantPath, lastKey := false, false, ""
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "dict":
				inEnv = lastKey == "EnvironmentVariables"
			case "key", "string":
				var text string
				if dec.DecodeElement(&text, &t) != nil {
					return ""
				}
				if t.Name.Local == "key" {
					lastKey, wantPath = text, inEnv && text == "PATH"
				} else if wantPath {
					return text
				}
			}
		case xml.EndElement:
			if t.Name.Local == "dict" {
				inEnv = false
			}
		}
	}
}

// fetchSecretSource runs the same wrapper a launch uses around this binary's
// --version, so retrieval is proven without the values reaching any output.
func fetchSecretSource(ctx context.Context, wrapper []string, path string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	args := append(append([]string(nil), wrapper[1:]...), self, "--version")
	cmd := exec.CommandContext(ctx, wrapper[0], args...)
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "PATH=") {
			env = append(env, entry)
		}
	}
	cmd.Env = append(env, "PATH="+path)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("timed out")
		}
		return fmt.Errorf("env-secrets exited with %v", err)
	}
	return nil
}
