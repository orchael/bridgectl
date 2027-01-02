//go:build linux

package localserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/factoryread"
	"golang.org/x/sys/unix"
)

// The broker is independently provisioned. Never read its address, grants
// or repository credentials from an agent, the project or the control frame.
const factorySocket = "/run/bridgectl-factory/authority.sock"

type brokerRequest struct {
	Deadline                            time.Time
	Method                              string
	Organization, Installation, Session string
	Policy                              *factoryread.Policy  `json:",omitempty"`
	Request                             *factoryread.Request `json:",omitempty"`
	Plan                                *factoryread.Plan    `json:",omitempty"`
}
type brokerReply struct {
	Allowed bool
	Policy  *factoryread.Policy `json:",omitempty"`
	Result  *factoryread.Result `json:",omitempty"`
}

func brokerCall(ctx context.Context, req brokerRequest) (brokerReply, bool) {
	timeout := time.Second
	if req.Method == "ExecuteDevStatus" {
		timeout = 8 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", factorySocket)
	if err != nil {
		return brokerReply{}, false
	}
	defer func() { _ = conn.Close() }()
	sock, ok := conn.(*net.UnixConn)
	if !ok {
		return brokerReply{}, false
	}
	raw, err := sock.SyscallConn()
	if err != nil {
		return brokerReply{}, false
	}
	var root bool
	if raw.Control(func(fd uintptr) {
		cred, e := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		root = e == nil && cred != nil && cred.Pid > 0 && cred.Uid == 0
	}) != nil || !root {
		return brokerReply{}, false
	}
	deadline, _ := ctx.Deadline()
	req.Deadline = deadline.UTC()
	if sock.SetDeadline(deadline) != nil || json.NewEncoder(sock).Encode(req) != nil || sock.CloseWrite() != nil {
		return brokerReply{}, false
	}
	const limit = 32 << 10
	body, err := io.ReadAll(io.LimitReader(sock, limit+1))
	if err != nil || len(body) > limit || ctx.Err() != nil || !bridge.ValidReviewJSON(body) {
		return brokerReply{}, false
	}
	var reply brokerReply
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(&reply) != nil || !reply.Allowed {
		return brokerReply{}, false
	}
	return reply, true
}

type hostAuthority struct {
	sup    *bridge.Supervisor
	policy factoryread.Policy
	repo   os.FileInfo
	call   func(context.Context, brokerRequest) (brokerReply, bool)
}

var _ factoryread.DispatchAuthority = hostAuthority{}

func (a hostAuthority) live(s factoryread.Scope) bool {
	info, err := a.sup.Get(s.Session)
	if err != nil || info.Recovered || info.ProjectID != s.Project || info.Provider != s.Provider || info.RepoPath != s.CWD ||
		info.ActiveTurnID != s.Turn || (info.State != bridge.SessionStateRunning && info.State != bridge.SessionStateAttached) ||
		info.CreatedAt.UTC().Format(time.RFC3339Nano) != s.SessionGeneration {
		return false
	}
	prompt, err := a.sup.GetAgentPrompt(s.Session, s.Prompt)
	if err != nil || !matchesFactoryPrompt(prompt, s) {
		return false
	}
	path, err := filepath.EvalSymlinks(s.CWD)
	if err != nil || path != s.CWD {
		return false
	}
	dir, err := os.Stat(path)
	return err == nil && dir.IsDir() && os.SameFile(dir, a.repo)
}

// ExecutionDeadline limits delivery. Once delivered, the live turn, broker
// lease and policy expiry govern each read.
func matchesFactoryPrompt(p bridge.AgentPrompt, s factoryread.Scope) bool {
	return p.SessionID == s.Session && p.PromptID == s.Prompt && p.TaskID == s.Task && p.TurnID == s.Turn &&
		(p.Status == "provider_acknowledged" || p.Status == "delivered")
}

func (a hostAuthority) Current(ctx context.Context, s factoryread.Scope, v uint64) bool {
	if s != a.policy.Scope || v != a.policy.Version || !a.live(s) {
		return false
	}
	out, ok := a.call(ctx, brokerRequest{Method: "Current", Organization: s.Organization, Installation: s.Installation, Session: s.Session, Policy: &a.policy})
	return ok && out.Result == nil && out.Policy == nil && a.live(s)
}
func (hostAuthority) Claim(context.Context, factoryread.Scope, factoryread.Request, factoryread.Plan) (string, bool) {
	return "", false
}

func (a hostAuthority) Dispatch(ctx context.Context, s factoryread.Scope, r factoryread.Request, p factoryread.Plan) (factoryread.Result, error) {
	if s != a.policy.Scope || r.Operation != (factoryread.Operation{Kind: "dev_status"}) || !a.live(s) {
		return factoryread.Result{}, factoryread.ErrDenied
	}
	out, ok := a.call(ctx, brokerRequest{Method: "ExecuteDevStatus", Organization: s.Organization, Installation: s.Installation, Session: s.Session, Policy: &a.policy, Request: &r, Plan: &p})
	if !ok || out.Result == nil || out.Policy != nil || !a.live(s) {
		return factoryread.Result{}, factoryread.ErrDenied
	}
	return *out.Result, nil
}

func factoryResolver(sup *bridge.Supervisor) factoryread.Resolver {
	if sup == nil || os.Getenv("BRIDGECTL_FACTORY_READ_V1") != "1" {
		return nil
	}
	if info, err := os.Lstat(factorySocket); err != nil || info.Mode()&os.ModeSocket == 0 {
		return nil
	}
	return func(ctx context.Context, org, install, session string) *factoryread.Executor {
		reply, ok := brokerCall(ctx, brokerRequest{Method: "Discover", Organization: org, Installation: install, Session: session})
		if !ok || reply.Policy == nil || reply.Result != nil || len(reply.Policy.Operations) != 1 ||
			reply.Policy.Operations[0] != (factoryread.Operation{Kind: "dev_status"}) || reply.Policy.Until.Sub(reply.Policy.From) > 5*time.Minute {
			return nil
		}
		s := reply.Policy.Scope
		if s.Organization != org || s.Installation != install || s.Session != session {
			return nil
		}
		info, err := sup.Get(session)
		if err != nil || info.RepoPath != s.CWD {
			return nil
		}
		repo, err := os.Stat(s.CWD)
		if err != nil {
			return nil
		}
		a := hostAuthority{sup, *reply.Policy, repo, brokerCall}
		executor, err := factoryread.New(*reply.Policy, a)
		if err != nil {
			return nil
		}
		return executor
	}
}
