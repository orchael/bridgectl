package bridge

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
)

const (
	maxRecordBytes = 1 << 20
	// Leave headroom for bbolt copy-on-write pages and freelist metadata.
	journalReserve = 32 << 20
)

var ErrStorageFull = errors.New("session storage unavailable: check permissions, free disk space or increase persistence.max_bytes and restart")
var chunkUsage = []byte("chunk_usage")

type StoreLimits struct {
	MaxBytes      int64
	RetentionDays int
	ChunkBytes    int
}

func (l *StoreLimits) defaults() error {
	if l.MaxBytes == 0 {
		l.MaxBytes = 512 << 20
	}
	if l.RetentionDays == 0 {
		l.RetentionDays = 30
	}
	if l.MaxBytes < 64<<20 || l.MaxBytes > 8<<30 || l.RetentionDays < 1 || l.RetentionDays > 3650 || l.ChunkBytes < 0 {
		return errors.New("invalid persistence limits: max_bytes must be 64 MiB to 8 GiB, retention_days 1 to 3650, chunk_storage_bytes nonnegative")
	}
	return nil
}

// CheckSessionStorage is read-only and does not take the running daemon's lock.
func CheckSessionStorage(path string, l StoreLimits) error {
	if err := l.defaults(); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0022 != 0 || info.Mode().Perm()&0700 != 0700 {
		return errors.New("session directory must be a real directory writable only by its owner")
	}
	fi, err := os.Lstat(path)
	if err == nil {
		if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 {
			return errors.New("session database must be a private regular file (chmod 600)")
		}
		if fi.Size() >= l.MaxBytes-journalReserve {
			return ErrStorageFull
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return checkFreeSpace(dir)
}

func privateFile(name string, flag int, mode os.FileMode) (*os.File, error) {
	f, err := os.OpenFile(name, flag, 0600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	pathInfo, pathErr := os.Lstat(name)
	if err != nil || pathErr != nil || !fi.Mode().IsRegular() || !os.SameFile(fi, pathInfo) || fi.Mode().Perm() != 0600 {
		_ = f.Close()
		return nil, errors.New("session database must be a private regular file (chmod 600)")
	}
	return f, nil
}

// Check on every mutation, including claims, before any provider side effect.
// A failed commit may have an uncertain outcome. Require a clean reopen.
func (s *BoltSessionStore) Ready() error {
	if s.failed.Load() {
		return ErrStorageFull
	}
	fi, err := os.Lstat(s.path)
	if err != nil || !os.SameFile(fi, s.file) || fi.Size() >= s.limits.MaxBytes-journalReserve || fi.Mode().Perm() != 0600 {
		return ErrStorageFull
	}
	return checkFreeSpace(filepath.Dir(s.path))
}

func (s *BoltSessionStore) update(fn func(*bolt.Tx) error) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.failed.Load() {
		return ErrStorageFull
	}
	var callbackErr error
	err := s.db.Update(func(tx *bolt.Tx) error {
		if err := s.Ready(); err != nil {
			return err
		}
		now := time.Now()
		if !now.Before(s.nextSweep) {
			if err := s.prune(tx, now.AddDate(0, 0, -s.limits.RetentionDays)); err != nil {
				return err
			}
			tx.OnCommit(func() { s.nextSweep = now.Add(time.Hour) })
		}
		callbackErr = fn(tx)
		return callbackErr
	})
	if err != nil && (callbackErr == nil || errors.Is(err, ErrStorageFull)) {
		s.failed.Store(true)
	}
	return err
}

func accountChunk(tx *bolt.Tx, id string, seq uint64, size, limit int) error {
	usage, err := tx.CreateBucketIfNotExists(chunkUsage)
	if err != nil {
		return err
	}
	chunks := tx.Bucket(chunksBucket)
	key := []byte(id)
	var total uint64
	if raw := usage.Get(key); raw != nil {
		if len(raw) != 8 {
			return ErrStorageFull
		}
		total = binary.BigEndian.Uint64(raw)
	} else {
		prefix := []byte(id + "/")
		c := chunks.Cursor()
		for k, v := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, v = c.Next() {
			total += uint64(len(v))
		}
	}
	total -= uint64(len(chunks.Get(chunkKey(id, seq))))
	total += uint64(size)
	if total > uint64(limit) {
		return ErrStorageFull
	}
	return usage.Put(key, binary.BigEndian.AppendUint64(nil, total))
}

// Unknown or malformed receipts pin the whole session, including its evidence
// and idempotency indexes. Only definitive terminal outcomes may expire.
func pinned(tx *bolt.Tx, prefix []byte) bool {
	for _, name := range [][]byte{agentPromptsBucket, agentAnswersBucket, agentDecisionsBucket} {
		c := tx.Bucket(name).Cursor()
		for k, v := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, v = c.Next() {
			var receipt struct{ Status string }
			if json.Unmarshal(v, &receipt) != nil {
				return true
			}
			if bytes.Equal(name, agentPromptsBucket) {
				if agentPromptRank(receipt.Status) != 4 {
					return true
				}
			} else if receipt.Status != "provider_acknowledged" && receipt.Status != "rejected" {
				return true
			}
		}
	}
	return false
}

func (s *BoltSessionStore) prune(tx *bolt.Tx, before time.Time) error {
	sessions := tx.Bucket(sessionsBucket)
	var expired [][]byte
	if err := sessions.ForEach(func(k, v []byte) error {
		var info SessionInfo
		if json.Unmarshal(v, &info) != nil || info.SessionID != string(k) {
			return fmt.Errorf("invalid stored session metadata")
		}
		terminal := info.State == SessionStateStopped || info.State == SessionStateFailed
		if terminal && info.ProcessID == 0 && !info.StoppedAt.IsZero() && info.StoppedAt.Before(before) &&
			!bytes.ContainsRune(k, '/') && !pinned(tx, []byte(info.SessionID+"/")) {
			expired = append(expired, bytes.Clone(k))
		}
		return nil
	}); err != nil {
		return err
	}
	for _, id := range expired {
		prefix := append(bytes.Clone(id), '/')
		for _, name := range [][]byte{chunksBucket, agentEventsBucket, agentEventIDsBucket, agentPromptsBucket, agentPromptKeysBucket, agentDecisionsBucket, agentAnswersBucket} {
			c := tx.Bucket(name).Cursor()
			for k, _ := c.Seek(prefix); bytes.HasPrefix(k, prefix); k, _ = c.Seek(prefix) {
				if err := c.Delete(); err != nil {
					return err
				}
			}
		}
		for _, name := range [][]byte{agentEventMetaBucket, chunkUsage, sessionsBucket} {
			if b := tx.Bucket(name); b != nil {
				if err := b.Delete(id); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
