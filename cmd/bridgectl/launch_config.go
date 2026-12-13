package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Launch settings are separate from daemon configuration. The repository file
// can set session defaults without changing a running daemon.
type launchSettings struct {
	Shell   string            `yaml:"shell"`
	Setup   []string          `yaml:"setup"`
	Env     map[string]string `yaml:"env"`
	Timeout string            `yaml:"timeout"`
	Secrets *launchSecrets    `yaml:"secrets"`
	Project struct {
		ID string `yaml:"id"`
	} `yaml:"project"`
	Agent struct {
		Provider string `yaml:"provider"`
		Mode     string `yaml:"mode"`
	} `yaml:"agent"`
	Bridge struct {
		Required *bool  `yaml:"required"`
		URL      string `yaml:"url"`
	} `yaml:"bridge"`
}

// launchSecrets mirrors reposetup's secret configuration. It is typed rather
// than a *yaml.Node because yaml.v3's KnownFields mode decodes a Node field as
// a plain struct and rejects every key inside it.
type launchSecrets struct {
	AWS *launchAWSSecrets `yaml:"aws"`
}

type launchAWSSecrets struct {
	Names   []string `yaml:"names"`
	Region  string   `yaml:"region"`
	Profile string   `yaml:"profile"`
}

type launchConfig struct {
	launchSettings `yaml:",inline"`
	Version        int `yaml:"version"`
}

type projectEntry struct {
	launchSettings `yaml:",inline"`
	Path           string `yaml:"path"`
	Remote         string `yaml:"remote"`
	ID             string `yaml:"id"`
	Provider       string `yaml:"provider"`
}

func normalizedRemote(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return ""
		}
		host := strings.ToLower(u.Hostname())
		if u.Port() != "" {
			host += ":" + u.Port()
		}
		raw = host + "/" + strings.TrimPrefix(u.Path, "/")
	} else if at := strings.IndexByte(raw, ':'); at > 0 && !strings.Contains(raw[:at], "/") {
		host := raw[:at]
		if _, withoutUser, ok := strings.Cut(host, "@"); ok {
			host = withoutUser
		}
		raw = strings.ToLower(host) + "/" + raw[at+1:]
	} else if host, path, ok := strings.Cut(raw, "/"); ok {
		raw = strings.ToLower(host) + "/" + path
	}
	raw = strings.TrimSuffix(strings.TrimRight(raw, "/"), ".git")
	return raw
}

func gitOrigin(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin")
	cmd.Env = isolatedGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return normalizedRemote(string(out))
}

// Git exports repository-local variables to hooks. They must not redirect a
// nested Git command away from the directory being launched.
func isolatedGitEnv() []string {
	blocked := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_COMMON_DIR": true,
		"GIT_INDEX_FILE": true, "GIT_OBJECT_DIRECTORY": true,
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": true, "GIT_PREFIX": true,
		"GIT_CONFIG_PARAMETERS": true, "GIT_CONFIG_COUNT": true,
	}
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if blocked[key] || strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, entry)
	}
	return env
}

func projectForDirectory(cfg *userLaunchConfig, dir, wantedID string) (string, projectEntry, bool, error) {
	// Project paths are compared after resolving symlinks, so dir must be too.
	dir = canonicalLaunchPath(dir)
	var selected projectEntry
	var selectedName string
	best := -1
	ambiguous := false
	names := make([]string, 0, len(cfg.Projects))
	for name := range cfg.Projects {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entry := cfg.Projects[name]
		identity := entry.ID
		if identity == "" {
			identity = name
		}
		if wantedID != "" && identity != wantedID {
			continue
		}
		if entry.Path == "" {
			continue
		}
		path, err := expandProjectPath(entry.Path)
		if err != nil {
			return "", selected, false, err
		}
		if !filepath.IsAbs(path) {
			return "", selected, false, fmt.Errorf("project path %q must be absolute or start with ~/", entry.Path)
		}
		path = canonicalLaunchPath(path)
		rel, err := filepath.Rel(path, dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		if len(path) > best {
			selected, selectedName, best = entry, name, len(path)
			ambiguous = false
		} else if len(path) == best {
			ambiguous = true
		}
	}
	if ambiguous {
		return "", selected, false, fmt.Errorf("multiple projects match directory %q and identity %q", dir, wantedID)
	}
	if best >= 0 {
		return selectedName, selected, true, nil
	}
	if len(names) == 0 {
		return "", selected, false, nil
	}
	origin := gitOrigin(dir)
	if origin == "" {
		return "", selected, false, nil
	}
	for _, name := range names {
		entry := cfg.Projects[name]
		identity := entry.ID
		if identity == "" {
			identity = name
		}
		if wantedID != "" && identity != wantedID {
			continue
		}
		if normalizedRemote(entry.Remote) == origin && entry.Remote != "" {
			if selectedName != "" {
				return "", selected, false, fmt.Errorf("multiple projects match remote %q and identity %q", origin, wantedID)
			}
			selectedName, selected = name, entry
		}
	}
	if selectedName != "" {
		return selectedName, selected, true, nil
	}
	return "", selected, false, nil
}

type userLaunchConfig struct {
	Machine struct {
		Name string `yaml:"name"`
	} `yaml:"machine"`
	Defaults    launchSettings            `yaml:"defaults"`
	Directories map[string]launchSettings `yaml:"directories"`
	Projects    map[string]projectEntry   `yaml:"projects"`
}

type resolvedLaunch struct {
	Directory      string
	Provider       string
	Mode           string
	Project        string
	ProjectAlias   string
	BridgeRequired bool
	BridgeURL      string
	MachineName    string
}

func userLaunchConfigPath() (string, error) {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		if !filepath.IsAbs(xdg) {
			return "", errors.New("XDG_CONFIG_HOME must be absolute")
		}
		return filepath.Join(xdg, "bridgectl", "projects.yaml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "bridgectl", "projects.yaml"), nil
}

func expandProjectPath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(path, "~"), "/")), nil
	}
	if strings.HasPrefix(path, "~") {
		return "", fmt.Errorf("unsupported home path %q", path)
	}
	return path, nil
}

func canonicalLaunchPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}

func loadUserLaunchConfig() (*userLaunchConfig, error) {
	path, err := userLaunchConfigPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &userLaunchConfig{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return parseUserLaunchConfig(path, data)
}

func parseUserLaunchConfig(path string, data []byte) (*userLaunchConfig, error) {
	var cfg userLaunchConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	// An empty file (or one holding only comments) is an empty configuration.
	if err := decodeSingleYAMLDocument(decoder, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	for name, project := range cfg.Projects {
		if project.Project.ID != "" {
			return nil, fmt.Errorf("project %q uses nested project.id; set its top-level id instead", name)
		}
	}
	return &cfg, nil
}

// decodeSingleYAMLDocument decodes the first document into out and rejects any
// further document, which would otherwise be silently ignored. An empty
// stream decodes as the zero value.
func decodeSingleYAMLDocument(decoder *yaml.Decoder, out any) error {
	if err := decoder.Decode(out); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("multiple YAML documents are not supported")
	}
	return nil
}

func (s *launchSettings) apply(override launchSettings) {
	if override.Project.ID != "" {
		s.Project.ID = override.Project.ID
	}
	if override.Agent.Provider != "" {
		s.Agent.Provider = override.Agent.Provider
	}
	if override.Agent.Mode != "" {
		s.Agent.Mode = override.Agent.Mode
	}
	if override.Bridge.Required != nil {
		s.Bridge.Required = override.Bridge.Required
	}
	if override.Bridge.URL != "" {
		s.Bridge.URL = override.Bridge.URL
	}
}

func directorySettings(cfg *userLaunchConfig, dir string) (launchSettings, error) {
	var chosen launchSettings
	best := -1
	seen := make(map[string]string, len(cfg.Directories))
	for key, settings := range cfg.Directories {
		path, err := expandProjectPath(key)
		if err != nil {
			return chosen, err
		}
		if !filepath.IsAbs(path) {
			return chosen, fmt.Errorf("directory key %q must be absolute or start with ~/", key)
		}
		path = canonicalLaunchPath(path)
		if previous, ok := seen[path]; ok {
			return chosen, fmt.Errorf("directory keys %q and %q resolve to the same path", previous, key)
		}
		seen[path] = key
		rel, err := filepath.Rel(path, dir)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			continue
		}
		if len(path) > best {
			chosen, best = settings, len(path)
		}
	}
	return chosen, nil
}

// loadLaunchConfig finds the nearest repository file, stopping at its Git root.
// A repository file is optional; user configuration works by itself.
func loadLaunchConfig(dir string) (*launchConfig, error) {
	path, data, err := findLaunchConfigFile(dir)
	if err != nil || path == "" {
		return nil, err
	}
	var cfg launchConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &cfg, nil
}

