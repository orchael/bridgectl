// Package scopedseal defines the disabled-by-default lease sealing protocol.
// Its interfaces must be implemented by trusted, crash-durable components;
// this package alone does not establish a protected process boundary.
package scopedseal

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
)

var (
	ErrBinding = errors.New("invalid or conflicting binding")
	ErrSealed  = errors.New("execution sealed")
	ErrPending = errors.New("termination proof pending")
)

// Binding identifies one execution; all fields are required and immutable.
type Binding struct {
	OrganizationID string `json:"organization_id"`
	InstallationID string `json:"installation_id"`
	LeaseID        string `json:"lease_id"`
	Generation     int64  `json:"generation"`
	WorkspaceID    string `json:"workspace_id"`
	SessionID      string `json:"session_id"`
}

func (b Binding) valid() bool {
	return b.OrganizationID != "" && b.InstallationID != "" && b.LeaseID != "" && b.Generation > 0 && b.WorkspaceID != "" && b.SessionID != ""
}

// Record is persisted before starting and before sealing. Launching means a
// process might exist, even if the launch call returned an error or timed out.
type Record struct {
	Binding    Binding
	State      string
	BoundaryID string
}

// Store must serialize transactions across all daemon instances and durably
// commit each returned record before Update returns. A missing or rolled-back
// ledger must never be represented as a fresh record for an existing binding.
// The callback may execute side effects and therefore must not be retried.
type Store interface {
	// WithLock serializes the complete callback across daemon instances for the binding.
	WithLock(context.Context, Binding, func() error) error
	Update(context.Context, Binding, func(*Record) (*Record, error)) (*Record, error)
}

// Boundary is trusted only when it enforces atomic cgroup placement and keeps
// the execution from altering or escaping the hierarchy. Empty must return true
// only with fresh, authoritative evidence for the exact durable boundary ID;
// missing state, reboot, loss of access and uncertain observations are errors.
// Launch must atomically place the child and must not leave a pending launch
// that can execute after it returns, even when returning an error or on daemon
// recovery. An ordinary subprocess or process-group launcher is insufficient.
type Boundary interface {
	Launch(context.Context, Binding, string) error
	Stop(context.Context, Binding, string) error
	Empty(context.Context, Binding, string) (bool, error)
}

type Protocol struct {
	Store    Store
	Boundary Boundary
	KeyID    string
	// Signer can be backed by a protected key service; private key material is not required here.
	Signer crypto.Signer
	// PublicKey is the independently provisioned public key for KeyID.
	PublicKey ed25519.PublicKey
}

type Receipt struct {
	Version    int     `json:"version"`
	KeyID      string  `json:"key_id"`
	Binding    Binding `json:"binding"`
	Outcome    string  `json:"outcome"`
	BoundaryID string  `json:"boundary_id"`
	Signature  []byte  `json:"signature"`
}

func payload(r Receipt) ([]byte, error) {
	return json.Marshal(struct {
		Version    int     `json:"version"`
		KeyID      string  `json:"key_id"`
		Binding    Binding `json:"binding"`
		Outcome    string  `json:"outcome"`
		BoundaryID string  `json:"boundary_id"`
	}{r.Version, r.KeyID, r.Binding, r.Outcome, r.BoundaryID})
}

// Verify validates the immutable binding and signature against a registered key.
func Verify(r Receipt, expected Binding, key ed25519.PublicKey) bool {
	if r.Version != 1 || r.KeyID == "" || r.Binding != expected || !expected.valid() || (r.Outcome != "never_started" && r.Outcome != "terminated") || r.BoundaryID == "" || len(key) != ed25519.PublicKeySize {
		return false
	}
	b, err := payload(r)
	return err == nil && ed25519.Verify(key, b, r.Signature)
}

// Prepare must occur only after trusted provisioning has reserved this exact
// binding and a unique protected boundary ID. A missing record at Seal is not
// evidence that execution never started.
func (p Protocol) Prepare(ctx context.Context, b Binding, boundaryID string) error {
	if p.Store == nil || !b.valid() || boundaryID == "" {
		return ErrBinding
	}
	return p.Store.WithLock(ctx, b, func() error {
		_, err := p.Store.Update(ctx, b, func(r *Record) (*Record, error) {
			if r != nil {
				if r.Binding != b {
					return nil, ErrBinding
				}
				if r.State == "sealed_unknown" {
					return nil, ErrSealed
				}
				if r.BoundaryID != boundaryID {
					return nil, ErrBinding
				}
				return r, nil
			}
			return &Record{Binding: b, State: "prepared", BoundaryID: boundaryID}, nil
		})
		return err
	})
}

