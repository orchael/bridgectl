package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/spf13/cobra"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/localserver"
)

func newProviderCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provider",
		Short: "Manage local providers and inspect remote providers",
	}
	cmd.AddCommand(newProviderListCmd())
	addClaudeWorkspaceTrustCmd(cmd)
	return cmd
}

func newProviderListCmd() *cobra.Command {
	var remote, cert, key, jwtKey, serverName string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List provider names",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := connectClientForHost(remote, 5*time.Second, cert, key, jwtKey, serverName)
			if err != nil {
				if remote == "" && errors.Is(err, errNoServerRunning) {
					if localserver.IsServerListening(localserver.StateDir()) {
						return fmt.Errorf("connect to bridgectl server: local server is listening but failed its health check")
					}
					return printOfflineProviders(cmd)
				}
				return fmt.Errorf("connect to bridgectl server: %w", err)
			}
			defer func() { _ = client.Close() }()

			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()
			resp, err := client.ListProviderNames(ctx)
			if err != nil {
				return fmt.Errorf("list providers: %w", err)
			}
			return printProviders(cmd, resp)
		},
	}
	addRemoteFlags(cmd, &remote, &cert, &key, &jwtKey, &serverName)
	return cmd
}

func printOfflineProviders(cmd *cobra.Command) error {
	configPath := defaultServerConfigPath(localserver.StateDir())
	names, err := localserver.DiscoverProviderIDs(configPath)
	if err != nil {
		return fmt.Errorf("discover local providers: %w", err)
	}
	return printProviderNames(cmd, names)
}

func printProviders(cmd *cobra.Command, resp *bridgev1.ListProvidersResponse) error {
	names := make([]string, 0, len(resp.GetProviders()))
	for _, provider := range resp.GetProviders() {
		names = append(names, provider.GetProvider())
	}
	return printProviderNames(cmd, names)
}

func printProviderNames(cmd *cobra.Command, names []string) error {
	if len(names) == 0 {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "No providers registered.")
		return err
	}
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	for _, name := range sorted {
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), name); err != nil {
			return err
		}
	}
	return nil
}
