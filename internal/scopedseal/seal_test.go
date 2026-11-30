package scopedseal

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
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
	return Protocol{Store: s, Boundary: f, KeyID: "key-1", PrivateKey: priv}, s, f, Binding{"org", "installation", "lease", 1, "workspace", "session"}, pub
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
