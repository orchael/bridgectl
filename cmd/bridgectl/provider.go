package main

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/spf13/cobra"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

func newProviderCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provider",
		Short: "Inspect providers registered with the server",
	}
	cmd.AddCommand(newProviderListCmd())
	return cmd
}

func newProviderListCmd() *cobra.Command {
	var remote, cert, key, jwtKey, serverName string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List providers registered with the server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := connectClientForHost(remote, 5*time.Second, cert, key, jwtKey, serverName)
			if err != nil {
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

func printProviders(cmd *cobra.Command, resp *bridgev1.ListProvidersResponse) error {
	if len(resp.GetProviders()) == 0 {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), "No providers registered.")
		return err
	}
	providers := append([]*bridgev1.ProviderInfo(nil), resp.GetProviders()...)
	sort.Slice(providers, func(i, j int) bool {
		return providers[i].GetProvider() < providers[j].GetProvider()
	})
	for _, provider := range providers {
		if _, err := fmt.Fprintln(cmd.OutOrStdout(), provider.GetProvider()); err != nil {
			return err
		}
	}
	return nil
}
