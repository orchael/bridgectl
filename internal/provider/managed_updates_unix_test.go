//go:build !windows

package provider

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCodexNodeStartupProbesKeepLauncherSeparator(t *testing.T) {
	clearUnprotectedEnv(t)
	binary := filepath.Join(t.TempDir(), "node")
	// Emit no output unless the probe would have executed the right script.
	const shim = `#!/bin/sh
[ "$#" = 6 ] && [ "$1" = "--" ] && [ "$2" = "/opt/codex.js" ] &&
[ "$3" = "-c" ] && [ "$4" = "check_for_update_on_startup=false" ] &&
[ "$5" = "--" ] && [ "$6" = "prompt" ] || exit 1
echo ready
`
	if err := os.WriteFile(binary, []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, probe := range []string{"output", "prompt"} {
		p := NewStdioProvider(StdioConfig{ProviderID: "codex", Binary: binary,
			DefaultArgs: []string{"--", "/opt/codex.js", "--", "prompt"}, StartupProbe: probe, StartupTimeout: 3 * time.Second, PromptPattern: "ready"})
		if err := p.ValidateStartup(t.Context()); err != nil {
			t.Fatalf("%s probe: %v", probe, err)
		}
	}
}
