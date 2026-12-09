//go:build linux

package receiptadoption

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
)

var hostEffectBucket = []byte("host-effects-v2")

type hostEffectEntry struct {
	Request   HostEffectRequest `json:"request"`
	Target    HostEffectTarget  `json:"target"`
	Attempted bool              `json:"attempted"`
}

// HostEffectStore records immutable request identities. It does not protect
// against restored snapshots and must never grant permission to execute.
type HostEffectStore struct{ path string }

// CreateHostEffectStore explicitly provisions a new journal, never as recovery.
func CreateHostEffectStore(dir string) (*HostEffectStore, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "host-effects-v2.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucket(hostEffectBucket); return err })
	closeErr := db.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	err = d.Sync()
	closeErr = d.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	return &HostEffectStore{path: path}, nil
}

// OpenHostEffectStore never recreates an absent journal.
func OpenHostEffectStore(dir string) (*HostEffectStore, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	s := &HostEffectStore{path: filepath.Join(dir, "host-effects-v2.db")}
	db, err := (&Journal{path: s.path}).open()
	if err != nil {
		return nil, ErrPending
	}
	defer func() { _ = db.Close() }()
	if err := db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(hostEffectBucket) == nil {
			return ErrPending
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s, nil
}

// Record stores an exact identity before contacting Desktops. Duplicate bytes
// are idempotent; any change to an effect ID is a conflict. It never dispatches.
func (s *HostEffectStore) Record(r HostEffectRequest, t HostEffectTarget) error {
	if s == nil || !canonicalUUID(r.OperationID) || !canonicalUUID(r.EffectID) || !canonicalUUID(r.HostIncarnation) || !canonicalUUID(r.SessionID) || !canonicalUUID(t.LeaseID) || !canonicalUUID(t.WorkspaceID) || !canonicalUUID(t.InstallationID) || t.Generation <= 0 || (r.Action != "start" && r.Action != "input") || !validHash(r.BindingDigest) || !validHash(r.Checkpoint) || !validHash(r.PayloadDigest) {
		return ErrPending
	}
	value, err := json.Marshal(hostEffectEntry{Request: r, Target: t})
	if err != nil {
		return ErrPending
	}
	db, err := (&Journal{path: s.path}).open()
	if err != nil {
		return ErrPending
	}
	defer func() { _ = db.Close() }()
	return db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(hostEffectBucket)
		if b == nil {
			return ErrPending
		}
		key := []byte(r.EffectID)
		if prior := b.Get(key); prior != nil {
			var old hostEffectEntry
			if json.Unmarshal(prior, &old) != nil {
				return ErrPending
			}
			if old.Request != r || old.Target != t {
				return ErrConflict
			}
			return nil
		}
		return b.Put(key, value)
	})
}

// Lookup returns only the immutable original request for reconciliation.
func (s *HostEffectStore) Lookup(effectID string) (HostEffectRequest, HostEffectTarget, error) {
	var entry hostEffectEntry
	if s == nil || !canonicalUUID(effectID) {
		return entry.Request, entry.Target, ErrPending
	}
	db, err := (&Journal{path: s.path}).open()
	if err != nil {
		return entry.Request, entry.Target, ErrPending
	}
	defer func() { _ = db.Close() }()
	err = db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(hostEffectBucket)
		if b == nil {
			return ErrPending
		}
		raw := b.Get([]byte(effectID))
		if raw == nil || json.Unmarshal(raw, &entry) != nil || entry.Request.EffectID != effectID {
			return ErrPending
		}
		return nil
	})
	if err != nil {
		return HostEffectRequest{}, HostEffectTarget{}, ErrPending
	}
	return entry.Request, entry.Target, nil
}

// ReserveRecorded durably records the exact request before one POST. An
// uncertain result must use ReconcileEffect, never an automatic second POST.
func (s *HostEffectStore) ReserveRecorded(ctx context.Context, client HostEffectClient, request HostEffectRequest, target HostEffectTarget) (*HostEffectObservation, error) {
	if err := s.Record(request, target); err != nil {
		return nil, err
	}
	db, err := (&Journal{path: s.path}).open()
	if err != nil {
		return nil, ErrPending
	}
	err = db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(hostEffectBucket)
		if b == nil {
			return ErrPending
		}
		var entry hostEffectEntry
		if json.Unmarshal(b.Get([]byte(request.EffectID)), &entry) != nil || entry.Request != request || entry.Target != target || entry.Attempted {
			return ErrPending
		}
		entry.Attempted = true
		raw, err := json.Marshal(entry)
		if err != nil {
			return ErrPending
		}
		return b.Put([]byte(request.EffectID), raw)
	})
	closeErr := db.Close()
	if err != nil || closeErr != nil {
		return nil, ErrPending
	}
	return client.Reserve(ctx, request, target)
}

// ReconcileEffect uses only the stored original identity in a read-only GET.
// The observation cannot authorize dispatch or prove current lease ownership.
func (s *HostEffectStore) ReconcileEffect(ctx context.Context, client HostEffectClient, effectID string) (*HostEffectObservation, error) {
	request, target, err := s.Lookup(effectID)
	if err != nil {
		return nil, err
	}
	return client.Lookup(ctx, request, target)
}
