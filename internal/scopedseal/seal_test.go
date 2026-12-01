package scopedseal

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"strconv"
	"sync"
	"testing"
	"time"
)

type fakeStore struct {
	lock    sync.Mutex
	mu      sync.Mutex
	records map[string]Record
}

func key(b Binding) string {
	return b.OrganizationID + "/" + b.InstallationID + "/" + b.LeaseID + "/" + strconv.FormatInt(b.Generation, 10)
}
func (s *fakeStore) WithLock(_ context.Context, _ Binding, f func() error) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	return f()
}
func (s *fakeStore) Update(_ context.Context, b Binding, f func(*Record) (*Record, error)) (*Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var r *Record
	if v, ok := s.records[key(b)]; ok {
		r = &v
	}
	next, err := f(r)
	if err != nil {
		return nil, err
	}
	if next != nil {
		s.records[key(b)] = *next
		copy := *next
		return &copy, nil
	}
	return nil, nil
}

type fakeBoundary struct {
	launchErr, stopErr, emptyErr error
	empty                        bool
	launches                     int
	entered, release             chan struct{}
}

func (f *fakeBoundary) Launch(context.Context, Binding, string) error {
	f.launches++
	if f.entered != nil {
		close(f.entered)
		<-f.release
	}
	return f.launchErr
}
func (f *fakeBoundary) Stop(context.Context, Binding, string) error { return f.stopErr }
func (f *fakeBoundary) Empty(context.Context, Binding, string) (bool, error) {
	return f.empty, f.emptyErr
}
func fixture(t *testing.T) (Protocol, *fakeStore, *fakeBoundary, Binding, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeStore{records: map[string]Record{}}
	f := &fakeBoundary{}
	return Protocol{Store: s, Boundary: f, KeyID: "key-1", Signer: priv, PublicKey: pub}, s, f, Binding{"org", "installation", "lease", 1, "workspace", "session"}, pub
}
func TestSealNeverStartedReplayAndReceiptIntegrity(t *testing.T) {
	p, s, _, b, pub := fixture(t)
	ctx := context.Background()
	if _, err := p.Seal(ctx, b); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	if err := p.Prepare(ctx, b, "boundary-1"); err != nil {
		t.Fatal(err)
	}
	r, err := p.Seal(ctx, b)
	if err != nil || r.Outcome != "never_started" || !Verify(*r, b, pub) {
		t.Fatalf("receipt: %+v %v", r, err)
	}
	p.Store = s
	r2, err := p.Seal(ctx, b)
	if err != nil || !Verify(*r2, b, pub) {
		t.Fatalf("replay: %v", err)
	}
	if err := p.Start(ctx, b); !errors.Is(err, ErrSealed) {
		t.Fatal(err)
	}
	changed := b
	changed.SessionID = "other"
	if Verify(*r, changed, pub) {
		t.Fatal("accepted wrong binding")
	}
	r.Outcome = "terminated"
	if Verify(*r, b, pub) {
		t.Fatal("accepted tampered outcome")
	}
	if _, err := p.Seal(ctx, changed); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
}
func TestAmbiguousStartRequiresFreshBoundaryEvidence(t *testing.T) {
	p, _, f, b, pub := fixture(t)
	ctx := context.Background()
	if err := p.Prepare(ctx, b, "boundary-1"); err != nil {
		t.Fatal(err)
	}
	f.launchErr = errors.New("response lost")
	if err := p.Start(ctx, b); err == nil {
		t.Fatal("expected unknown launch")
	}
	if err := p.Input(ctx, b, func() error { t.Error("input on uncertain start"); return nil }); !errors.Is(err, ErrPending) {
		t.Fatalf("uncertain input: %v", err)
	}
	if _, err := p.Seal(ctx, b); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	f.empty = true
	f.emptyErr = errors.New("missing telemetry")
	if _, err := p.Seal(ctx, b); !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
	f.emptyErr = nil
	r, err := p.Seal(ctx, b)
	if err != nil || r.Outcome != "terminated" || !Verify(*r, b, pub) {
		t.Fatalf("receipt: %+v %v", r, err)
	}
	if err := p.Start(ctx, b); !errors.Is(err, ErrSealed) {
		t.Fatal(err)
	}
	newer := b
	newer.Generation++
	newer.SessionID = "new-session"
	newer.WorkspaceID = "new-workspace"
	if err := p.Prepare(ctx, newer, "boundary-2"); err != nil {
		t.Fatal(err)
	}
	if err := p.Start(ctx, newer); err == nil {
		t.Fatal("expected fake launch error")
	}
	if f.launches != 2 {
		t.Fatal(f.launches)
	}
}
func TestSealWaitsForLaunching(t *testing.T) {
	p, _, f, b, _ := fixture(t)
	ctx := context.Background()
	f.entered = make(chan struct{})
	f.release = make(chan struct{})
	if err := p.Prepare(ctx, b, "boundary-1"); err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() { started <- p.Start(ctx, b) }()
	<-f.entered
	sealed := make(chan error, 1)
	go func() { _, err := p.Seal(ctx, b); sealed <- err }()
	select {
	case err := <-sealed:
		t.Fatalf("seal passed in-flight launch: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(f.release)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	if err := <-sealed; !errors.Is(err, ErrPending) {
		t.Fatal(err)
	}
}

// externalSigner models a protected signer: the protocol receives only a public
// key and a signing operation, never the key material held by the service.
type externalSigner struct {
	public ed25519.PublicKey
	sign   func([]byte) ([]byte, error)
}

func (s externalSigner) Public() crypto.PublicKey { return s.public }
func (s externalSigner) Sign(_ io.Reader, message []byte, opts crypto.SignerOpts) ([]byte, error) {
	if opts.HashFunc() != crypto.Hash(0) {
		return nil, errors.New("unexpected hash")
	}
	return s.sign(message)
}
func TestProtectedSignerIdentityAndFailure(t *testing.T) {
	p, _, _, b, pub := fixture(t)
	priv := p.Signer.(ed25519.PrivateKey)
	signer := externalSigner{public: pub, sign: func(message []byte) ([]byte, error) { return ed25519.Sign(priv, message), nil }}
	p.Signer = signer
	ctx := context.Background()
	if err := p.Prepare(ctx, b, "boundary"); err != nil {
		t.Fatal(err)
	}
	p.PublicKey = make(ed25519.PublicKey, ed25519.PublicKeySize)
	if r, err := p.Seal(ctx, b); r != nil || !errors.Is(err, ErrPending) {
		t.Fatalf("wrong key: %+v %v", r, err)
	}
	p.PublicKey = pub
	signer.sign = func([]byte) ([]byte, error) { return nil, errors.New("offline") }
	p.Signer = signer
	if r, err := p.Seal(ctx, b); r != nil || !errors.Is(err, ErrPending) {
		t.Fatalf("offline: %+v %v", r, err)
	}
	signer.sign = func([]byte) ([]byte, error) { return make([]byte, ed25519.SignatureSize), nil }
	p.Signer = signer
	if r, err := p.Seal(ctx, b); r != nil || !errors.Is(err, ErrPending) {
		t.Fatalf("bad signature: %+v %v", r, err)
	}
	signer.sign = func(message []byte) ([]byte, error) { return ed25519.Sign(priv, message), nil }
	p.Signer = signer
	receipt, err := p.Seal(ctx, b)
	if err != nil || !Verify(*receipt, b, pub) {
		t.Fatalf("recovery: %+v %v", receipt, err)
	}
	receipt.KeyID = "another-key"
	if Verify(*receipt, b, pub) {
		t.Fatal("accepted changed key ID")
	}
}

func TestInputCannotPassSeal(t *testing.T) {
	p, _, f, b, _ := fixture(t)
	ctx := context.Background()
	if err := p.Prepare(ctx, b, "boundary"); err != nil {
		t.Fatal(err)
	}
	if err := p.Start(ctx, b); err != nil {
		t.Fatal(err)
	}
	f.empty = true
	if _, err := p.Seal(ctx, b); err != nil {
		t.Fatal(err)
	}
	called := false
	if err := p.Input(ctx, b, func() error { called = true; return nil }); !errors.Is(err, ErrSealed) || called {
		t.Fatalf("late input: %v called=%v", err, called)
	}
	newer := b
	newer.Generation++
	newer.SessionID = "new-session"
	newer.WorkspaceID = "new-workspace"
	if err := p.Prepare(ctx, newer, "new-boundary"); err != nil {
		t.Fatal(err)
	}
	if err := p.Start(ctx, newer); err != nil {
		t.Fatal(err)
	}
	if err := p.Input(ctx, newer, func() error { called = true; return nil }); err != nil || !called {
		t.Fatalf("new generation input: %v", err)
	}
}
func TestSealWaitsForInFlightInput(t *testing.T) {
	p, _, f, b, _ := fixture(t)
	ctx := context.Background()
	f.empty = true
	if err := p.Prepare(ctx, b, "boundary"); err != nil {
		t.Fatal(err)
	}
	if err := p.Start(ctx, b); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	completed := make(chan error, 1)
	go func() { completed <- p.Input(ctx, b, func() error { close(entered); <-release; return nil }) }()
	<-entered
	sealed := make(chan error, 1)
	go func() { _, err := p.Seal(ctx, b); sealed <- err }()
	select {
	case err := <-sealed:
		t.Fatalf("seal passed in-flight input: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-completed; err != nil {
		t.Fatal(err)
	}
	if err := <-sealed; err != nil {
		t.Fatal(err)
	}
	if err := p.Input(ctx, b, func() error { t.Error("late input delivered"); return nil }); !errors.Is(err, ErrSealed) {
		t.Fatal(err)
	}
}
