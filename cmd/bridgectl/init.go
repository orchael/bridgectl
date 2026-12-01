package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// init is optional. Launch configuration can live entirely in the user's
// projects.yaml; this command only creates a repository override on request.
func newInitCmd() *cobra.Command {
	var provider string
	cmd := &cobra.Command{
		Use:   "init [directory]",
		Short: "Create an optional repository launch configuration",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) != 0 {
				dir = args[0]
			}
			absDir, err := filepath.Abs(dir)
			if err != nil {
				return err
			}
			info, err := os.Stat(absDir)
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return fmt.Errorf("%q is not a directory", absDir)
			}
			cfg := map[string]any{
				"version": 1,
				"project": map[string]string{"id": filepath.Base(absDir)},
				"agent":   map[string]string{"provider": provider},
			}
			data, err := yaml.Marshal(&cfg)
			if err != nil {
				return err
			}
			path := filepath.Join(absDir, ".bridgectl.yaml")
			file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				return fmt.Errorf("create %s: %w", path, err)
			}
			if _, err = file.Write(data); err != nil {
				_ = file.Close()
				return err
			}
			if err := file.Close(); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), path)
			return nil
		},
	}
	cmd.Flags().StringVarP(&provider, "provider", "p", "claude", "default provider")
	return cmd
}
