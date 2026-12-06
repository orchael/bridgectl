package localserver

import (
	"slices"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/provider"
)

// Shared by configured and auto-detected providers so an explicit binary or
// argument list cannot accidentally disable structured session reporting.
func sessionProvider(sc provider.StdioConfig, transport string) bridge.Provider {
	if transport != "stdio" && !sc.StreamJSON {
		switch sc.ProviderID {
		case "claude":
			return provider.NewClaudeHooksProvider(sc)
		case "codex", "codex-app-server":
			return provider.NewCodexAppServerProvider(sc)
		}
	}
	if sc.ProviderID == "codex" || sc.ProviderID == "codex-app-server" {
		return provider.NewCodexProvider(sc)
	}
	if sc.ProviderID == "claude" || sc.ProviderID == "claude-chat" {
		return provider.NewClaudeProvider(sc)
	}
	return provider.NewStdioProvider(sc)
}

// codexSessionProvider keeps the configured ID so selecting a preset does not
// reuse a running session under a different provider ID.
func codexSessionProvider(sc provider.StdioConfig, transport, preset string) bridge.Provider {
	if preset != "inherit" {
		approval := "on-request"
		if preset == "read-only" {
			approval = "never"
		}
		// Config overrides are shared by the TUI and its companion app-server.
		at := len(sc.DefaultArgs)
		if separator := slices.Index(sc.DefaultArgs, "--"); separator >= 0 {
			at = separator
		}
		sc.DefaultArgs = slices.Insert(slices.Clone(sc.DefaultArgs), at,
			"-c", "sandbox_mode=\""+preset+"\"",
			"-c", "approval_policy=\""+approval+"\"",
		)
	}
	if transport == "stdio" {
		return provider.NewCodexProvider(sc)
	}
	return provider.NewCodexAppServerProvider(sc)
}
