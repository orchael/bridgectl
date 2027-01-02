package factoryread

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

// DevGrant is provisioned by the trusted broker only. Hold must verify
// independent review, owner consent and live scope, and serialize revocation
// against the entire effect. Never construct it from the daemon's request.
type DevGrant struct {
	Policy        Policy
	Request       Request
	Review, Owner string
}

type DevHold func(context.Context, DevGrant, func() error) error

type devAuthority struct {
	db          *bolt.DB
	grant       DevGrant
	key, record []byte
	hold        DevHold
}

const devBucket = "dev-status-v1"

// Bolt excludes a second process. Serialize all handles in this process
// through dispatch, including handles reopened for the same grant.
var devDispatch sync.Mutex

type DevBroker struct {
	a        *devAuthority
	executor *Executor
}

// Policy returns an isolated copy only while the owner hold permits discovery.
func (b *DevBroker) Policy(ctx context.Context, org, install, session string) (Policy, bool) {
	d, ok := b.Discover(ctx, org, install, session)
	if !ok {
		return Policy{}, false
	}
	p := b.a.grant.Policy
	p.Operations = d.Operations
	return p, true
}

// BindDevStatus requires an existing protected, synchronous broker database.
// Reopening a grant never resets a claim or a revocation.
func BindDevStatus(db *bolt.DB, g DevGrant, hold DevHold) (*DevBroker, error) {
	p, r := g.Policy, g.Request
	s := p.Scope
	op := Operation{Kind: "dev_status"}
	plan, err := Compile(op)
	if db == nil || db.NoSync || hold == nil || err != nil || g.Owner == "" || g.Review == "" ||
		len(p.Operations) != 1 || p.Operations[0] != op || p.Until.Sub(p.From) > 5*time.Minute ||
		r.Operation != op || r.Session != s.Session || r.Task != s.Task || r.Turn != s.Turn ||
		r.Prompt != s.Prompt || r.Lease != s.Lease || r.PolicyVersion != p.Version ||
		r.ID == "" || len(r.ID) > 128 || r.Revision != 1 || r.Digest != plan.Digest() {
		return nil, ErrDenied
	}
	g.Policy.Operations = []Operation{op}
	key, err := json.Marshal([]string{s.Organization, s.Installation, r.ID})
	if err != nil {
		return nil, ErrDenied
	}
	record, err := json.Marshal(g)
	if err != nil {
		return nil, ErrDenied
	}
	a := &devAuthority{db, g, key, record, hold}
	e, err := New(g.Policy, a)
	if err != nil {
		return nil, err
	}
	return &DevBroker{a, e}, nil
}

func (a *devAuthority) Current(ctx context.Context, s Scope, version uint64) bool {
	p := a.grant.Policy
	if end, ok := ctx.Deadline(); ok && !time.Now().Before(end) {
		return false
	}
	return s == p.Scope && version == p.Version && ctx.Err() == nil &&
		!time.Now().Before(p.From) && time.Now().Before(p.Until)
}

func (a *devAuthority) Claim(ctx context.Context, s Scope, r Request, plan Plan) (string, bool) {
	if a.grant.Request != r || plan.Digest() != r.Digest {
		return "", false
	}
	err := a.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(devBucket))
		if err != nil || b.Get(a.key) != nil || b.Get(append([]byte("revoked/"), a.key...)) != nil || !a.Current(ctx, s, r.PolicyVersion) {
			return ErrDenied
		}
		return b.Put(a.key, a.record)
	})
	return "", err == nil
}

func (a *devAuthority) unused() bool {
	return a.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(devBucket))
		if b != nil && (b.Get(a.key) != nil || b.Get(append([]byte("revoked/"), a.key...)) != nil) {
			return ErrDenied
		}
		return nil
	}) == nil
}

func (a *devAuthority) withHold(ctx context.Context, effect func() error) error {
	g := a.grant
	ctx, cancel := context.WithDeadline(ctx, g.Policy.Until)
	defer cancel()
	if ctx.Err() != nil {
		return ErrDenied
	}
	g.Policy.Operations = []Operation{g.Request.Operation}
	return a.hold(ctx, g, effect)
}

func (b *DevBroker) Discover(ctx context.Context, org, install, session string) (Discovery, bool) {
	if !devDispatch.TryLock() {
		return Discovery{}, false
	}
	defer devDispatch.Unlock()
	var d Discovery
	var ok bool
	err := b.a.withHold(ctx, func() error {
		if !b.a.unused() {
			return ErrDenied
		}
		d, ok = b.executor.Discover(ctx, org, install, session)
		return nil
	})
	if err != nil || !ok {
		return Discovery{}, false
	}
	return d, true
}

func (b *DevBroker) Run(ctx context.Context, org, install string, r Request) (Result, error) {
	if r != b.a.grant.Request || !devDispatch.TryLock() {
		return Result{}, ErrDenied
	}
	defer devDispatch.Unlock()
	var result Result
	var ran bool
	err := b.a.withHold(ctx, func() error {
		var runErr error
		result, runErr = b.executor.Run(ctx, org, install, r)
		ran = runErr == nil
		return runErr
	})
	if err != nil || !ran {
		return Result{}, ErrDenied
	}
	return result, nil
}

// Revoke retains any prior claim. A successful return fences every handle.
func (b *DevBroker) Revoke() error {
	devDispatch.Lock()
	defer devDispatch.Unlock()
	return b.a.db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(devBucket))
		if err != nil {
			return err
		}
		if bucket.Get(append([]byte("revoked/"), b.a.key...)) != nil {
			return nil
		}
		return bucket.Put(append([]byte("revoked/"), b.a.key...), b.a.record)
	})
}
