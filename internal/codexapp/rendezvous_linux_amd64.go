package codexapp

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// Codex 0.174.0 publishes app.sock as an absolute symlink to a protected
// socket. Pin the layout before dialing, independently of the link contents.
// The kernel reports the protected address, not the rendezvous name.
type rendezvous struct {
	address string
	nodes   [4]os.FileInfo
}

func protectedAddress(root, path string) string {
	sum := sha256.Sum256([]byte(path))
	return filepath.Join(root, "codex-daemon-"+strconv.Itoa(os.Geteuid()), hex.EncodeToString(sum[:]))
}

func endpointSnapshot(path string) (rendezvous, string) {
	root, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		return rendezvous{}, "executor_directory_invalid"
	}
	return snapshotAt(root, path)
}

func snapshotAt(root, path string) (rendezvous, string) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Base(path) != "app.sock" {
		return rendezvous{}, "executor_address_mismatch"
	}
	parent := filepath.Dir(path)
	canonical, err := filepath.EvalSymlinks(parent)
	if err != nil || canonical != parent {
		return rendezvous{}, "executor_directory_invalid"
	}
	target := protectedAddress(root, path)
	r := rendezvous{address: target}
	for i, node := range []string{parent, path, filepath.Dir(target), target} {
		info, err := os.Lstat(node)
		if i == 1 && os.IsNotExist(err) {
			return rendezvous{}, "executor_endpoint_pending"
		}
		if err != nil {
			return rendezvous{}, "executor_endpoint_unavailable"
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Geteuid() {
			return rendezvous{}, "executor_endpoint_owner"
		}
		switch i {
		case 0, 2:
			if !info.IsDir() || info.Mode().Perm() != 0700 {
				return rendezvous{}, "executor_directory_invalid"
			}
		case 1:
			if info.Mode().Type() != os.ModeSymlink {
				return rendezvous{}, "executor_alias_invalid"
			}
			if link, err := os.Readlink(node); err != nil || link != target {
				return rendezvous{}, "executor_alias_invalid"
			}
		case 3:
			if info.Mode().Type() != os.ModeSocket || info.Mode().Perm() != 0600 || st.Nlink != 1 {
				return rendezvous{}, "executor_socket_invalid"
			}
		}
		r.nodes[i] = info
	}
	return r, ""
}

func (r rendezvous) matches(next rendezvous) bool {
	if r.address == "" || r.address != next.address {
		return false
	}
	for i, old := range r.nodes {
		if old == nil || next.nodes[i] == nil || !os.SameFile(old, next.nodes[i]) {
			return false
		}
		// Detect inode recycling or metadata changes on the link and socket.
		// Unrelated sessions may legitimately change directory timestamps.
		if i == 1 || i == 3 {
			a, ok := old.Sys().(*syscall.Stat_t)
			b, valid := next.nodes[i].Sys().(*syscall.Stat_t)
			if !ok || !valid || a.Ctim != b.Ctim {
				return false
			}
		}
	}
	return true
}
