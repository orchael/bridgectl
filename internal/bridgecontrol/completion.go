package bridgecontrol

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"time"

	"github.com/coder/websocket"
)

const completionProtocol = "native-completion/v1"

// CompletionChannel is transport identity only. The handler must independently
// check the current installation generation and exact grant on every operation.
type CompletionChannel struct {
	Protocol     string
	Organization string
	Installation string
	Generation   uint64 `json:",string"`
}

type completionHello struct {
	Protocol   string `json:"protocol"`
	Binding    string `json:"binding"`
	Generation string `json:"generation,omitempty"`
}

// Separate public channel bindings from the private journal MAC key. No
// forwarding headers or TLS-terminating intermediaries can establish this link.
func completionExport(state *tls.ConnectionState, purpose string, scope CompletionChannel) []byte {
	if state == nil || !state.HandshakeComplete || state.Version != tls.VersionTLS13 {
		return nil
	}
	data, err := json.Marshal(scope)
	if err != nil {
		return nil
	}
	b, err := state.ExportKeyingMaterial("EXPORTER-"+completionProtocol+"/"+purpose, data, 32)
	if err != nil {
		return nil
	}
	return b
}

// One journal Write per binary message. Only the control loop reads the
// WebSocket. The stop-and-wait journal needs at most one pending message.
type completionStream struct {
	ctx     context.Context
	cancel  context.CancelFunc
	ws      *websocket.Conn
	inbox   chan []byte
	rest    []byte
	current func() bool
}

func newCompletionStream(ctx context.Context, ws *websocket.Conn, current func() bool) *completionStream {
	ctx, cancel := context.WithCancel(ctx)
	return &completionStream{ctx: ctx, cancel: cancel, ws: ws, inbox: make(chan []byte, 1), current: current}
}

func completionFrame(b []byte) bool {
	return len(b) > 36 && len(b) <= 36+(256<<10) && int(binary.BigEndian.Uint32(b)) == len(b)-36
}

func (s *completionStream) offer(b []byte) bool {
	if !completionFrame(b) || !s.live() {
		return false
	}
	select {
	case s.inbox <- b:
		return true
	default:
		return false
	}
}

func (s *completionStream) live() bool { return s.ctx.Err() == nil && s.current() }

func (s *completionStream) Read(b []byte) (int, error) {
	if len(s.rest) == 0 {
		select {
		case <-s.ctx.Done():
			return 0, io.ErrClosedPipe
		case s.rest = <-s.inbox:
		}
	}
	if !s.live() {
		return 0, io.ErrClosedPipe
	}
	n := copy(b, s.rest)
	s.rest = s.rest[n:]
	return n, nil
}

func (s *completionStream) Write(b []byte) (int, error) {
	if !completionFrame(b) || !s.live() {
		return 0, io.ErrClosedPipe
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if err := s.ws.Write(ctx, websocket.MessageBinary, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (s *completionStream) Close() error { s.cancel(); return nil }

func completionBinding(state *tls.ConnectionState, purpose string, scope CompletionChannel) string {
	return base64.RawURLEncoding.EncodeToString(completionExport(state, purpose, scope))
}

// CompletionHandler owns one stream until return or cancellation. No
// production caller installs this hook. It must never infer a grant from TLS.
type CompletionHandler func(context.Context, io.ReadWriteCloser, CompletionChannel, [32]byte)

func (s *completionStream) run(handler CompletionHandler, scope CompletionChannel, key []byte) {
	defer s.cancel()
	if s.live() && len(key) == 32 {
		handler(s.ctx, s, scope, [32]byte(key))
	}
}
func completionOffer(state *tls.ConnectionState, handler CompletionHandler) *completionHello {
	if handler == nil || state == nil || len(state.VerifiedChains) == 0 {
		return nil
	}
	binding := completionBinding(state, "offer", CompletionChannel{})
	if binding == "" {
		return nil
	}
	return &completionHello{Protocol: completionProtocol, Binding: binding}
}

func selectedCompletion(state *tls.ConnectionState, offer *completionHello, ack *helloAckPayload) (CompletionChannel, []byte, error) {
	var empty CompletionChannel
	p := ack.Completion
	if p == nil {
		return empty, nil, nil
	}
	gen, err := strconv.ParseInt(p.Generation, 10, 64)
	if offer == nil || p.Protocol != completionProtocol || ack.OrganizationID == "" || ack.InstallationID == "" || err != nil || gen <= 0 || strconv.FormatInt(gen, 10) != p.Generation {
		return empty, nil, errCompletionSelection
	}
	scope := CompletionChannel{completionProtocol, ack.OrganizationID, ack.InstallationID, uint64(gen)}
	expected := completionBinding(state, "selected", scope)
	if expected == "" || p.Binding != expected {
		return empty, nil, errCompletionSelection
	}
	key := completionExport(state, "journal", scope)
	if len(key) != 32 {
		return empty, nil, errCompletionSelection
	}
	return scope, key, nil
}

var errCompletionSelection = errors.New("invalid native completion selection")
