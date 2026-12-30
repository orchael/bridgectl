package main

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestProviderTrustClaudeWorkspace(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("BRIDGECTL_STATE_DIR", t.TempDir())
	path := filepath.Join(home, ".claude.json")
	run := func(args ...string) error {
		cmd := newProviderCmd()
		cmd.SetOut(new(bytes.Buffer))
		cmd.SetErr(new(bytes.Buffer))
		cmd.SetArgs(append([]string{"trust-claude-workspace"}, args...))
		return cmd.Execute()
	}

	require.Error(t, run())
	require.Error(t, run(workspace, workspace))
	require.ErrorContains(t, run("--allow-shared-workspace", workspace), "applies only to /workspace")
	require.NoFileExists(t, path)
	require.NoError(t, run(workspace))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var state struct {
		Projects map[string]map[string]bool `json:"projects"`
	}
	require.NoError(t, json.Unmarshal(data, &state))
	require.Equal(t, map[string]map[string]bool{workspace: {"hasTrustDialogAccepted": true}}, state.Projects)

	// Repeat provisioning after content has been loaded must be a no-op.
	require.NoError(t, os.Mkdir(filepath.Join(workspace, "project"), 0o700))
	require.NoError(t, run(workspace))
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, os.SameFile(info, after))

	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	require.Error(t, run(t.TempDir()))
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("HOME", "")
	require.ErrorContains(t, run(workspace), "HOME")
	t.Setenv("HOME", home)
	server, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = server.Close() }()
	require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("BRIDGECTL_STATE_DIR"), "server.addr"), []byte(server.Addr().String()), 0o600))
	require.ErrorContains(t, run(t.TempDir()), "before starting bridgectl")
}

func TestClaudeSharedWorkspaceRequiresOptIn(t *testing.T) {
	uid := os.Geteuid()
	for _, tt := range []struct {
		path, leaf string
		mode       os.FileMode
		owner      int
		optIn      bool
		want       bool
	}{
		{"/workspace", "/workspace", 0o755, uid, false, true},
		{"/workspace", "/workspace", os.ModeSetgid | 0o775, uid, false, false},
		{"/workspace", "/workspace", os.ModeSetgid | 0o775, uid, true, true},
		{"/workspace", "/workspace", 0o777, uid, true, false},
		{"/workspace", "/workspace", 0o775, uid + 1, true, false},
		{"/workspace", "/workspace/child", 0o775, uid, true, false},
		{"/elsewhere", "/elsewhere", 0o775, uid, true, false},
	} {
		require.Equal(t, tt.want, safeClaudeTrustDir(tt.path, tt.leaf, os.ModeDir|tt.mode, tt.owner, tt.optIn), "%+v", tt)
	}
}

