//go:build linux

package localserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"time"

	"github.com/orchael/bridgectl/internal/factoryread"
	"golang.org/x/sys/unix"
)

// DevPeerHold must independently bind the connected socket to the protected
// daemon instance and hold that identity through dispatch. UID alone is
// insufficient. The host supplies the grant independently of the request.
type DevPeerHold func(context.Context, *net.UnixConn, unix.Ucred, func(*factoryread.DevBroker) error) error

// ServeDevRead handles one connection on a host-owned listener. No listener
// or peer authorizer is provisioned by the agent or the DEV launcher.
func ServeDevRead(ctx context.Context, conn *net.UnixConn, hold DevPeerHold) error {
	if conn == nil {
		return factoryread.ErrDenied
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if hold == nil || conn.SetDeadline(deadline) != nil {
		return factoryread.ErrDenied
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return factoryread.ErrDenied
	}
	var peer *unix.Ucred
	if raw.Control(func(fd uintptr) {
		peer, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}) != nil || peer == nil || peer.Pid <= 0 {
		return factoryread.ErrDenied
	}
	const limit = 32 << 10
	body, err := io.ReadAll(io.LimitReader(conn, limit+1))
	if err != nil || len(body) > limit || ctx.Err() != nil {
		return factoryread.ErrDenied
	}
	var q brokerRequest
	if json.Unmarshal(body, &q) != nil {
		return factoryread.ErrDenied
	}
	encoded, err := json.Marshal(q)
	if err != nil || !bytes.Equal(body, append(encoded, '\n')) {
		return factoryread.ErrDenied
	}
	return hold(ctx, conn, *peer, func(b *factoryread.DevBroker) error {
		if b == nil || ctx.Err() != nil {
			return factoryread.ErrDenied
		}
		out, err := devReply(ctx, b, q)
		if err != nil || ctx.Err() != nil {
			return factoryread.ErrDenied
		}
		return json.NewEncoder(conn).Encode(out)
	})
}

func devReply(ctx context.Context, b *factoryread.DevBroker, q brokerRequest) (brokerReply, error) {
	p, ok := b.Policy(ctx, q.Organization, q.Installation, q.Session)
	if !ok {
		return brokerReply{}, factoryread.ErrDenied
	}
	if q.Method == "Discover" && q.Policy == nil && q.Plan == nil && q.Request == nil {
		return brokerReply{Allowed: true, Policy: &p}, nil
	}
	want, err := json.Marshal(p)
	got, otherErr := json.Marshal(q.Policy)
	if err != nil || otherErr != nil || !bytes.Equal(want, got) {
		return brokerReply{}, factoryread.ErrDenied
	}
	if q.Method == "Current" && q.Plan == nil && q.Request == nil {
		return brokerReply{Allowed: true}, nil
	}
	plan, err := factoryread.Compile(factoryread.Operation{Kind: "dev_status"})
	if err != nil || q.Method != "ExecuteDevStatus" || q.Request == nil || q.Plan == nil || *q.Plan != plan {
		return brokerReply{}, factoryread.ErrDenied
	}
	result, err := b.Run(ctx, q.Organization, q.Installation, *q.Request)
	if err != nil {
		return brokerReply{}, factoryread.ErrDenied
	}
	return brokerReply{Allowed: true, Result: &result}, nil
}