// Start persists intent in a separate transaction before invoking the boundary.
// An uncertain launch cannot be retried or reclassified as never-started.
func (p Protocol) Start(ctx context.Context, b Binding) error {
	if p.Store == nil || p.Boundary == nil || !b.valid() {
		return ErrBinding
	}
	return p.Store.WithLock(ctx, b, func() error {
		r, err := p.Store.Update(ctx, b, func(r *Record) (*Record, error) {
			if r == nil || r.Binding != b {
				return nil, ErrBinding
			}
			if r.State != "prepared" {
				return nil, ErrSealed
			}
			r.State = "launching"
			return r, nil
		})
		if err != nil {
			return err
		}
		if err := p.Boundary.Launch(ctx, b, r.BoundaryID); err != nil {
			return err
		}
		_, err = p.Store.Update(ctx, b, func(current *Record) (*Record, error) {
			if current == nil || current.Binding != b || current.State != "launching" || current.BoundaryID != r.BoundaryID {
				return nil, ErrPending
			}
			current.State = "running"
			return current, nil
		})
		return err
	})
}

// Seal commits the tombstone before touching the boundary. Replays preserve
// never-started evidence; launching and all ambiguous states require fresh
// boundary evidence and never become proof merely because a stop succeeded.
func (p Protocol) Seal(ctx context.Context, b Binding) (*Receipt, error) {
	if p.Store == nil || !b.valid() {
		return nil, ErrBinding
	}
	var receipt *Receipt
	err := p.Store.WithLock(ctx, b, func() error {
		r, err := p.Store.Update(ctx, b, func(r *Record) (*Record, error) {
			if r == nil {
				// Persist a denial even though absence cannot prove never-started.
				return &Record{Binding: b, State: "sealed_unknown"}, nil
			}
			if r.Binding != b {
				return nil, ErrPending
			}
			if r.State == "sealed_unknown" {
				return r, nil
			}
			if r.BoundaryID == "" {
				return nil, ErrPending
			}
			switch r.State {
			case "prepared":
				r.State = "sealed_never_started"
			case "launching", "running":
				r.State = "sealed_pending"
			case "sealed_never_started", "sealed_pending":
			default:
				return nil, ErrPending
			}
			return r, nil
		})
		if err != nil {
			return err
		}
		if r.State == "sealed_unknown" {
			return ErrPending
		}
		outcome := "never_started"
		if r.State == "sealed_pending" {
			if p.Boundary == nil {
				return ErrPending
			}
			if err := p.Boundary.Stop(ctx, b, r.BoundaryID); err != nil {
				return ErrPending
			}
			empty, err := p.Boundary.Empty(ctx, b, r.BoundaryID)
			if err != nil || !empty {
				return ErrPending
			}
			outcome = "terminated"
		}
		if p.KeyID == "" || p.Signer == nil || len(p.PublicKey) != ed25519.PublicKeySize {
			return ErrPending
		}
		publicKey, ok := p.Signer.Public().(ed25519.PublicKey)
		if !ok || !bytes.Equal(publicKey, p.PublicKey) {
			return ErrPending
		}
		receipt = &Receipt{Version: 1, KeyID: p.KeyID, Binding: b, Outcome: outcome, BoundaryID: r.BoundaryID}
		data, err := payload(*receipt)
		if err != nil {
			return fmt.Errorf("encode receipt: %w", err)
		}
		signature, err := p.Signer.Sign(rand.Reader, data, crypto.Hash(0))
		if err != nil || !ed25519.Verify(p.PublicKey, data, signature) {
			receipt = nil
			return ErrPending
		}
		receipt.Signature = signature
		return nil
	})
	if err != nil {
		return nil, err
	}
	return receipt, nil
}

// Input serializes the actual input effect with Start and Seal. The callback
// must perform the effect exactly once and must not be retried; an error can
// mean that input was delivered. A valid local state is not a current-lease or
// rollback fence: callers must independently hold an authoritative fence for
// the entire callback. This disabled prototype is not wired to daemon input.
func (p Protocol) Input(ctx context.Context, b Binding, effect func() error) error {
	if p.Store == nil || !b.valid() || effect == nil {
		return ErrBinding
	}
	return p.Store.WithLock(ctx, b, func() error {
		_, err := p.Store.Update(ctx, b, func(r *Record) (*Record, error) {
			if r == nil || r.Binding != b || r.BoundaryID == "" {
				return nil, ErrPending
			}
			switch r.State {
			case "running":
				return r, nil
			case "sealed_never_started", "sealed_pending":
				return nil, ErrSealed
			default:
				return nil, ErrPending
			}
		})
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		return effect()
	})
}
