//go:build linux

package receiptadoption

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// LocalRequest is the bounded local protocol. Authorization and its signature
// must match exactly for both a decision and its later reconciliation.
type LocalRequest struct {
	Action                 string        `json:"action"`
	Authorization          Authorization `json:"authorization"`
	AuthorizationSignature []byte        `json:"authorization_signature"`
}
type LocalResponse struct {
	Status   string    `json:"status"`
	Evidence *Evidence `json:"evidence,omitempty"`
}

type localBackend interface {
	handle(context.Context, LocalRequest) (*Evidence, error)
}
type localService struct {
	allowedUID uint32
	backend    localBackend
}

func peerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var inner error
	if err = raw.Control(func(fd uintptr) { cred, inner = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return 0, err
	}
	if inner != nil || cred == nil || cred.Pid <= 0 {
		return 0, ErrPending
	}
	return cred.Uid, nil
}
func (s localService) handle(ctx context.Context, conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()
	uid, err := peerUID(conn)
	if err != nil || uid != s.allowedUID {
		return
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	body, err := io.ReadAll(io.LimitReader(conn, 8193))
	if err != nil || len(body) > 8192 {
		return
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	var req LocalRequest
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || (req.Action != "decide" && req.Action != "lookup") {
		return
	}
	canonical, err := json.Marshal(req)
	if err != nil || !bytes.Equal(bytes.TrimSpace(body), canonical) {
		return
	}
	response := LocalResponse{Status: "pending"}
	// No production backend exists: an authority must fence every request,
	// including replay/lookup, before any historical evidence is returned.
	if s.backend != nil {
		evidence, err := s.backend.handle(ctx, req)
		if err == nil && evidence != nil {
			response = LocalResponse{Status: "committed", Evidence: evidence}
		}
	}
	_ = json.NewEncoder(conn).Encode(response)
}

// ServeLocal serves an explicitly provisioned Unix listener only as root and
// accepts requests only from the dedicated non-root daemon UID. It deliberately
// returns pending for every request until the authoritative fence is wired.
// The caller must provision a root-owned socket and parent directory, ensure
// the UID is inaccessible to workload processes, and close listener on shutdown.
func ServeLocal(ctx context.Context, listener *net.UnixListener, daemonUID uint32) error {
	if os.Geteuid() != 0 || listener == nil || daemonUID == 0 || !safeListener(listener) {
		return ErrPending
	}
	return serveLocal(ctx, listener, localService{allowedUID: daemonUID})
}

// safeListener requires every directory in the absolute socket path to be
// root owned and non-writable by other users, and the socket itself root owned.
func safeListener(listener *net.UnixListener) bool {
	addr, ok := listener.Addr().(*net.UnixAddr)
	if !ok || addr.Net != "unix" || !filepath.IsAbs(addr.Name) || filepath.Clean(addr.Name) != addr.Name {
		return false
	}
	for dir := filepath.Dir(addr.Name); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
			return false
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 {
			return false
		}
		if dir == "/" {
			break
		}
	}
	info, err := os.Lstat(addr.Name)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm()&0007 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0 && stat.Nlink == 1
}

func serveLocal(ctx context.Context, listener *net.UnixListener, s localService) error {
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.handle(ctx, conn)
	}
}

// CallLocal authenticates the root peer by kernel credentials. A pending reply
// is not evidence of a decision or of key adoption.
func CallLocal(ctx context.Context, path string, req LocalRequest) (LocalResponse, error) {
	return callLocal(ctx, path, req, 0)
}
func callLocal(ctx context.Context, path string, req LocalRequest, serverUID uint32) (LocalResponse, error) {
	var pending LocalResponse
	d := net.Dialer{Timeout: 5 * time.Second}
	raw, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return pending, ErrPending
	}
	conn, ok := raw.(*net.UnixConn)
	if !ok {
		_ = raw.Close()
		return pending, ErrPending
	}
	defer func() { _ = conn.Close() }()
	uid, err := peerUID(conn)
	if err != nil || uid != serverUID {
		return pending, ErrPending
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if json.NewEncoder(conn).Encode(req) != nil || conn.CloseWrite() != nil {
		return pending, ErrPending
	}
	var result LocalResponse
	dec := json.NewDecoder(io.LimitReader(conn, 8193))
	dec.DisallowUnknownFields()
	if dec.Decode(&result) != nil || (result.Status != "pending" && result.Status != "committed") || (result.Status == "committed" && result.Evidence == nil) || (result.Status == "pending" && result.Evidence != nil) {
		return pending, ErrPending
	}
	return result, nil
}
