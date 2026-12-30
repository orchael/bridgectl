package codexapp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"strings"

	"github.com/coder/websocket"
)

// DialAppServer keeps production app-server and relay sockets inside a
// session-owned directory. TCP URLs remain supported for deterministic test
// servers, but production callers supply unix:// endpoints.
func DialAppServer(ctx context.Context, endpoint string) (*websocket.Conn, error) {
	conn, _, err := dialOwner(ctx, endpoint, false)
	return conn, err
}

func dialOwner(ctx context.Context, endpoint string, direct bool) (*websocket.Conn, peerProof, error) {
	if !strings.HasPrefix(endpoint, "unix://") {
		conn, _, err := websocket.Dial(ctx, endpoint, nil)
		return conn, peerProof{}, err
	}
	path := strings.TrimPrefix(endpoint, "unix://")
	if path == "" || path[0] != '/' {
		return nil, peerProof{}, fmt.Errorf("codex app-server requires an absolute Unix socket path")
	}
	var verify func(net.Conn) peerProof
	if direct || os.Getenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS") == "1" {
		var err error
		verify, err = preparePeer(ctx, path)
		if err != nil {
			return nil, peerProof{}, err
		}
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	defer transport.CloseIdleConnections()
	var upgraded net.Conn
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { upgraded = info.Conn }})
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	conn, _, err := websocket.Dial(ctx, "ws://codex-session/", &websocket.DialOptions{HTTPClient: client})
	if err != nil || verify == nil {
		return conn, peerProof{}, err
	}
	return conn, verify(upgraded), nil
}
