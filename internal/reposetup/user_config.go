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
	Path       string `yaml:"path"`
	Remote     string `yaml:"remote"`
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
		raw = u.Hostname() + "/" + strings.TrimPrefix(u.Path, "/")
	} else if at := strings.IndexByte(raw, ':'); at > 0 && !strings.Contains(raw[:at], "/") {
		raw = strings.TrimPrefix(raw[:at], "git@") + "/" + raw[at+1:]
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimRight(raw, "/"), ".git"))
}

func originForSetup(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return normalizedSetupRemote(string(out))
}

func loadUserSetupConfig(repoPath string) (*fileConfig, error) {
	cfg := &fileConfig{Version: 1}
	path, err := userSetupPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var user userSetupConfig
	if err := yaml.Unmarshal(data, &user); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	cfg.apply(user.Defaults)
	// A named project is also a directory mapping. The most specific
	// matching entry wins, regardless of alias spelling or YAML order.
	bestProject := -1
	var selectedProject fileConfig
	names := make([]string, 0, len(user.Projects))
	for name := range user.Projects {
		names = append(names, name)
	}
	sort.Strings(names)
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
		root = filepath.Clean(root)
		if pathApplies(root, repoPath) && len(root) > bestProject {
			selectedProject = entry.fileConfig
			bestProject = len(root)
		}
	}
	if bestProject >= 0 {
		cfg.apply(selectedProject)
	} else if len(names) > 0 {
		if origin := originForSetup(repoPath); origin != "" {
			for _, name := range names {
				entry := user.Projects[name]
				if entry.Remote != "" && normalizedSetupRemote(entry.Remote) == origin {
					cfg.apply(entry.fileConfig)
					break
				}
			}
		}
	}
	bestDir := -1
	var selected fileConfig
	for key, entry := range user.Directories {
		root, err := expandUserPath(key)
		if err != nil {
			return nil, err
		}
		if !filepath.IsAbs(root) {
			return nil, fmt.Errorf("directory key %q must be absolute or start with ~/", key)
		}
		root = filepath.Clean(root)
		if pathApplies(root, repoPath) && len(root) > bestDir {
			selected, bestDir = entry, len(root)
		}
	}
	if bestDir >= 0 {
		cfg.apply(selected)
	}
	return cfg, nil
}
