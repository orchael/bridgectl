package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/config"
	"github.com/orchael/bridgectl/internal/localserver"
)

func defaultSessionPath(dir string) string {
	enabled := true
	return (config.PersistenceConfig{Enabled: &enabled}).SessionPath(dir)
}

// Called only when no config exists. Keep an installation that has already
// started without a journal on its previous setting.
func freshInstallation(dir string) bool {
	if _, err := os.Lstat(filepath.Dir(defaultSessionPath(dir))); !errors.Is(err, os.ErrNotExist) {
		return true
	}
	for _, name := range []string{"certs", "server.pid", "server.mode", "bridge-control-commands", "sessions.db"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func installationConfig(path string) (map[string]any, error) {
	m := map[string]any{}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if freshInstallation(localserver.StateDir()) {
			m["persistence"] = map[string]any{"enabled": true}
		}
	} else if err != nil {
		return nil, err
	} else if err = yaml.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func newPersistenceCmd() *cobra.Command {
	var path string
	var enable bool
	cmd := &cobra.Command{Use: "persistence", Short: "Inspect next-start session storage or opt in without restarting", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if path == "" {
			path = bridgeConfigPath()
		}
		return inspectPersistence(cmd.OutOrStdout(), path, enable)
	}}
	cmd.Flags().StringVar(&path, "config", "", "server YAML path (defaults to server discovery)")
	cmd.Flags().BoolVar(&enable, "enable", false, "enable sensitive local session history for an unconfigured installation")
	return cmd
}

func checkNextStorage(dir string, p config.PersistenceConfig) error {
	db := p.SessionPath(dir)
	limits := bridge.StoreLimits{MaxBytes: p.MaxBytes, RetentionDays: p.RetentionDays, ChunkBytes: p.ChunkStorageBytes}
	if err := bridge.CheckSessionStorage(db, limits); err != nil && (!errors.Is(err, os.ErrNotExist) || db != defaultSessionPath(dir)) {
		return fmt.Errorf("session storage check failed for %s: %w", db, err)
	}
	return nil
}

func inspectPersistence(out io.Writer, path string, enable bool) error {
	dir := localserver.StateDir()
	raw, err := os.ReadFile(path)
	missing := errors.Is(err, os.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	var cfg struct {
		Persistence config.PersistenceConfig `yaml:"persistence"`
	}
	if yaml.Unmarshal(raw, &cfg) != nil {
		return errors.New("invalid server YAML; check persistence settings")
	}
	p := cfg.Persistence
	if p.Enabled == nil && p.DBPath == nil && enable {
		if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
			return errors.New("refusing to replace non-regular config")
		}
		// Preserve comments, unknown keys and ordering. Never discard a second document.
		doc := yaml.Node{Kind: yaml.MappingNode}
		if len(bytes.TrimSpace(raw)) != 0 {
			dec := yaml.NewDecoder(bytes.NewReader(raw))
			var root yaml.Node
			if err := dec.Decode(&root); err != nil || len(root.Content) != 1 || dec.Decode(new(yaml.Node)) != io.EOF {
				return errors.New("expected one YAML document")
			}
			doc = *root.Content[0]
		}
		if doc.Kind != yaml.MappingNode {
			return errors.New("expected a YAML mapping")
		}
		section := &yaml.Node{Kind: yaml.MappingNode}
		found := false
		for i := 0; i < len(doc.Content); i += 2 {
			if doc.Content[i].Value == "persistence" {
				found = true
				section = doc.Content[i+1]
				break
			}
		}
		if !found {
			doc.Content = append(doc.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "persistence"}, section)
		}
		if section.Tag == "!!null" {
			*section = yaml.Node{Kind: yaml.MappingNode}
		}
		if section.Kind != yaml.MappingNode || section.Anchor != "" {
			return errors.New("edit the shared persistence mapping manually")
		}
		section.Content = append(section.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "enabled"}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"})
		data, err := yaml.Marshal(&doc)
		if err != nil {
			return err
		}
		if yaml.Unmarshal(data, &cfg) != nil || cfg.Persistence.SessionPath(dir) == "" {
			return errors.New("check persistence mapping before enabling")
		}
		if err := checkNextStorage(dir, cfg.Persistence); err != nil {
			return err
		}
		if err := atomicWriteFile(path, data, 0600); err != nil {
			return err
		}
		p = cfg.Persistence
	}
	db := p.SessionPath(dir)
	if missing && !enable && freshInstallation(dir) {
		enabled := true
		p.Enabled = &enabled
		db = p.SessionPath(dir)
	}
	var report bytes.Buffer
	fmt.Fprintf(&report, "Next-start config %s (server flags override YAML)\n", path)
	switch {
	case db != "":
		if err := checkNextStorage(dir, p); err != nil {
			return err
		}
		fmt.Fprintf(&report, "Sensitive session history enabled at %s. Verify private writable storage and free space. Drain sessions and restart explicitly to apply changes, then verify Bridge capabilities.\n", db)
	case p.Enabled != nil || p.DBPath != nil:
		fmt.Fprintln(&report, "Explicitly disabled. Edit persistence.enabled or the empty db_path manually to opt in.")
	default:
		fmt.Fprintln(&report, "No durable agent writes. Run bridgectl server persistence --enable with the same --config to opt in.")
	}
	_, err = report.WriteTo(out)
	return err
}
