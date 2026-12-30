package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/orchael/bridgectl/internal/localserver"
)

func addClaudeWorkspaceTrustCmd(parent *cobra.Command) {
	var allowShared bool
	cmd := &cobra.Command{
		Use:   "trust-claude-workspace ABSOLUTE_DIRECTORY",
		Short: "Trust one empty, dedicated workspace for this user's Claude Code",
		Long: `Explicitly grant Claude Code folder trust during Linux desktop provisioning.
Run as the desktop user before starting Claude or bridgectl, and before loading
any project content. Only use a directory you control. Trust persists in
~/.claude.json and can allow hooks in future content to run. It does not
register a Bridge project or approve individual tool calls.

On a managed desktop with group write access to /workspace, use
--allow-shared-workspace only if you trust all group and ACL writers.
They could add hooks that run under the desktop user's account.`,
		Example: "  bridgectl provider trust-claude-workspace /workspace",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if os.Getenv("CLAUDE_CONFIG_DIR") != "" {
				return errors.New("custom CLAUDE_CONFIG_DIR is unsupported for workspace provisioning")
			}
			if localserver.IsServerListening(localserver.StateDir()) {
				return errors.New("provision Claude trust before starting bridgectl")
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			if err := provisionClaudeTrust(home, args[0], allowShared); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Claude workspace trusted: %q\n", args[0])
			return err
		},
	}
	cmd.Flags().BoolVar(&allowShared, "allow-shared-workspace", false, "allow group writers to supply hooks in the exact /workspace directory")
	parent.AddCommand(cmd)
}

// Refuse a symlink at any level or a parent another user could rename.
// Sticky, root-owned /tmp is a valid parent, never a valid workspace.
func checkClaudeTrustDir(path string, allowShared bool) error {
	if !filepath.IsAbs(path) || path == "/" || filepath.Clean(path) != path || !utf8.ValidString(path) {
		return errors.New("expected a canonical absolute directory distinct from /")
	}
	if allowShared && path != "/workspace" {
		return errors.New("--allow-shared-workspace applies only to /workspace")
	}
	for p := path; p != "/"; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || !safeClaudeTrustDir(p, path, info.Mode(), int(st.Uid), allowShared) {
			return fmt.Errorf("unsafe directory owner, mode or symlink at %q", p)
		}
	}
	return nil
}

func safeClaudeTrustDir(path, leaf string, mode os.FileMode, owner int, allowShared bool) bool {
	if !mode.IsDir() {
		return false
	}
	if path != leaf {
		return (owner == os.Geteuid() || owner == 0) && (mode.Perm()&0o022 == 0 || mode&os.ModeSticky != 0)
	}
	return owner == os.Geteuid() && mode.Perm()&0o002 == 0 &&
		(mode.Perm()&0o020 == 0 || (allowShared && path == "/workspace"))
}

func provisionClaudeTrust(home, workspace string, allowShared bool) error {
	if err := checkClaudeTrustDir(home, false); err != nil {
		return err
	}
	if err := checkClaudeTrustDir(workspace, allowShared); err != nil {
		return err
	}
	for p := home; p != "/"; p = filepath.Dir(p) {
		if p == workspace {
			return errors.New("cannot trust the home directory or a parent")
		}
	}
	for p := filepath.Dir(workspace); p != "/"; p = filepath.Dir(p) {
		if _, err := os.Lstat(filepath.Join(p, ".git")); !errors.Is(err, os.ErrNotExist) {
			return errors.New("workspace must be outside existing repositories")
		}
	}

	// Serialize provisioning jobs without creating a persistent lock file.
	dir, err := os.Open(home)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock Claude home: %w", err)
	}
	path := filepath.Join(home, ".claude.json")
	before, err := readClaudeTrustState(path)
	if err != nil {
		return err
	}
	after, err := mergeClaudeTrust(before, workspace)
	if err != nil || after == nil {
		return err
	}
	entries, err := os.ReadDir(workspace)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return errors.New("new Claude trust requires an empty workspace")
	}
	tmp, err := os.CreateTemp(home, ".claude.json.*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(after)
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	// Claude does not share our advisory lock. Refuse to overwrite any
	// detected change, and create a missing state file without clobbering.
	if before == nil {
		return os.Link(tmp.Name(), path)
	}
	current, err := readClaudeTrustState(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(before, current) {
		return errors.New("the Claude state changed during provisioning")
	}
	return os.Rename(tmp.Name(), path)
}

func readClaudeTrustState(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || int(st.Uid) != os.Geteuid() || st.Nlink != 1 ||
		info.Mode().Perm() != 0o600 {
		return nil, errors.New("expected a private, user-owned 0600 Claude state file")
	}
	const maxSize = 8 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxSize || !utf8.Valid(data) {
		return nil, errors.New("invalid or oversized Claude state")
	}
	return data, nil
}

// Keep unrelated values, including large integers, out of float64 and logs.
func mergeClaudeTrust(before []byte, workspace string) ([]byte, error) {
	state := make(map[string]json.RawMessage)
	projects := make(map[string]json.RawMessage)
	entry := make(map[string]json.RawMessage)
	if before != nil && (json.Unmarshal(before, &state) != nil || state == nil) {
		return nil, errors.New("invalid Claude state object")
	}
	if raw, ok := state["projects"]; ok && (json.Unmarshal(raw, &projects) != nil || projects == nil) {
		return nil, errors.New("invalid Claude projects object")
	}
	if raw, ok := projects[workspace]; ok && (json.Unmarshal(raw, &entry) != nil || entry == nil) {
		return nil, errors.New("invalid Claude project object")
	}
	const key = "hasTrustDialogAccepted"
	if raw, ok := entry[key]; ok {
		if string(raw) == "true" {
			return nil, nil
		}
		return nil, errors.New("refusing to overwrite an existing Claude trust decision")
	}
	entry[key] = json.RawMessage("true")
	var err error
	if projects[workspace], err = json.Marshal(entry); err != nil {
		return nil, err
	}
	if state["projects"], err = json.Marshal(projects); err != nil {
		return nil, err
	}
	return json.MarshalIndent(state, "", "  ")
}
