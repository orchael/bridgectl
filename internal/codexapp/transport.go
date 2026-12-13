package codexapp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"

	"github.com/coder/websocket"
)

// DialAppServer keeps production app-server and relay sockets inside a
// session-owned directory. TCP URLs remain supported for deterministic test
// servers, but production callers supply unix:// endpoints.
func DialAppServer(ctx context.Context, endpoint string) (*websocket.Conn, error) {
	if !strings.HasPrefix(endpoint, "unix://") {
		conn, _, err := websocket.Dial(ctx, endpoint, nil)
		return conn, err
	}
	path := strings.TrimPrefix(endpoint, "unix://")
	if path == "" || path[0] != '/' {
		return nil, fmt.Errorf("codex app-server requires an absolute Unix socket path")
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	defer transport.CloseIdleConnections()
	conn, _, err := websocket.Dial(ctx, "ws://codex-session/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	return conn, err
}
