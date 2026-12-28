package codexapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// SHA-256 of the uncompressed executable in the rust-v0.174.0 release
// codex-x86_64-unknown-linux-musl.sigstore Rekor entry. No version-string,
// filename, UID-only, or "ready" fallback. See docs/pending-input-response.md.
const codex174SHA = "3ad531ae35b6619a9a6545d8d337aefb6efe9a63c7595da813a2c1e837944c1f"

func preparePeer(ctx context.Context, path string) (func(net.Conn) peerProof, error) {
	return preparePublishedPeer(ctx, func() (rendezvous, string) { return endpointSnapshot(path) })
}

// Direct startup can precede publication. Never upgrade a connection based
// on an absent alias, even if it becomes dialable immediately afterwards.
func preparePublishedPeer(ctx context.Context, snapshot func() (rendezvous, string)) (func(net.Conn) peerProof, error) {
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	before, reason := snapshot()
	for reason == "executor_endpoint_pending" {
		select {
		case <-wait.Done():
			return nil, wait.Err()
		case <-time.After(50 * time.Millisecond):
			before, reason = snapshot()
		}
	}
	return func(conn net.Conn) peerProof {
		if reason != "" {
			return peerProof{reason: reason}
		}
		return verifyPeer(conn, before, func() bool {
			now, why := snapshot()
			return why == "" && before.matches(now)
		})
	}, nil
}

// Check the actual socket used for the upgrade, not a second probe connection.
// SO_PEERPIDFD refers to that socket's peer even if its numeric PID is reused.
func verifyPeer(conn net.Conn, before rendezvous, unchanged func() bool) peerProof {
	sock, ok := conn.(*net.UnixConn)
	if !ok || sock == nil || sock.RemoteAddr() == nil {
		return peerProof{reason: "executor_transport_invalid"}
	}
	if sock.RemoteAddr().String() != before.address {
		return peerProof{reason: "executor_address_mismatch"}
	}
	if !unchanged() {
		return peerProof{reason: "executor_endpoint_changed"}
	}
	raw, err := sock.SyscallConn()
	if err != nil {
		return peerProof{reason: "executor_socket_control"}
	}
	var pid int
	fd := -1
	failure := "executor_socket_control"
	err = raw.Control(func(s uintptr) {
		cred, e := unix.GetsockoptUcred(int(s), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if e != nil || cred == nil || cred.Pid <= 0 {
			failure = "executor_peer_credentials"
			return
		}
		if int(cred.Uid) != os.Geteuid() {
			failure = "executor_peer_uid"
			return
		}
		failure = "executor_pidfd_unavailable"
		if peer, e := unix.GetsockoptInt(int(s), unix.SOL_SOCKET, unix.SO_PEERPIDFD); e == nil {
			fd = peer
			pid = int(cred.Pid)
		}
	})
	if fd < 0 {
		return peerProof{reason: failure}
	}
	defer func() { _ = unix.Close(fd) }()
	if err != nil {
		return peerProof{reason: "executor_socket_control"}
	}
	proc := "/proc/" + strconv.Itoa(pid)
	for _, kind := range []string{"pid", "user", "mnt"} {
		here, e := os.Stat("/proc/self/ns/" + kind)
		there, e2 := os.Stat(proc + "/ns/" + kind)
		if e != nil || e2 != nil {
			return peerProof{reason: "executor_namespace_unreadable"}
		}
		if !os.SameFile(here, there) {
			return peerProof{reason: "executor_namespace_mismatch"}
		}
	}
	exe, err := os.Open(proc + "/exe")
	if err != nil {
		return peerProof{reason: "executor_exe_unreadable"}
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
		if !unchanged() {
			return false
		}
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
		return peerProof{reason: "executor_peer_stale"}
	}
	return peerProof{live: live}
}
