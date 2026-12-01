// Package receiptadoption implements an offline, disabled-by-default decision
// journal. A privileged transport and independently anchored rollback protection
// are required before its evidence can authorize production key registration.
package receiptadoption

import (
	"bytes"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"
)

var ErrPending = errors.New("adoption decision unavailable")
var ErrConflict = errors.New("adoption binding conflict")
var ErrStale = errors.New("stale lease generation")

var operations = []byte("operations-v1")
var generations = []byte("generations-v1")

// Binding uses the DEVICE-31 identity fields. PublicKey is the staged Ed25519
// public key, encoded as base64 by JSON; private key bytes never cross this API.
type Binding struct {
	OperationID    string `json:"operation_id"`
	TenantID       string `json:"tenant_id"`
	ProvisionJobID string `json:"provision_job_id"`
	BindJobID      string `json:"bind_job_id"`
	OrganizationID string `json:"organization_id"`
	InstallationID string `json:"installation_id"`
	LeaseID        string `json:"lease_id"`
	Generation     int64  `json:"generation"`
	InstanceID     string `json:"instance_id"`
	ImageID        string `json:"image_id"`
	DeviceID       string `json:"device_id"`
	KeyID          string `json:"key_id"`
	PublicKey      []byte `json:"public_key"`
}

type Authorization struct {
	Version   int     `json:"version"`
	Binding   Binding `json:"binding"`
	Decision  string  `json:"decision"`
	ExpiresAt int64   `json:"expires_at"`
}
type Evidence struct {
	Authorization          Authorization `json:"authorization"`
	AuthorizationSignature []byte        `json:"authorization_signature"`
	Signature              []byte        `json:"signature"`
}

func valid(b Binding) bool {
	return b.OperationID != "" && b.TenantID != "" && b.ProvisionJobID != "" && b.BindJobID != "" && b.OrganizationID != "" && b.InstallationID != "" && b.LeaseID != "" && b.Generation > 0 && b.InstanceID != "" && b.ImageID != "" && b.DeviceID != "" && len(b.PublicKey) == ed25519.PublicKeySize && b.KeyID == KeyID(ed25519.PublicKey(b.PublicKey))
}
func message(domain string, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append([]byte(domain), raw...), nil
}
func AuthorizationBytes(a Authorization) ([]byte, error) {
	return message("desktops-bridge-adoption-authorization-v1\n", a)
}
func evidenceBytes(a Authorization, signature []byte) ([]byte, error) {
	return message("bridge-daemon-adoption-evidence-v1\n", struct {
		Authorization          Authorization `json:"authorization"`
		AuthorizationSignature []byte        `json:"authorization_signature"`
	}{a, signature})
}
func Verify(e Evidence, authority ed25519.PublicKey) bool {
	a := e.Authorization
	auth, err := AuthorizationBytes(a)
	if err != nil || a.Version != 1 || !valid(a.Binding) || (a.Decision != "adopted" && a.Decision != "aborted") || len(authority) != ed25519.PublicKeySize || len(e.AuthorizationSignature) != ed25519.SignatureSize || !ed25519.Verify(authority, auth, e.AuthorizationSignature) {
		return false
	}
	data, err := evidenceBytes(a, e.AuthorizationSignature)
	return err == nil && len(e.Signature) == ed25519.SignatureSize && ed25519.Verify(ed25519.PublicKey(a.Binding.PublicKey), data, e.Signature)
}

type Journal struct{ path string }

// Create provisions a new journal only. Never recreate a missing journal on
// recovery. The caller must create and protect the containing directory.
func Create(dir string) (*Journal, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "receipt-adoption.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = file.Close(); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		if _, err := tx.CreateBucket(operations); err != nil {
			return err
		}
		_, err := tx.CreateBucket(generations)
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
	return &Journal{path: path}, nil
}
func privateDir(dir string) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(sys.Uid) != os.Geteuid() || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return ErrPending
	}
	return nil
}

// Open refuses missing or unsafe storage; it never recreates a lost ledger.
func Open(dir string) (*Journal, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	j := &Journal{path: filepath.Join(dir, "receipt-adoption.db")}
	db, err := j.open()
	if err != nil {
		return nil, err
	}
	err = db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(operations) == nil || tx.Bucket(generations) == nil {
			return ErrPending
		}
		return nil
	})
	closeErr := db.Close()
	if err != nil {
		return nil, err
	}
	return j, closeErr
}
func (j *Journal) open() (*bolt.DB, error) {
	st, err := os.Lstat(j.path)
	if err != nil {
		return nil, ErrPending
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(sys.Uid) != os.Geteuid() || sys.Nlink != 1 || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
		return nil, ErrPending
	}
	db, err := bolt.Open(j.path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, ErrPending
	}
	after, err := os.Lstat(j.path)
	if err != nil || !os.SameFile(st, after) {
		_ = db.Close()
		return nil, ErrPending
	}
	return db, nil
}
func digest(v any) []byte            { raw, _ := json.Marshal(v); sum := sha256.Sum256(raw); return sum[:] }
func generationKey(b Binding) []byte { return digest([]string{b.TenantID, b.LeaseID}) }

