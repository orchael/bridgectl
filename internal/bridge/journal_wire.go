package bridge

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
)

var errLink = errors.New("completion link unavailable")

// One negotiated substream per generation and pre-authorized turn. The key
// must be fresh connection-bound material from authenticated control, never
// a bearer credential. The peer cannot choose routing or authorization.
type linkScope struct {
	Organization, Installation, Actor, Subject, Epoch, Session, Turn, Task, Prompt, Run string
	After                                                                               uint64
	ExpiresUnix                                                                         int64
	Generation                                                                          uint64
}
type linkRef struct {
	Session  string `json:"sessionId"`
	Event    string `json:"eventId"`
	Sequence uint64 `json:"sequence,string"`
}
type linkMessage struct {
	Op    string
	Ref   linkRef
	After uint64          `json:",string"`
	Data  json.RawMessage `json:",omitempty"`
}

type journalLink struct {
	conn    io.ReadWriteCloser
	key     [32]byte
	scope   linkScope
	current func(context.Context, linkScope) bool
	counter uint64
}

func (l *journalLink) valid(ctx context.Context) bool {
	return l.conn != nil && l.key != [32]byte{} && l.scope.Generation > 0 && l.current != nil && ctx.Err() == nil && l.current(ctx, l.scope) && ctx.Err() == nil
}
func (l *journalLink) signature(direction string, data []byte) []byte {
	h := hmac.New(sha256.New, l.key[:])
	binding, _ := json.Marshal(l.scope)
	h.Write([]byte("native-completion/v1/" + direction))
	h.Write(binding)
	h.Write(binary.BigEndian.AppendUint64(nil, l.counter))
	h.Write(data)
	return h.Sum(nil)
}

const linkLimit = 256 << 10

func (l *journalLink) send(ctx context.Context, direction string, m linkMessage) error {
	data, err := json.Marshal(m)
	if err != nil || len(data) > linkLimit {
		return errLink
	}
	buf := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	buf = append(buf, l.signature(direction, data)...)
	buf = append(buf, data...)
	if !l.valid(ctx) {
		return errLink
	}
	n, err := l.conn.Write(buf)
	if err != nil || n != len(buf) {
		return errLink
	}
	l.counter++
	return nil
}
func (l *journalLink) receive(ctx context.Context, direction string) (linkMessage, error) {
	var header [36]byte
	if !l.valid(ctx) {
		return linkMessage{}, errLink
	}
	if _, err := io.ReadFull(l.conn, header[:]); err != nil {
		return linkMessage{}, errLink
	}
	n := binary.BigEndian.Uint32(header[:4])
	if n == 0 || n > linkLimit {
		return linkMessage{}, errLink
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(l.conn, data); err != nil || !hmac.Equal(l.signature(direction, data), header[4:]) || !l.valid(ctx) {
		return linkMessage{}, errLink
	}
	var m linkMessage
	if json.Unmarshal(data, &m) != nil {
		return linkMessage{}, errLink
	}
	canonical, err := json.Marshal(m)
	if err != nil || string(canonical) != string(data) {
		return linkMessage{}, errLink
	}
	l.counter++
	return m, nil
}
