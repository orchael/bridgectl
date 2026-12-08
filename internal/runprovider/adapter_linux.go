//go:build linux

// Package runprovider provides disabled building blocks for a run-private
// Codex provider adapter. A handler alone is not run isolation or authority.
package runprovider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

var ErrUnavailable = errors.New("run provider unavailable")

const maxRequest = 512 << 10
const maxResponse = 2 << 20

// Relay is an HTTP handler that forwards only the bounded Responses endpoint
// to a root-owned Unix peer. The caller must run it inside a verified private
// network namespace with a dedicated run UID and a lease fence. It is not
// registered by any daemon and does not itself establish those properties.
type Relay struct {
	socket    string
	peerUID   uint32
	transport *http.Transport
	lifetime  context.Context
	closeDir  func()
	dialMu    sync.RWMutex
	closed    bool
}

// NewRelay requires the socket created by the protected desktopctl launcher.
// Peer credentials are checked on every new connection, not inferred from
// the socket pathname. This function does not start a TCP listener or process.
func NewRelay(ctx context.Context, socket string) (*Relay, error) { return newRelay(ctx, socket, 0) }
func newRelay(ctx context.Context, socket string, peerUID uint32) (*Relay, error) {
	if ctx == nil || ctx.Err() != nil || !filepath.IsAbs(socket) || filepath.Clean(socket) != socket {
		return nil, ErrUnavailable
	}
	info, err := os.Lstat(socket)
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		return nil, ErrUnavailable
	}
	r := &Relay{socket: socket, peerUID: peerUID, lifetime: ctx}
	r.transport = &http.Transport{DisableKeepAlives: true, Proxy: nil, DialContext: r.dial}
	return r, nil
}
func (r *Relay) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	r.dialMu.RLock()
	defer r.dialMu.RUnlock()
	if r.closed || r.lifetime.Err() != nil {
		return nil, ErrUnavailable
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "unix", r.socket)
	if err != nil {
		return nil, ErrUnavailable
	}
	peer, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, ErrUnavailable
	}
	raw, err := peer.SyscallConn()
	if err != nil {
		_ = conn.Close()
		return nil, ErrUnavailable
	}
	var cred *unix.Ucred
	var inner error
	if err = raw.Control(func(fd uintptr) { cred, inner = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil || inner != nil || cred == nil || cred.Pid <= 0 || cred.Uid != r.peerUID {
		_ = conn.Close()
		return nil, ErrUnavailable
	}
	return conn, nil
}
func (r *Relay) Close() {
	r.dialMu.Lock()
	defer r.dialMu.Unlock()
	r.closed = true
	r.transport.CloseIdleConnections()
	if r.closeDir != nil {
		r.closeDir()
	}
}
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if req.Method != http.MethodPost || req.URL.Path != "/v1/responses" || req.URL.RawQuery != "" || req.Host == "" {
		http.NotFound(w, req)
		return
	}
	if r.lifetime.Err() != nil {
		http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	var writingResponse atomic.Bool
	callbackDone := make(chan struct{})
	stop := context.AfterFunc(r.lifetime, func() {
		defer close(callbackDone)
		cancel()
		// A stalled upload may be blocked in Read. A real HTTP server can
		// interrupt the socket read; closing Body also releases in-memory
		// readers used by callers and tests.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		if writingResponse.Load() {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now())
		}
		_ = req.Body.Close()
	})
	defer func() {
		if !stop() {
			<-callbackDone
		}
	}()
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxRequest))
	if err != nil {
		if ctx.Err() != nil {
			http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
		} else {
			http.Error(w, "invalid request", http.StatusBadRequest)
		}
		return
	}
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://relay/v1/responses", bytes.NewReader(body))
	if err != nil {
		http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
		return
	}
	out.Header.Set("Content-Type", "application/json")
	out.Header.Set("Accept", "text/event-stream")
	response, err := r.transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
		return
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
		return
	}
	remaining := maxResponse
	started := false
	buf := make([]byte, 32<<10)
	for {
		n, readErr := response.Body.Read(buf)
		if n > 0 {
			writingResponse.Store(true)
			if n > remaining || ctx.Err() != nil {
				if !started {
					http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
				}
				return
			}
			if !started {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				started = true
			}
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			flusher.Flush()
			remaining -= n
		}
		if readErr == io.EOF {
			if !started {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		if readErr != nil {
			if !started {
				http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
			}
			return
		}
	}
}

// OwnedWork must establish a private per-run network namespace and dedicated
// run identity, serve handler only inside that namespace, and stop and reap its
// isolated work process and listener before returning. The caller must hold the
// authoritative lease fence for the entire callback and cancel ctx on loss.
// No production implementation is registered by this package.
type OwnedWork func(context.Context, http.Handler) error

// Adapter returns the blocking callback shape expected by desktopctl's
// RunFreshExecutionProvider. It intentionally does not create a shared TCP
// listener or start a work process; those are the responsibility of OwnedWork.
func Adapter(work OwnedWork) func(context.Context, string) error {
	return func(ctx context.Context, socket string) error { return runAdapter(ctx, socket, 0, work) }
}
func runAdapter(ctx context.Context, socket string, peerUID uint32, work OwnedWork) error {
	if ctx == nil || ctx.Err() != nil || work == nil {
		return ErrUnavailable
	}
	session, cancel := context.WithCancel(ctx)
	defer cancel()
	relay, err := newRelay(session, socket, peerUID)
	if err != nil {
		return ErrUnavailable
	}
	defer relay.Close()
	err = work(session, relay)
	if err != nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	return nil
}