// findLaunchConfigFile returns the nearest .bridgectl.yaml from dir up to its
// Git root (or dir alone outside a repository), and its contents. An empty
// path means there is no repository file.
func findLaunchConfigFile(dir string) (string, []byte, error) {
	root := dir
	for current := dir; ; current = filepath.Dir(current) {
		if isGitWorktreeRoot(current) {
			root = current
			break
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	current := dir
	for {
		candidate := filepath.Join(current, ".bridgectl.yaml")
		data, err := os.ReadFile(candidate)
		if err == nil {
			return candidate, data, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", nil, fmt.Errorf("read %s: %w", candidate, err)
		}
		if current == root {
			return "", nil, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", nil, nil
		}
		current = parent
	}
}

// A stray .git directory must not make unrelated parent configuration visible.
// Worktrees use a .git file; ordinary repositories have a HEAD in .git.
func isGitWorktreeRoot(dir string) bool {
	marker := filepath.Join(dir, ".git")
	info, err := os.Stat(marker)
	if err != nil {
		return false
	}
	if info.IsDir() {
		_, err = os.Stat(filepath.Join(marker, "HEAD"))
		return err == nil
	}
	data, err := os.ReadFile(marker)
	return err == nil && strings.HasPrefix(string(data), "gitdir: ")
}

func resolveLaunch(dirArg, projectFlag, providerFlag string, directoryGiven, projectGiven, providerGiven, providerShortcut bool) (resolvedLaunch, error) {
	user, err := loadUserLaunchConfig()
	if err != nil {
		return resolvedLaunch{}, err
	}
	return resolveLaunchFor(user, dirArg, projectFlag, providerFlag, directoryGiven, projectGiven, providerGiven, providerShortcut)
}

// resolveLaunchFor is resolveLaunch with an already-loaded user configuration.
func resolveLaunchFor(user *userLaunchConfig, dirArg, projectFlag, providerFlag string, directoryGiven, projectGiven, providerGiven, providerShortcut bool) (resolvedLaunch, error) {
	var err error
	dir := dirArg
	var alias projectEntry
	aliasFound := false
	if projectGiven {
		alias, aliasFound = user.Projects[projectFlag]
		if aliasFound && !directoryGiven {
			if alias.Path == "" {
				return resolvedLaunch{}, fmt.Errorf("project %q has an empty path", projectFlag)
			}
			dir, err = expandProjectPath(alias.Path)
			if err != nil {
				return resolvedLaunch{}, err
			}
			if !filepath.IsAbs(dir) {
				return resolvedLaunch{}, fmt.Errorf("project %q path must be absolute or start with ~/", projectFlag)
			}
		}
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return resolvedLaunch{}, fmt.Errorf("resolve directory: %w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return resolvedLaunch{}, fmt.Errorf("directory %q: %w", absDir, err)
	}
	if !info.IsDir() {
		return resolvedLaunch{}, fmt.Errorf("%q is not a directory", absDir)
	}
	lookupDir := canonicalLaunchPath(absDir)
	perDir, err := directorySettings(user, lookupDir)
	if err != nil {
		return resolvedLaunch{}, err
	}
	repo, err := loadLaunchConfig(lookupDir)
	if err != nil {
		return resolvedLaunch{}, err
	}
	wantedID := ""
	if projectGiven && !aliasFound {
		wantedID = projectFlag
	}
	if wantedID == "" && repo != nil && repo.Project.ID != "" {
		wantedID = repo.Project.ID
	}
	if wantedID == "" && perDir.Project.ID != "" {
		wantedID = perDir.Project.ID
	}
	settings := user.Defaults
	projectConfig := alias
	var projectName string
	if !aliasFound {
		var matched bool
		projectName, projectConfig, matched, err = projectForDirectory(user, lookupDir, wantedID)
		if err != nil {
			return resolvedLaunch{}, err
		}
		if matched && projectConfig.ID == "" {
			settings.Project.ID = projectName
		}
	}
	settings.apply(projectConfig.launchSettings)
	if projectConfig.ID != "" {
		settings.Project.ID = projectConfig.ID
	}
	if projectConfig.Provider != "" {
		settings.Agent.Provider = projectConfig.Provider
	}
	settings.apply(perDir)
	if repo != nil {
		settings.apply(repo.launchSettings)
	}
	result := resolvedLaunch{Directory: absDir, Provider: "claude", Mode: "interactive", Project: "local"}
	if settings.Agent.Provider != "" {
		result.Provider = settings.Agent.Provider
	}
	if settings.Agent.Mode != "" {
		result.Mode = settings.Agent.Mode
	}
	if result.Mode != "interactive" && result.Mode != "structured" {
		return resolvedLaunch{}, fmt.Errorf("agent.mode must be interactive or structured, got %q", result.Mode)
	}
	if settings.Project.ID != "" {
		result.Project = settings.Project.ID
	}
	if settings.Bridge.Required != nil {
		result.BridgeRequired = *settings.Bridge.Required
	}
	result.BridgeURL = settings.Bridge.URL
	result.MachineName = strings.TrimSpace(user.Machine.Name)
	if projectGiven {
		result.Project = projectFlag
		if aliasFound && alias.ID != "" {
			result.Project = alias.ID
		}
	}
	if aliasFound {
		result.ProjectAlias = projectFlag
	} else if projectName != "" {
		identity := projectConfig.ID
		if identity == "" {
			identity = projectName
		}
		if identity == result.Project {
			result.ProjectAlias = projectName
		}
	}
	if providerGiven || providerShortcut {
		result.Provider = providerFlag
	}
	return result, nil
}
