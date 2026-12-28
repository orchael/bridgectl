package codexapp

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// SHA-256 of the uncompressed executable in the rust-v0.174.0 release
// codex-x86_64-unknown-linux-musl.sigstore Rekor entry. No version-string,
// filename, UID-only, or "ready" fallback. See docs/pending-input-response.md.
const codex174SHA = "3ad531ae35b6619a9a6545d8d337aefb6efe9a63c7595da813a2c1e837944c1f"

// Check the actual socket used for the upgrade, not a second probe connection.
// SO_PEERPIDFD refers to that socket's peer even if its numeric PID is reused.
func localPeer(conn net.Conn, path string) peerProof {
	sock, ok := conn.(*net.UnixConn)
	if !ok || filepath.Base(path) != "app.sock" || sock.RemoteAddr().String() != path {
		return peerProof{}
	}
	dir, err := os.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() || dir.Mode().Perm() != 0700 {
		return peerProof{}
	}
	owner, ok := dir.Sys().(*syscall.Stat_t)
	if !ok || int(owner.Uid) != os.Geteuid() {
		return peerProof{}
	}
	raw, err := sock.SyscallConn()
	if err != nil {
		return peerProof{}
	}
	var pid int
	fd := -1
	err = raw.Control(func(s uintptr) {
		cred, e := unix.GetsockoptUcred(int(s), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if e != nil || cred.Pid <= 0 || int(cred.Uid) != os.Geteuid() {
			return
		}
		if peer, e := unix.GetsockoptInt(int(s), unix.SOL_SOCKET, unix.SO_PEERPIDFD); e == nil {
			fd = peer
			pid = int(cred.Pid)
		}
	})
	if fd < 0 {
		return peerProof{reason: "executor_identity_unavailable"}
	}
	defer func() { _ = unix.Close(fd) }()
	if err != nil {
		return peerProof{}
	}
	proc := "/proc/" + strconv.Itoa(pid)
	for _, kind := range []string{"pid", "user", "mnt"} {
		here, e := os.Stat("/proc/self/ns/" + kind)
		there, e2 := os.Stat(proc + "/ns/" + kind)
		if e != nil || e2 != nil || !os.SameFile(here, there) {
			return peerProof{reason: "executor_namespace_mismatch"}
		}
	}
	exe, err := os.Open(proc + "/exe")
	if err != nil {
		return peerProof{reason: "executor_identity_unavailable"}
	}
	defer func() { _ = exe.Close() }()
	info, err := exe.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != 292071096 {
		return peerProof{reason: "executor_version_unverified"}
	}
	h := sha256.New()
	if _, err := io.Copy(h, exe); err != nil || hex.EncodeToString(h.Sum(nil)) != codex174SHA {
		return peerProof{reason: "executor_version_unverified"}
	}
	// Take a fresh peer pidfd from this same socket on each subsequent check.
	// Checking readiness after procfs lookups also rules out exit/PID reuse.
	live := func() bool {
		current, e := os.Stat(proc + "/exe")
		if e != nil || !os.SameFile(info, current) {
			return false
		}
		alive := false
		e = raw.Control(func(s uintptr) {
			check, err := unix.GetsockoptInt(int(s), unix.SOL_SOCKET, unix.SO_PEERPIDFD)
			if err != nil {
				return
			}
			defer func() { _ = unix.Close(check) }()
			n, err := unix.Poll([]unix.PollFd{{Fd: int32(check), Events: unix.POLLIN}}, 0)
			alive = err == nil && n == 0
		})
		return e == nil && alive
	}
	n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
	if err != nil || n != 0 || !live() {
		return peerProof{}
	}
	return peerProof{live: live}
}
