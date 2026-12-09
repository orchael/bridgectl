//go:build linux

package receiptadoption

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func TestHostEffectStoreRecoveryAndConflicts(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := CreateHostEffectStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := func(n string) string { return "00000000-0000-4000-8000-00000000000" + n }
	r := HostEffectRequest{OperationID: id("1"), EffectID: id("2"), HostIncarnation: id("3"), SessionID: id("4"), BindingDigest: strings.Repeat("a", 64), Checkpoint: strings.Repeat("b", 64), PayloadDigest: strings.Repeat("c", 64), Action: "input"}
	target := HostEffectTarget{LeaseID: id("5"), Generation: 1, WorkspaceID: id("6"), InstallationID: id("7")}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Record(r, target); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	s, err = OpenHostEffectStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, gotTarget, err := s.Lookup(r.EffectID)
	if err != nil || got != r || gotTarget != target {
		t.Fatalf("recovery: %+v %+v %v", got, gotTarget, err)
	}
	// Even an uncertain failed attempt is marked before network I/O and survives reopening.
	if _, err := s.ReserveRecorded(context.Background(), HostEffectClient{}, r, target); !errors.Is(err, ErrPending) {
		t.Fatalf("unavailable client: %v", err)
	}
	s, err = OpenHostEffectStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := (&Journal{path: s.path}).open()
	if err != nil {
		t.Fatal(err)
	}
	err = db.View(func(tx *bolt.Tx) error {
		var entry hostEffectEntry
		if err := json.Unmarshal(tx.Bucket(hostEffectBucket).Get([]byte(r.EffectID)), &entry); err != nil {
			return err
		}
		if !entry.Attempted {
			t.Error("attempt not durable")
		}
		return nil
	})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReserveRecorded(context.Background(), HostEffectClient{}, r, target); !errors.Is(err, ErrPending) {
		t.Fatalf("repeat attempt: %v", err)
	}
	changed := r
	changed.PayloadDigest = strings.Repeat("d", 64)
	if err := s.Record(changed, target); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed payload: %v", err)
	}
	changedTarget := target
	changedTarget.Generation++
	if err := s.Record(r, changedTarget); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed generation: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "host-effects-v2.db")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenHostEffectStore(dir); err == nil {
		t.Fatal("reopened missing ledger")
	}
	if _, _, err := s.Lookup(r.EffectID); !errors.Is(err, ErrPending) {
		t.Fatalf("lost ledger: %v", err)
	}
}
