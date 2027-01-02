package factoryread

import (
	"context"
	"net/http"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Scope is resolved independently from authenticated control and provider
// state. Never decode it from caller-supplied approval metadata.
type Scope struct {
	Organization, Installation, Project, Session, Provider, CWD string
	Task, Prompt, Turn, Lease, SessionGeneration                string
	ControlGeneration                                           uint64
}

type Request struct {
	Session       string    `json:"sessionId"`
	Task          string    `json:"taskId"`
	Prompt        string    `json:"promptId"`
	Turn          string    `json:"turnId"`
	Lease         string    `json:"leaseId"`
	PolicyVersion uint64    `json:"policyVersion"`
	ID            string    `json:"requestId"`
	Revision      uint64    `json:"revision"`
	Digest        string    `json:"digest"`
	Operation     Operation `json:"operation"`
}

type Policy struct {
	Scope       Scope
	Version     uint64
	From, Until time.Time
	Operations  []Operation
}

// Authority is a trusted host dependency. Current must check owner approval,
// review, lease, revocation, live repository and provider identity. Claim
// must durably consume the exact request once with an audit record and fence
// dispatch against revocation. Any credential is bound to one read-only repo.
// An unconfigured daemon cannot execute or mint a grant from a wire message.
type Authority interface {
	Current(context.Context, Scope, uint64) bool
	Claim(context.Context, Scope, Request, Plan) (token string, ok bool)
}

// DispatchAuthority holds revocation authority in a separate broker. A
// rejected or uncertain RPC must never fall back to local HTTP or Claim.
type DispatchAuthority interface {
	Dispatch(context.Context, Scope, Request, Plan) (Result, error)
}

type Executor struct {
	mu        sync.Mutex
	policy    Policy
	authority Authority
	transport http.RoundTripper
	revoked   bool
}

func New(p Policy, a Authority) (*Executor, error) {
	s := p.Scope
	if a == nil || p.Version == 0 || p.From.IsZero() || !p.Until.After(p.From) || p.Until.Sub(p.From) > time.Hour ||
		len(p.Operations) == 0 || len(p.Operations) > 64 || s.Organization == "" || s.Installation == "" || s.Project == "" ||
		s.Session == "" || s.Task == "" || s.Prompt == "" || s.Turn == "" || s.Lease == "" || s.SessionGeneration == "" || s.ControlGeneration == 0 ||
		(s.Provider != "claude" && s.Provider != "codex") || !filepath.IsAbs(s.CWD) || filepath.Clean(s.CWD) != s.CWD || filepath.Dir(s.CWD) == s.CWD {
		return nil, ErrDenied
	}
	p.Operations = slices.Clone(p.Operations)
	for _, op := range p.Operations {
		if _, err := Compile(op); err != nil {
			return nil, err
		}
	}
	return &Executor{policy: p, authority: a, transport: direct}, nil
}

// Revoke waits for any admitted read. No dispatch can start after it returns.
func (e *Executor) Revoke() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.revoked = true
}

func (e *Executor) active(ctx context.Context, org, install, session string) bool {
	p := e.policy
	now := time.Now()
	return !e.revoked && org == p.Scope.Organization && install == p.Scope.Installation && session == p.Scope.Session &&
		!now.Before(p.From) && now.Before(p.Until) && ctx.Err() == nil && e.authority.Current(ctx, p.Scope, p.Version)
}

type Discovery struct {
	Version    uint64      `json:"policyVersion"`
	Until      time.Time   `json:"expiresAt"`
	Operations []Operation `json:"operations"`
}

func (e *Executor) Discover(ctx context.Context, org, install, session string) (Discovery, bool) {
	if e == nil || !e.mu.TryLock() {
		return Discovery{}, false
	}
	defer e.mu.Unlock()
	if !e.active(ctx, org, install, session) {
		return Discovery{}, false
	}
	p := e.policy
	return Discovery{p.Version, p.Until, slices.Clone(p.Operations)}, true
}

func (e *Executor) Run(ctx context.Context, org, install string, r Request) (Result, error) {
	if e == nil || !e.mu.TryLock() {
		return Result{}, ErrDenied
	}
	defer e.mu.Unlock()
	p := e.policy
	scope := p.Scope
	plan, err := Compile(r.Operation)
	if err != nil || r.Session != scope.Session || r.Task != scope.Task || r.Prompt != scope.Prompt ||
		r.Turn != scope.Turn || r.Lease != scope.Lease || r.ID == "" || len(r.ID) > 128 || r.Revision != 1 ||
		r.Digest != plan.Digest() || r.PolicyVersion != p.Version || !slices.Contains(p.Operations, r.Operation) {
		return Result{}, ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ctx, stop := context.WithDeadline(ctx, p.Until)
	defer stop()
	if !e.active(ctx, org, install, r.Session) {
		return Result{}, ErrDenied
	}
	if remote, ok := e.authority.(DispatchAuthority); ok {
		if plan.Operation != (Operation{Kind: "dev_status"}) {
			return Result{}, ErrDenied
		}
		result, err := remote.Dispatch(ctx, scope, r, plan)
		if err != nil || ctx.Err() != nil || result.Plan != plan || result.Status < 100 ||
			result.Status > 599 || result.Status/100 == 3 || result.SHA != "" || result.Pulls != nil {
			return Result{}, ErrDenied
		}
		return result, nil
	}
	token, ok := e.authority.Claim(ctx, scope, r, plan)
	if !ok || !e.active(ctx, org, install, r.Session) || ctx.Err() != nil {
		return Result{}, ErrDenied
	}
	result, err := execute(ctx, e.transport, plan, token)
	if err != nil || ctx.Err() != nil || !e.active(ctx, org, install, r.Session) {
		return Result{}, ErrDenied
	}
	return result, nil
}

// Resolver selects an independently authorized policy for a live session.
type Resolver func(ctx context.Context, organization, installation, session string) *Executor
