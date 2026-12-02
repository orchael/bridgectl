//go:build linux

package receiptadoption

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
)

var effectBucket = []byte("effects-v2")
var effectGenerationBucket = []byte("effect-generations-v2")
var effectOperationBucket = []byte("effect-operations-v2")

// EffectStore records verified intents only. It has no activation backend and
// cannot detect an old valid database snapshot; it is never a rollback anchor.
type EffectStore struct{ path string }
type stagedEffect struct {
	Fence     EffectFenceV2 `json:"fence"`
	Signature []byte        `json:"signature"`
}
type generationEffect struct {
	Generation       int64  `json:"generation"`
	OperationID      string `json:"operation_id"`
	BindingDigest    string `json:"binding_digest"`
	RevocationStaged bool   `json:"revocation_staged"`
}

// CreateEffectStore provisions an empty journal explicitly; do not call it to
// recover a missing journal. No effect or receipt is issued by this store.
func CreateEffectStore(dir string) (*EffectStore, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "adoption-effects-v2.db")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = f.Close(); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		if _, err := tx.CreateBucket(effectBucket); err != nil {
			return err
		}
		if _, err := tx.CreateBucket(effectGenerationBucket); err != nil {
			return err
		}
		_, err := tx.CreateBucket(effectOperationBucket)
		return err
	})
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
	return &EffectStore{path: path}, nil
}

// OpenEffectStore refuses missing, unsafe, or uninitialized state.
func OpenEffectStore(dir string) (*EffectStore, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	s := &EffectStore{path: filepath.Join(dir, "adoption-effects-v2.db")}
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	err = db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(effectBucket) == nil || tx.Bucket(effectGenerationBucket) == nil || tx.Bucket(effectOperationBucket) == nil {
			return ErrPending
		}
		return nil
	})
	closeErr := db.Close()
	if err != nil {
		return nil, err
	}
	return s, closeErr
}
func (s *EffectStore) open() (*bolt.DB, error) { return (&Journal{path: s.path}).open() }

// Stage persists a signed intent. It returns pending even after successful
// persistence: the signed intent alone cannot safely consume an effect.
func (s *EffectStore) Stage(f EffectFenceV2, sig []byte, authority ed25519.PublicKey, expected BindingV2, now time.Time) error {
	if !VerifyEffectFenceV2(f, sig, authority, expected, now) {
		return ErrPending
	}
	db, err := s.open()
	if err != nil {
		return ErrPending
	}
	defer func() { _ = db.Close() }()
	err = db.Update(func(tx *bolt.Tx) error {
		effects, gens, operations := tx.Bucket(effectBucket), tx.Bucket(effectGenerationBucket), tx.Bucket(effectOperationBucket)
		if effects == nil || gens == nil || operations == nil {
			return ErrPending
		}
		key := generationKey(expected.Binding)
		var current generationEffect
		if raw := gens.Get(key); raw != nil && json.Unmarshal(raw, &current) != nil {
			return ErrPending
		}
		if expected.Generation < current.Generation {
			return ErrStale
		}
		digest, err := DigestV2(expected)
		if err != nil {
			return ErrPending
		}
		operationKey := []byte(expected.OperationID)
		if old := operations.Get(operationKey); old != nil && !bytes.Equal(old, []byte(digest)) {
			return ErrConflict
		}
		if expected.Generation == current.Generation && (current.OperationID != expected.OperationID || current.BindingDigest != digest) {
			return ErrConflict
		}
		if expected.Generation > current.Generation {
			current = generationEffect{Generation: expected.Generation, OperationID: expected.OperationID, BindingDigest: digest}
		}
		if f.Action == "activate" && current.RevocationStaged {
			return ErrStale
		}
		effectKey, _ := json.Marshal([]string{expected.OperationID, f.Action})
		value, err := json.Marshal(stagedEffect{Fence: f, Signature: sig})
		if err != nil {
			return ErrPending
		}
		if old := effects.Get(effectKey); old != nil {
			if !bytes.Equal(old, value) {
				return ErrConflict
			}
			return nil
		}
		if f.Action == "revoke" {
			current.RevocationStaged = true
		}
		generation, err := json.Marshal(current)
		if err != nil {
			return ErrPending
		}
		if err = effects.Put(effectKey, value); err != nil {
			return err
		}
		if err = operations.Put(operationKey, []byte(digest)); err != nil {
			return err
		}
		return gens.Put(key, generation)
	})
	if err != nil {
		if errors.Is(err, ErrStale) || errors.Is(err, ErrConflict) {
			return err
		}
		return ErrPending
	}
	return ErrPending
}
