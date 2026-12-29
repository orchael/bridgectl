package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/orchael/bridgectl/internal/config"
	"github.com/stretchr/testify/require"
)

func TestPersistenceMigration(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0700))
	t.Setenv("BRIDGECTL_STATE_DIR", dir)
	path := filepath.Join(dir, "bridge.yaml")
	original := []byte("# preserved\nunknown: secret-value\npersistence:\n  retention_days: 7\n")
	require.NoError(t, os.WriteFile(path, original, 0600))
	run := func(enable bool) string {
		cmd := newPersistenceCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		args := []string{"--config", path}
		if enable {
			args = append(args, "--enable")
		}
		cmd.SetArgs(args)
		require.NoError(t, cmd.Execute())
		require.NotContains(t, out.String(), "secret-value")
		return out.String()
	}
	require.Contains(t, run(false), "--enable")
	read := func() []byte { b, err := os.ReadFile(path); require.NoError(t, err); return b }
	require.Equal(t, original, read())
	require.Contains(t, run(true), "restart explicitly")
	first := read()
	require.Contains(t, string(first), "# preserved")
	require.Contains(t, string(first), "unknown: secret-value")
	cfg, err := config.Load(path)
	require.NoError(t, err)
	require.Equal(t, 7, cfg.Persistence.RetentionDays)
	require.Equal(t, defaultSessionPath(dir), cfg.Persistence.SessionPath(dir))
	run(true)
	require.Equal(t, first, read())
	require.NoFileExists(t, defaultSessionPath(dir))
	require.NoFileExists(t, filepath.Join(dir, "server.pid"))
	for _, section := range []string{"enabled: false", "db_path: ''", "db_path: " + filepath.Join(dir, "custom.db"), "enabled: false, db_path: /custom/session.db"} {
		data := []byte("persistence: {" + section + "}\n")
		require.NoError(t, os.WriteFile(path, data, 0600))
		run(true)
		require.Equal(t, data, read())
	}
	require.NoError(t, os.WriteFile(path, original, 0600))
	require.Contains(t, run(false), "--enable")
}

func TestPersistenceFreshEnrollment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", dir)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	require.True(t, freshInstallation(dir))
	require.NoError(t, configureBridgeTelemetry(bridgeEnrollment{TelemetryEndpoint: "https://bridge.example/segments"}, ""))
	cfg, err := config.Load(filepath.Join(dir, "bridge.yaml"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "supervision", "sessions.db"), cfg.Persistence.SessionPath(dir))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "certs"), 0700))
	require.False(t, freshInstallation(dir))
}

func TestPersistenceMigrationRejectsUnsafeSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BRIDGECTL_STATE_DIR", dir)
	path := filepath.Join(dir, "bridge.yaml")
	for _, input := range []string{"persistence: {max_bytes: 1}", "persistence: {retention_days: -1}", "broken: [", "a: 1\n---\nb: 2"} {
		require.NoError(t, os.WriteFile(path, []byte(input), 0600))
		require.Error(t, inspectPersistence(new(bytes.Buffer), path, true))
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, input, string(raw))
	}
}
