package provider

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/orchael/bridgectl/internal/bridge"
)

// claudeSDKLaunchOptions translates only CLI settings with matching SDK
// semantics. Unknown flags fail startup so structured mode cannot silently
// discard a restriction configured for the interactive provider.
func (p *ClaudeSDKProvider) claudeSDKLaunchOptions(cfg bridge.SessionConfig) (map[string]any, error) {
	args, err := p.commandArgs()
	if err != nil {
		return nil, err
	}
	if (filepath.Base(p.cfg.Binary) == "node" || filepath.Base(p.cfg.Binary) == "nodejs") && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = args[1:] // The configured Node launcher script is not a CLI flag.
	}
	keys := make([]string, 0, len(cfg.Options))
	for key := range cfg.Options {
		if strings.HasPrefix(key, "arg:") {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, cfg.Options[key])
	}
	options := map[string]any{}
	for i := 0; i < len(args); i++ {
		flag, value, hasEquals := strings.Cut(args[i], "=")
		switch flag {
		case "--model", "--permission-mode", "--disallowedTools", "--disallowed-tools", "--tools", "--settings", "--setting-sources":
		default:
			return nil, fmt.Errorf("claude structured mode cannot preserve launch argument %q", args[i])
		}
		if !hasEquals {
			i++
			if i >= len(args) {
				return nil, fmt.Errorf("claude %s requires a value", flag)
			}
			value = args[i]
		}
		if value == "" && flag != "--tools" {
			return nil, fmt.Errorf("claude %s requires a nonempty value", flag)
		}
		switch flag {
		case "--model":
			options["model"] = value
		case "--permission-mode":
			if value != "default" && value != "plan" && value != "acceptEdits" && value != "dontAsk" {
				return nil, fmt.Errorf("claude structured mode rejects permission mode %q", value)
			}
			options["permissionMode"] = value
		case "--disallowedTools", "--disallowed-tools":
			tools := splitClaudeTools(value)
			if len(tools) == 0 {
				return nil, fmt.Errorf("claude %s has invalid tool list", flag)
			}
			options["disallowedTools"] = tools
		case "--tools":
			if value == "default" {
				options["tools"] = map[string]string{"type": "preset", "preset": "claude_code"}
			} else {
				tools := splitClaudeTools(value)
				if value != "" && len(tools) == 0 {
					return nil, fmt.Errorf("claude %s has invalid tool list", flag)
				}
				options["tools"] = tools
			}
		case "--settings":
			options["settings"] = value
		case "--setting-sources":
			sources := strings.Split(value, ",")
			for _, source := range sources {
				if source != "user" && source != "project" && source != "local" {
					return nil, fmt.Errorf("claude structured mode rejects setting source %q", source)
				}
			}
			options["settingSources"] = sources
		}
	}
	if preset := cfg.Options["permission_preset"]; preset == "review" || preset == "edit" || preset == "balanced" {
		want := "plan"
		if preset != "review" {
			want = "acceptEdits"
		}
		if selected, ok := options["permissionMode"]; ok && selected != want {
			return nil, fmt.Errorf("claude structured mode permission flag conflicts with %s preset", preset)
		}
	}
	return options, nil
}

func splitClaudeTools(value string) []string {
	var tools []string
	start, depth := -1, 0
	for i, r := range value {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		}
		if (r == ',' || r == ' ' || r == '\t') && depth == 0 {
			if start >= 0 {
				tools = append(tools, value[start:i])
				start = -1
			}
		} else if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		tools = append(tools, value[start:])
	}
	if depth != 0 {
		return nil
	}
	return tools
}
