package bridgecontrol

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/scopedseal"
)

type lifecycleFixture struct {
	x                           ScopedExecution
	record                      *scopedseal.Record
	launched, stopped, received int
}

func (f *lifecycleFixture) With(_ context.Context, _ scopedseal.Binding, _ string, _ bool, fn func(ScopedExecution) error) error {
	return fn(f.x)
}
func (f *lifecycleFixture) RecordReceipt(context.Context, scopedseal.Receipt) error {
	f.received++
	return nil
}
func (f *lifecycleFixture) WithLock(_ context.Context, _ scopedseal.Binding, fn func() error) error {
	return fn()
}
func (f *lifecycleFixture) Update(_ context.Context, _ scopedseal.Binding, fn func(*scopedseal.Record) (*scopedseal.Record, error)) (*scopedseal.Record, error) {
	r, err := fn(f.record)
	if err == nil {
		f.record = r
	}
	return r, err
}
func (f *lifecycleFixture) Launch(context.Context, scopedseal.Binding, string) error {
	f.launched++
	return nil
}
func (f *lifecycleFixture) Stop(context.Context, scopedseal.Binding, string) error {
	f.stopped++
	return nil
}
func (f *lifecycleFixture) Empty(context.Context, scopedseal.Binding, string) (bool, error) {
	return true, nil
}

func TestLifecycleRechecksBeforeStop(t *testing.T) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	lease := LeaseBinding{LeaseID: uuid.NewString(), WorkspaceID: uuid.NewString(), Generation: 1}
	b := scopedseal.Binding{OrganizationID: "org", InstallationID: "install", SessionID: "session", LeaseID: lease.LeaseID, WorkspaceID: lease.WorkspaceID, Generation: 1}
	f := &lifecycleFixture{x: ScopedExecution{b, "boundary", "/fixture", "project", "codex"}}
	l := ScopedLifecycle{f, scopedseal.Protocol{Store: f, Boundary: f, KeyID: "test", Signer: key, PublicKey: pub}}
	exp := time.Now().Add(15 * time.Second)
	s := StartRequest{"id", "org", "install", "user", "session", "/fixture", "codex", "project", exp, &lease}
	r := LeaseSealRequest{"stop", "org", "install", "user", "session", lease, exp}
	if err := l.Start(ctx, s); err != nil {
		t.Fatal(err)
	}
	if ok, err := l.Matches(ctx, r); !ok || err != nil {
		t.Fatal(err)
	}
	f.x.Binding.Generation++
	if l.Stop(ctx, r) == nil || f.stopped != 0 {
		t.Fatal("stale stop")
	}
	f.x.Binding = b
	if err := l.Stop(ctx, r); err != nil {
		t.Fatal(err)
	}
	if l.Start(ctx, s) == nil || f.launched != 1 || f.stopped != 1 || f.received != 1 {
		t.Fatal("fence or receipt failure")
	}
}
