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
			return provider.NewExecutionModeProvider(provider.NewClaudeHooksProvider(sc), provider.NewClaudeSDKProvider(sc))
		case "codex", "codex-app-server":
			return provider.NewExecutionModeProvider(provider.NewCodexAppServerProvider(sc), provider.NewCodexDirectProvider(sc))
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

// presetSessionProvider keeps the configured ID for session matching while
// selecting the native launcher for the configured agent.
func presetSessionProvider(sc provider.StdioConfig, transport, agent, preset string) bridge.Provider {
	sc.Agent = agent
	if preset != "inherit" {
		sc.PermissionPresetAgent = agent
		var args []string
		if agent == "claude" {
			mode := "acceptEdits"
			if preset == "review" {
				mode = "plan"
			}
			args = []string{"--permission-mode", mode}
		} else {
			sandbox, approval := "workspace-write", "on-request"
			if preset == "review" {
				sandbox, approval = "read-only", "never"
			}
			// Both the TUI and companion app-server receive config overrides.
			args = []string{"-c", `sandbox_mode="` + sandbox + `"`, "-c", `approval_policy="` + approval + `"`}
		}
		at := len(sc.DefaultArgs)
		if separator := slices.Index(sc.DefaultArgs, "--"); separator >= 0 {
			at = separator
		}
		sc.DefaultArgs = slices.Insert(slices.Clone(sc.DefaultArgs), at, args...)
	}
	if agent == "claude" {
		if transport == "stdio" {
			return provider.NewClaudeProvider(sc)
		}
		return provider.NewPresetExecutionModeProvider(provider.NewClaudeHooksProvider(sc), provider.NewClaudeSDKProvider(sc), preset)
	}
	if transport == "stdio" {
		return provider.NewCodexProvider(sc)
	}
	return provider.NewPresetExecutionModeProvider(provider.NewCodexAppServerProvider(sc), provider.NewCodexDirectProvider(sc), preset)
}
