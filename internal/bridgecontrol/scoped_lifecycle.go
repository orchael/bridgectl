package bridgecontrol

import (
	"context"
	"crypto/ed25519"
	"path/filepath"
	"time"

	"github.com/orchael/bridgectl/internal/scopedseal"
)

// ScopedHost must own protected containment, a rollback-resistant ledger and
// a durable lease hold from before launch through proven termination. With
// serializes access to the immutable execution and authorizes the actor for
// start or sealing independently. A seal must remain possible after expiry.
// Never derive the returned execution from caller-provided metadata.
type ScopedHost interface {
	With(context.Context, scopedseal.Binding, string, bool, func(ScopedExecution) error) error
	RecordReceipt(context.Context, scopedseal.Receipt) error
}

type ScopedExecution struct {
	Binding                                  scopedseal.Binding
	BoundaryID, Directory, Project, Provider string
}

type ScopedLifecycle struct {
	Host     ScopedHost
	Protocol scopedseal.Protocol
}

func (l ScopedLifecycle) with(ctx context.Context, r LeaseSealRequest, start bool, effect func(context.Context, ScopedExecution) error) error {
	p := l.Protocol
	if l.Host == nil || p.Store == nil || p.Boundary == nil || p.Signer == nil || p.KeyID == "" ||
		len(p.PublicKey) != ed25519.PublicKeySize || !validLeaseBinding(r.Lease) || r.UserID == "" ||
		r.OrganizationID == "" || r.InstallationID == "" || r.SessionID == "" || !time.Now().Before(r.ExpiresAt) {
		return scopedseal.ErrBinding
	}
	pub, ok := p.Signer.Public().(ed25519.PublicKey)
	if !ok || !pub.Equal(p.PublicKey) {
		return scopedseal.ErrBinding
	}
	b := scopedseal.Binding{OrganizationID: r.OrganizationID, InstallationID: r.InstallationID,
		SessionID: r.SessionID, LeaseID: r.Lease.LeaseID, WorkspaceID: r.Lease.WorkspaceID, Generation: r.Lease.Generation}
	ctx, cancel := context.WithDeadline(ctx, r.ExpiresAt)
	defer cancel()
	done := false
	err := l.Host.With(ctx, b, r.UserID, start, func(x ScopedExecution) error {
		if ctx.Err() != nil || x.Binding != b || x.BoundaryID == "" || x.Project == "" ||
			!filepath.IsAbs(x.Directory) || filepath.Clean(x.Directory) != x.Directory || x.Directory == "/" ||
			(x.Provider != "codex" && x.Provider != "claude") {
			return scopedseal.ErrBinding
		}
		if err := effect(ctx, x); err != nil {
			return err
		}
		done = true
		return nil
	})
	if err != nil {
		return err
	}
	if !done || ctx.Err() != nil {
		return scopedseal.ErrPending
	}
	return nil
}

func (l ScopedLifecycle) Start(ctx context.Context, r StartRequest) error {
	if r.Lease == nil {
		return scopedseal.ErrBinding
	}
	req := LeaseSealRequest{r.ID, r.OrganizationID, r.InstallationID, r.UserID, r.SessionID, *r.Lease, r.ExpiresAt}
	return l.with(ctx, req, true, func(ctx context.Context, x ScopedExecution) error {
		if r.Directory != x.Directory || r.ProjectID != x.Project || r.Provider != x.Provider {
			return scopedseal.ErrBinding
		}
		if err := l.Protocol.Prepare(ctx, x.Binding, x.BoundaryID); err != nil {
			return err
		}
		return l.Protocol.Start(ctx, x.Binding)
	})
}

func (l ScopedLifecycle) Matches(ctx context.Context, r LeaseSealRequest) (bool, error) {
	err := l.with(ctx, r, false, func(ctx context.Context, x ScopedExecution) error { return l.match(ctx, x) })
	return err == nil, err
}

func (l ScopedLifecycle) match(ctx context.Context, x ScopedExecution) error {
	s := l.Protocol.Store
	return s.WithLock(ctx, x.Binding, func() error {
		_, err := s.Update(ctx, x.Binding, func(r *scopedseal.Record) (*scopedseal.Record, error) {
			if r == nil || r.Binding != x.Binding || r.BoundaryID != x.BoundaryID {
				return nil, scopedseal.ErrBinding
			}
			return r, nil
		})
		return err
	})
}

func (l ScopedLifecycle) Stop(ctx context.Context, r LeaseSealRequest) error {
	return l.with(ctx, r, false, func(ctx context.Context, x ScopedExecution) error {
		if err := l.match(ctx, x); err != nil {
			return err
		}
		receipt, err := l.Protocol.Seal(ctx, x.Binding)
		if err != nil || receipt == nil || receipt.BoundaryID != x.BoundaryID ||
			!scopedseal.Verify(*receipt, x.Binding, l.Protocol.PublicKey) {
			return scopedseal.ErrPending
		}
		return l.Host.RecordReceipt(ctx, *receipt)
	})
}