func TestClaudeWorkspaceTrustPreservesState(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	path := filepath.Join(home, ".claude.json")
	name, err := json.Marshal(workspace)
	require.NoError(t, err)
	original := `{"opaque":9007199254740993,"projects":{"/other":{"hasTrustDialogAccepted":false},` + string(name) + `:{"allowedTools":[]}}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	require.NoError(t, provisionClaudeTrust(home, workspace, false))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), "9007199254740993")
	require.JSONEq(t, strings.Replace(original, `"allowedTools":[]`, `"allowedTools":[],"hasTrustDialogAccepted":true`, 1), string(data))
}

func TestClaudeWorkspaceTrustRefusesUnsafeDirectory(t *testing.T) {
	home := t.TempDir()
	base := t.TempDir()
	workspace := filepath.Join(base, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(workspace, link))
	require.ErrorContains(t, provisionClaudeTrust(link, home, false), "symlink")
	require.NoFileExists(t, filepath.Join(workspace, ".claude.json"))
	for _, path := range []string{"/", home, filepath.Dir(home), ".", "workspace", link, base + "/./workspace", filepath.Join(base, "missing")} {
		require.Error(t, provisionClaudeTrust(home, path, false), "unexpected trust for %q", path)
	}
	require.NoError(t, os.Chmod(workspace, 0o777))
	require.Error(t, provisionClaudeTrust(home, workspace, false))
	require.NoError(t, os.Chmod(workspace, 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".claude"), 0o700))
	require.ErrorContains(t, provisionClaudeTrust(home, workspace, false), "empty workspace")
	require.NoError(t, os.Mkdir(filepath.Join(base, ".git"), 0o700))
	require.ErrorContains(t, provisionClaudeTrust(home, workspace, false), "outside existing repositories")
	require.NoFileExists(t, filepath.Join(home, ".claude.json"))
}

func TestClaudeWorkspaceTrustConcurrentProvisioning(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	path := filepath.Join(home, ".claude.json")
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))

	// Hold the same lock as another provisioning job, without racing goroutines.
	dir, err := os.Open(home)
	require.NoError(t, err)
	defer func() { _ = dir.Close() }()
	require.NoError(t, unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB))
	require.ErrorIs(t, provisionClaudeTrust(home, workspace, false), unix.EWOULDBLOCK)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "{}", string(after))
	require.NoError(t, unix.Flock(int(dir.Fd()), unix.LOCK_UN))
	require.NoError(t, provisionClaudeTrust(home, workspace, false))
}

func TestClaudeWorkspaceTrustInaccessibleDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can bypass directory permissions")
	}
	for _, tt := range []struct {
		name      string
		home      os.FileMode
		workspace os.FileMode
	}{
		{"unreadable home", 0o100, 0o700},
		{"unreadable workspace", 0o700, 0o100},
		{"read-only home", 0o500, 0o700},
	} {
		t.Run(tt.name, func(t *testing.T) {
			home, workspace := t.TempDir(), t.TempDir()
			t.Cleanup(func() {
				require.NoError(t, os.Chmod(home, 0o700))
				require.NoError(t, os.Chmod(workspace, 0o700))
			})
			require.NoError(t, os.Chmod(home, tt.home))
			require.NoError(t, os.Chmod(workspace, tt.workspace))
			require.ErrorIs(t, provisionClaudeTrust(home, workspace, false), os.ErrPermission)
			require.NoFileExists(t, filepath.Join(home, ".claude.json"))
		})
	}
}

func TestClaudeWorkspaceTrustRejectsOversizedState(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	path := filepath.Join(home, ".claude.json")
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
	const size = (8 << 20) + 1
	require.NoError(t, os.Truncate(path, size))
	require.ErrorContains(t, provisionClaudeTrust(home, workspace, false), "oversized Claude state")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, int64(size), info.Size())
}

func TestClaudeWorkspaceTrustRefusesUnsafeState(t *testing.T) {
	home, workspace := t.TempDir(), t.TempDir()
	path := filepath.Join(home, ".claude.json")
	name, err := json.Marshal(workspace)
	require.NoError(t, err)
	for _, data := range []string{
		"", "null", "[]", "{", "{\"opaque\":\"\xff\"}", `{"projects":null}`, `{"projects":[]}`,
		`{"projects":{` + string(name) + `:null}}`,
		`{"projects":{` + string(name) + `:{"hasTrustDialogAccepted":false}}}`,
	} {
		require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		require.Error(t, provisionClaudeTrust(home, workspace, false))
		after, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, data, string(after))
	}
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
	require.NoError(t, os.Chmod(path, 0o644))
	require.Error(t, provisionClaudeTrust(home, workspace, false))
	require.NoError(t, os.Chmod(path, 0o600))
	alias := filepath.Join(home, "other")
	require.NoError(t, os.Link(path, alias))
	require.Error(t, provisionClaudeTrust(home, workspace, false))
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Symlink(alias, path))
	require.Error(t, provisionClaudeTrust(home, workspace, false))
	after, err := os.ReadFile(alias)
	require.NoError(t, err)
	require.Equal(t, "{}", string(after))
}
