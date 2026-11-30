//go:build linux

package scopedseal

import (
	"context"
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
	"golang.org/x/sys/unix"
)

var recordBucket = []byte("scoped-seal-records-v1")

// FileStore is a local crash-durable adapter. It does not detect restoration
// of an older, valid database snapshot and must not be used to issue receipts
// without an independently anchored anti-rollback mechanism. The directory
// must be private to the daemon identity and remain on a local filesystem.
// No production runtime currently registers this adapter.
type FileStore struct{ dir, path string }

// CreateFileStore explicitly provisions a new, empty ledger. It must never be
// called as a recovery fallback when a previously provisioned ledger is absent.
func CreateFileStore(dir string) (*FileStore, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "scoped-seal.db")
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
	err = db.Update(func(tx *bolt.Tx) error { _, e := tx.CreateBucket(recordBucket); return e })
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
	return &FileStore{dir: dir, path: path}, nil
}

// OpenFileStore never intentionally creates or replaces a lost ledger.
func OpenFileStore(dir string) (*FileStore, error) {
	if err := privateDir(dir); err != nil {
		return nil, err
	}
	s := &FileStore{dir: dir, path: filepath.Join(dir, "scoped-seal.db")}
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	err = db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(recordBucket) == nil {
			return errors.New("missing scoped seal bucket")
		}
		return nil
	})
	closeErr := db.Close()
	if err != nil {
		return nil, err
	}
	return s, closeErr
}
func privateDir(dir string) error {
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return errors.New("ledger directory must be private")
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok || int(sys.Uid) != os.Geteuid() {
		return errors.New("ledger directory owner mismatch")
	}
	return nil
}
func (s *FileStore) open() (*bolt.DB, error) {
	before, err := os.Lstat(s.path)
	if err != nil {
		return nil, err
	}
	stat, ok := before.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 || !before.Mode().IsRegular() || before.Mode().Perm()&0077 != 0 {
		return nil, errors.New("unsafe ledger file")
	}
	db, err := bolt.Open(s.path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	after, err := os.Lstat(s.path)
	if err != nil || !os.SameFile(before, after) {
		_ = db.Close()
		return nil, errors.New("ledger replaced while opening")
	}
	return db, nil
}
func bindingKey(b Binding) []byte {
	raw, _ := json.Marshal([]any{b.OrganizationID, b.InstallationID, b.LeaseID, b.Generation})
	sum := sha256.Sum256(raw)
	return sum[:]
}

// WithLock holds a kernel advisory lock across durable update and process
// launch. Lock files are never unlinked; all cooperating daemons must share
// this directory and use this adapter.
func (s *FileStore) WithLock(ctx context.Context, b Binding, fn func() error) error {
	if !b.valid() {
		return ErrBinding
	}
	name := "lock-" + hex.EncodeToString(bindingKey(b))
	fd, err := unix.Open(filepath.Join(s.dir, name), unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if err != unix.EWOULDBLOCK && err != unix.EAGAIN {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	defer func() { _ = unix.Flock(fd, unix.LOCK_UN) }()
	return fn()
}
func (s *FileStore) Update(ctx context.Context, b Binding, fn func(*Record) (*Record, error)) (*Record, error) {
	if !b.valid() {
		return nil, ErrBinding
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	db, err := s.open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	var result *Record
	err = db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(recordBucket)
		if bucket == nil {
			return errors.New("missing scoped seal bucket")
		}
		var old *Record
		if data := bucket.Get(bindingKey(b)); data != nil {
			var r Record
			if err := json.Unmarshal(data, &r); err != nil {
				return fmt.Errorf("invalid ledger record: %w", err)
			}
			old = &r
		}
		next, err := fn(old)
		if err != nil {
			return err
		}
		if next == nil {
			return errors.New("ledger record deletion is forbidden")
		}
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if err = bucket.Put(bindingKey(b), data); err != nil {
			return err
		}
		copy := *next
		result = &copy
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
