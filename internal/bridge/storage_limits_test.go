package bridge

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestJournalRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	s, err := NewBoltSessionStore(path)
	require.NoError(t, err)
	old := time.Now().AddDate(0, 0, -31)
	for _, id := range []string{"expired", "running", "pending", "answer", "decision", "recent", "resolved"} {
		info := SessionInfo{SessionID: id, StoppedAt: old, State: SessionStateStopped}
		if id == "running" {
			info.State = SessionStateRunning
		}
		if id == "recent" {
			info.StoppedAt = time.Now()
		}
		require.NoError(t, s.Save(info))
		for seq := uint64(1); seq <= 4; seq++ {
			require.NoError(t, s.SaveChunk(id, OutputChunk{Seq: seq, Payload: []byte("private")}))
		}
	}
	for _, id := range []string{"pending", "resolved"} {
		prompt, claimed, err := s.ClaimAgentPrompt(AgentPrompt{SessionID: id, PromptID: "p", TaskID: "task", IdempotencyKey: "key", Content: "secret prompt"})
		require.NoError(t, err)
		require.True(t, claimed)
		prompt.Status = "delivery_unknown"
		require.NoError(t, s.UpdateAgentPrompt(prompt))
	}
	require.NoError(t, s.CompleteAgentPrompt("resolved", "p", "completed", "turn"))
	require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(agentAnswersBucket).Put([]byte("answer/q"), []byte(`{"status":"delivered"}`)); err != nil {
			return err
		}
		return tx.Bucket(agentDecisionsBucket).Put([]byte("decision/d"), []byte(`{"status":"accepted"}`))
	}))
	require.NoError(t, s.Close())
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "secret prompt")
	s, err = NewBoltSessionStore(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	infos, err := s.LoadAll()
	require.NoError(t, err)
	require.Len(t, infos, 5)
	for _, id := range []string{"running", "pending", "answer", "decision", "recent", "expired", "resolved"} {
		chunks, err := s.LoadChunks(id)
		require.NoError(t, err)
		if id == "expired" || id == "resolved" {
			require.Empty(t, chunks)
		} else {
			require.Len(t, chunks, 4)
		}
	}
	got, err := s.GetAgentPrompt("pending", "p")
	require.NoError(t, err)
	require.Equal(t, "delivery_unknown", got.Status)
	require.NoError(t, s.db.View(func(tx *bolt.Tx) error {
		require.Nil(t, tx.Bucket(agentPromptKeysBucket).Get([]byte("resolved/key")))
		require.NotNil(t, tx.Bucket(agentPromptKeysBucket).Get([]byte("pending/key")))
		return nil
	}))
}

func TestJournalBudgetFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	s, err := OpenSessionStore(path, StoreLimits{ChunkBytes: 512})
	require.NoError(t, err)
	require.NoError(t, s.SaveChunk("live", OutputChunk{Seq: 1, Payload: []byte("one")}))
	require.ErrorIs(t, s.SaveChunk("live", OutputChunk{Seq: 2, Payload: bytes.Repeat([]byte("x"), 512)}), ErrStorageFull)
	_, claimed, err := s.ClaimAgentPrompt(AgentPrompt{SessionID: "live", PromptID: "p", TaskID: "task", IdempotencyKey: "k", Content: "test"})
	require.ErrorIs(t, err, ErrStorageFull)
	require.False(t, claimed)
	require.NoError(t, s.Close())
	s, err = NewBoltSessionStore(path)
	require.NoError(t, err)
	chunks, err := s.LoadChunks("live")
	require.NoError(t, err)
	require.Len(t, chunks, 1)
	require.NoError(t, s.Close())
	require.NoError(t, os.Truncate(path, 64<<20))
	_, err = OpenSessionStore(path, StoreLimits{MaxBytes: 64 << 20})
	require.ErrorIs(t, err, ErrStorageFull)
	fi, err := os.Stat(path)
	require.NoError(t, err)
	require.EqualValues(t, 64<<20, fi.Size())
}

func TestJournalPrivateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "journal")
	s, err := NewBoltSessionStore(path)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	require.NoError(t, os.Chmod(path, 0644))
	require.ErrorIs(t, s.Save(SessionInfo{SessionID: "x"}), ErrStorageFull)
	require.NoError(t, s.Close())
	_, err = NewBoltSessionStore(path)
	require.Error(t, err)
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(path, link))
	_, err = NewBoltSessionStore(link)
	require.Error(t, err)
	require.False(t, errors.Is(err, os.ErrNotExist))
}
