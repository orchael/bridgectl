//go:build linux

package scopedseal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileStoreRecoveryAndLostLedger(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := CreateFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	p, _, boundary, b, pub := fixture(t)
	p.Store = store
	ctx := context.Background()
	if err := p.Prepare(ctx, b, "boundary"); err != nil {
		t.Fatal(err)
	}
	boundary.launchErr = errors.New("lost response")
	if err := p.Start(ctx, b); err == nil {
		t.Fatal("expected ambiguous launch")
	}
	store, err = OpenFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	p.Store = store
	if _, err := p.Seal(ctx, b); !errors.Is(err, ErrPending) {
		t.Fatalf("missing proof: %v", err)
	}
	boundary.empty = true
	r, err := p.Seal(ctx, b)
	if err != nil || r.Outcome != "terminated" || !Verify(*r, b, pub) {
		t.Fatalf("receipt: %+v %v", r, err)
	}
	store, err = OpenFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	p.Store = store
	if err := p.Input(ctx, b, func() error { t.Error("input after recovery"); return nil }); !errors.Is(err, ErrSealed) {
		t.Fatalf("sealed input after recovery: %v", err)
	}
	changed := b
	changed.WorkspaceID = "substitution"
	if err := p.Prepare(ctx, changed, "boundary"); !errors.Is(err, ErrBinding) {
		t.Fatalf("changed binding: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "scoped-seal.db")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileStore(dir); err == nil {
		t.Fatal("lost ledger was reopened")
	}
	if _, err := p.Seal(ctx, b); err == nil {
		t.Fatal("lost ledger produced proof")
	}
}
func TestFileStoreBindingLockAcrossInstances(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	a, err := CreateFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, binding, _ := fixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- a.WithLock(context.Background(), binding, func() error { close(entered); <-release; return nil })
	}()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := b.WithLock(ctx, binding, func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lock: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := b.WithLock(context.Background(), binding, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}
func TestFileStoreRejectsUnsafeDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateFileStore(dir); err == nil {
		t.Fatal("accepted shared directory")
	}
}

func TestUnknownSealDenialSurvivesRecovery(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := CreateFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	p, _, boundary, binding, _ := fixture(t)
	p.Store = store
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if receipt, err := p.Seal(ctx, binding); receipt != nil || !errors.Is(err, ErrPending) {
			t.Fatalf("unknown seal: %+v %v", receipt, err)
		}
	}
	store, err = OpenFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	p.Store = store
	if err := p.Prepare(ctx, binding, "boundary"); !errors.Is(err, ErrSealed) {
		t.Fatalf("delayed prepare: %v", err)
	}
	if err := p.Start(ctx, binding); !errors.Is(err, ErrSealed) {
		t.Fatalf("delayed start: %v", err)
	}
	if err := p.Input(ctx, binding, func() error { t.Error("late input delivered"); return nil }); !errors.Is(err, ErrPending) {
		t.Fatalf("delayed input: %v", err)
	}
	if boundary.launches != 0 {
		t.Fatal("launched after seal")
	}
	if receipt, err := p.Seal(ctx, binding); receipt != nil || !errors.Is(err, ErrPending) {
		t.Fatalf("recovery must not invent proof: %+v %v", receipt, err)
	}
}

func TestConcurrentPrepareAndSealDeniesDelayedStart(t *testing.T) {
	for i := 0; i < 100; i++ {
		p, _, _, binding, _ := fixture(t)
		ctx := context.Background()
		begin := make(chan struct{})
		prepared := make(chan error, 1)
		sealed := make(chan error, 1)
		go func() { <-begin; prepared <- p.Prepare(ctx, binding, "boundary") }()
		go func() { <-begin; _, err := p.Seal(ctx, binding); sealed <- err }()
		close(begin)
		prepareErr, sealErr := <-prepared, <-sealed
		if prepareErr != nil && !errors.Is(prepareErr, ErrSealed) {
			t.Fatalf("prepare: %v", prepareErr)
		}
		if sealErr != nil && !errors.Is(sealErr, ErrPending) {
			t.Fatalf("seal: %v", sealErr)
		}
		if err := p.Start(ctx, binding); !errors.Is(err, ErrSealed) {
			t.Fatalf("start after seal: %v", err)
		}
	}
}
