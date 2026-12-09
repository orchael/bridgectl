package reposetup

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type userSetupProject struct {
	Path    string `yaml:"path"`
	Remote  string `yaml:"remote"`
	ID      string `yaml:"id"`
	Project struct {
		ID string `yaml:"id"`
	} `yaml:"project"`
	fileConfig `yaml:",inline"`
}

type userSetupConfig struct {
	Defaults    fileConfig                  `yaml:"defaults"`
	Directories map[string]fileConfig       `yaml:"directories"`
	Projects    map[string]userSetupProject `yaml:"projects"`
}

func userSetupPath() (string, error) {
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

func expandUserPath(raw string) (string, error) {
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(raw, "~"), "/")), nil
	}
	if strings.HasPrefix(raw, "~") {
		return "", fmt.Errorf("unsupported home path %q", raw)
	}
	return raw, nil
}

func pathApplies(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func normalizedSetupRemote(raw string) string {
	raw = strings.TrimSpace(raw)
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
	return strings.TrimSuffix(strings.TrimRight(raw, "/"), ".git")
}

func originForSetup(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin")
	cmd.Env = isolatedSetupGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return normalizedSetupRemote(string(out))
}

func isolatedSetupGitEnv() []string {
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

func canonicalSetupPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}

func loadUserSetupConfigFor(repoPath, projectID, projectAlias string) (*fileConfig, error) {
	path, err := userSetupPath()
	if err != nil {
		return nil, err
	}
	return loadUserSetupConfigFrom(path, repoPath, projectID, projectAlias)
}

func loadUserSetupConfigFrom(path, repoPath, projectID, projectAlias string) (*fileConfig, error) {
	cfg := &fileConfig{Version: 1}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if projectAlias != "" {
			return nil, fmt.Errorf("user project alias %q is not configured on the execution host", projectAlias)
		}
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var user userSetupConfig
	if err := yaml.Unmarshal(data, &user); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	for name, project := range user.Projects {
		if project.Project.ID != "" {
			return nil, fmt.Errorf("project %q uses nested project.id; set its top-level id instead", name)
		}
	}
	cfg.apply(user.Defaults)
	// A named project is also a directory mapping. The most specific
	// matching entry wins, regardless of alias spelling or YAML order.
	bestProject := -1
	ambiguousProject := false
	var selectedProject fileConfig
	names := make([]string, 0, len(user.Projects))
	for name := range user.Projects {
		names = append(names, name)
	}
	sort.Strings(names)
	if projectAlias != "" {
		entry, ok := user.Projects[projectAlias]
		if !ok {
			return nil, fmt.Errorf("user project alias %q is not configured on the execution host", projectAlias)
		}
		identity := entry.ID
		if identity == "" {
			identity = projectAlias
		}
		if identity != projectID {
			return nil, fmt.Errorf("user project alias %q has identity %q, not %q", projectAlias, identity, projectID)
		}
		selectedProject, bestProject = entry.fileConfig, 0
		cfg.selectedAlias = projectAlias
	}
	if bestProject < 0 {
		for _, name := range names {
			entry := user.Projects[name]
			if entry.Path == "" {
				continue
			}
			root, err := expandUserPath(entry.Path)
			if err != nil {
				return nil, err
			}
			if !filepath.IsAbs(root) {
				continue
			}
			root = canonicalSetupPath(root)
			// root is symlink-resolved; compare against the resolved repo path.
			if pathApplies(root, canonicalSetupPath(repoPath)) {
				identity := entry.ID
				if identity == "" {
					identity = name
				}
				if projectID != "" && identity != projectID {
					continue
				}
				if len(root) == bestProject {
					ambiguousProject = true
				}
				if len(root) > bestProject {
					selectedProject = entry.fileConfig
					bestProject = len(root)
					ambiguousProject = false
					cfg.selectedAlias = name
				}
			}
		}
	}
	if ambiguousProject {
		return nil, fmt.Errorf("multiple user projects match directory %q and identity %q", repoPath, projectID)
	}
	if bestProject >= 0 {
		cfg.apply(selectedProject)
	} else if len(names) > 0 {
		if origin := originForSetup(repoPath); origin != "" {
			for _, name := range names {
				entry := user.Projects[name]
				if entry.Remote != "" && normalizedSetupRemote(entry.Remote) == origin {
					identity := entry.ID
					if identity == "" {
						identity = name
					}
					if projectID != "" && identity != projectID {
						continue
					}
					if bestProject >= 0 {
						return nil, fmt.Errorf("multiple user projects match remote %q and identity %q", origin, projectID)
					}
					cfg.apply(entry.fileConfig)
					bestProject = 0
					cfg.selectedAlias = name
				}
			}
		}
	}
	bestDir := -1
	var selected fileConfig
	seenDirs := make(map[string]string, len(user.Directories))
	for key, entry := range user.Directories {
		root, err := expandUserPath(key)
		if err != nil {
			return nil, err
		}
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("directory key %q must be absolute or start with ~/", key)
		}
		root = canonicalSetupPath(root)
		if previous, ok := seenDirs[root]; ok {
			return nil, fmt.Errorf("directory keys %q and %q resolve to the same path", previous, key)
		}
		seenDirs[root] = key
		if pathApplies(root, canonicalSetupPath(repoPath)) && len(root) > bestDir {
			selected, bestDir = entry, len(root)
		}
	}
	if bestDir >= 0 {
		cfg.apply(selected)
	}
	return cfg, nil
}
