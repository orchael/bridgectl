package main

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

func TestPrintProviders(t *testing.T) {
	tests := []struct {
		name string
		resp *bridgev1.ListProvidersResponse
		want string
	}{
		{
			name: "sorted provider names",
			resp: &bridgev1.ListProvidersResponse{Providers: []*bridgev1.ProviderInfo{
				{Provider: "z-custom", Available: false},
				{Provider: "claude", Available: true},
			}},
			want: "claude\nz-custom\n",
		},
		{name: "none registered", resp: &bridgev1.ListProvidersResponse{}, want: "No providers registered.\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			cmd := &cobra.Command{}
			cmd.SetOut(&out)
			if err := printProviders(cmd, tt.resp); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); got != tt.want {
				t.Errorf("printProviders = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProviderListRejectsArguments(t *testing.T) {
	cmd := newProviderCmd()
	cmd.SetArgs([]string{"list", "unexpected"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected an error for unexpected argument")
	}
}