// Decide verifies a fresh independently signed authorization and commits a
// signed, immutable decision before returning it. Repeating the identical
// authorization returns identical durable evidence. No receipt key is enabled.
func (j *Journal) Decide(a Authorization, authSig []byte, authority ed25519.PublicKey, signer crypto.Signer, now time.Time) (*Evidence, error) {
	if a.Version != 1 || !valid(a.Binding) || (a.Decision != "adopted" && a.Decision != "aborted") || len(authority) != ed25519.PublicKeySize || len(authSig) != ed25519.SignatureSize {
		return nil, ErrPending
	}
	auth, err := AuthorizationBytes(a)
	if err != nil || !ed25519.Verify(authority, auth, authSig) {
		return nil, ErrPending
	}
	if signer == nil {
		return nil, ErrPending
	}
	public, ok := signer.Public().(ed25519.PublicKey)
	if !ok || !bytes.Equal(public, a.Binding.PublicKey) {
		return nil, ErrPending
	}
	db, err := j.open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	var result Evidence
	err = db.Update(func(tx *bolt.Tx) error {
		ops, gens := tx.Bucket(operations), tx.Bucket(generations)
		if ops == nil || gens == nil {
			return ErrPending
		}
		gKey := generationKey(a.Binding)
		var latest struct {
			Generation  int64
			OperationID string
		}
		if v := gens.Get(gKey); v != nil {
			if err := json.Unmarshal(v, &latest); err != nil {
				return ErrPending
			}
		}
		if a.Binding.Generation < latest.Generation {
			return ErrStale
		}
		if a.Binding.Generation == latest.Generation && latest.OperationID != a.Binding.OperationID {
			return ErrConflict
		}
		opKey := []byte(a.Binding.OperationID)
		if old := ops.Get(opKey); old != nil {
			if err := json.Unmarshal(old, &result); err != nil || !Verify(result, authority) {
				return ErrPending
			}
			oldAuth, _ := AuthorizationBytes(result.Authorization)
			if !bytes.Equal(oldAuth, auth) || !bytes.Equal(result.AuthorizationSignature, authSig) {
				return ErrConflict
			}
			return nil
		}
		if a.ExpiresAt <= now.Unix() || a.ExpiresAt > now.Add(30*time.Second).Unix() {
			return ErrPending
		}
		result = Evidence{Authorization: a, AuthorizationSignature: append([]byte(nil), authSig...)}
		data, err := evidenceBytes(a, authSig)
		if err != nil {
			return ErrPending
		}
		result.Signature, err = signer.Sign(rand.Reader, data, crypto.Hash(0))
		if err != nil || !Verify(result, authority) {
			return ErrPending
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return ErrPending
		}
		if err = ops.Put(opKey, encoded); err != nil {
			return err
		}
		if a.Binding.Generation > latest.Generation {
			v, _ := json.Marshal(struct {
				Generation  int64
				OperationID string
			}{a.Binding.Generation, a.Binding.OperationID})
			if err = gens.Put(gKey, v); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w", err)
	}
	return &result, nil
}

// KeyID is a proposed deterministic public-key identifier; DEVICE-31 does not
// yet define one. It conveys no authorization by itself.
func KeyID(public ed25519.PublicKey) string {
	sum := sha256.Sum256(public)
	return "ed25519-sha256:" + hex.EncodeToString(sum[:])
}

// Lookup returns only an already committed exact decision. It never creates a
// record, signs, or considers absence evidence of an abort. The caller must
// authenticate access, protect the journal against rollback, and revalidate
// current Desktops authorization before using historical evidence.
func (j *Journal) Lookup(a Authorization, authSig []byte, authority ed25519.PublicKey) (*Evidence, error) {
	if a.Version != 1 || !valid(a.Binding) || len(authority) != ed25519.PublicKeySize || len(authSig) != ed25519.SignatureSize {
		return nil, ErrPending
	}
	auth, err := AuthorizationBytes(a)
	if err != nil || !ed25519.Verify(authority, auth, authSig) {
		return nil, ErrPending
	}
	db, err := j.open()
	if err != nil {
		return nil, ErrPending
	}
	defer func() { _ = db.Close() }()
	var result Evidence
	err = db.View(func(tx *bolt.Tx) error {
		ops, gens := tx.Bucket(operations), tx.Bucket(generations)
		if ops == nil || gens == nil {
			return ErrPending
		}
		var latest struct {
			Generation  int64
			OperationID string
		}
		generation := gens.Get(generationKey(a.Binding))
		if generation == nil || json.Unmarshal(generation, &latest) != nil {
			return ErrPending
		}
		if a.Binding.Generation < latest.Generation {
			return ErrStale
		}
		data := ops.Get([]byte(a.Binding.OperationID))
		if data == nil {
			return ErrPending
		}
		if json.Unmarshal(data, &result) != nil || !Verify(result, authority) {
			return ErrPending
		}
		previous, err := AuthorizationBytes(result.Authorization)
		if err != nil || !bytes.Equal(previous, auth) || !bytes.Equal(result.AuthorizationSignature, authSig) {
			return ErrConflict
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}
