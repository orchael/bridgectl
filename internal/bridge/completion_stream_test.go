package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

type syntheticCommitPeer struct {
	binding                CompletionBinding
	revoked, rejectReceipt bool
}

func (p *syntheticCommitPeer) Current(_ context.Context, b CompletionBinding, gen uint64) bool {
	return !p.revoked && b == p.binding && gen > 0
}
func (p *syntheticCommitPeer) Receipt(ctx context.Context, b CompletionBinding, gen uint64, _ CompletionReference, _ CompletionPhase) bool {
	return p.Current(ctx, b, gen) && !p.rejectReceipt
}

func openCommitDB(t *testing.T, path string) *BoltSessionStore {
	t.Helper()
	s, err := NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func commitFixture(t *testing.T) (*BoltSessionStore, *syntheticCommitPeer, AgentEvent) {
	t.Helper()
	b := CompletionBinding{Organization: uuid.NewString(), Installation: uuid.NewString(), Actor: uuid.NewString(), Subject: uuid.NewString(), Epoch: uuid.NewString(), Session: "session1", Turn: "turn1", Task: "task1", Prompt: uuid.NewString(), Run: "run1", ExpiresUnix: time.Now().Unix() + 900}
	s := openCommitDB(t, filepath.Join(t.TempDir(), "journal.db"))
	if err := s.Save(SessionInfo{SessionID: b.Session, Provider: "codex"}); err != nil {
		t.Fatal(err)
	}
	p, ok, err := s.ClaimAgentPrompt(AgentPrompt{SessionID: b.Session, PromptID: b.Prompt, TaskID: b.Task, Content: "fixture", IdempotencyKey: "one"})
	if err != nil || !ok {
		t.Fatal("claim", err)
	}
	p.Status, p.TurnID = "delivered", b.Turn
	if err := s.UpdateAgentPrompt(p); err != nil {
		t.Fatal(err)
	}
	e := AgentEvent{EventID: uuid.NewString(), SessionID: b.Session, TurnID: b.Turn, TaskID: b.Task, PromptID: b.Prompt, Provider: "codex", Source: "provider", Verification: "native_provider", Type: "turn.completed", Payload: map[string]string{"status": "completed", "result": "PRIVATE"}}
	return s, &syntheticCommitPeer{binding: b}, e
}

func attachCommit(t *testing.T, s *BoltSessionStore, p *syntheticCommitPeer, gen uint64) *CompletionStream {
	t.Helper()
	stream, err := s.OpenCompletionStream(t.Context(), p.binding, gen, p)
	if err != nil {
		t.Fatal(err)
	}
	return stream
}

func appendCommit(t *testing.T, s *BoltSessionStore, e AgentEvent) AgentEvent {
	t.Helper()
	result, err := s.AppendAgentEvent(e)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestCompletionStreamReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, p, e := commitFixture(t)
	path := s.db.Path()
	attachCommit(t, s, p, 1)
	first := appendCommit(t, s, e)
	if appendCommit(t, s, e).Sequence != first.Sequence {
		t.Fatal("duplicate sequence")
	}
	// No reader has observed the notification. Reopen from the Bolt commit.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openCommitDB(t, path)
	stream := attachCommit(t, s, p, 2)
	ref, err := stream.Wait(ctx)
	if err != nil || ref != (CompletionReference{e.SessionID, e.EventID, first.Sequence}) {
		t.Fatal("lost commit", err)
	}
	wire, err := json.Marshal(ref)
	if err != nil || string(wire) != `{"sessionId":"session1","eventId":"`+e.EventID+`","sequence":"1"}` {
		t.Fatal("reference leaked additional fields")
	}
	// Lost ACK. A newer connection can recover, the old generation cannot ACK.
	next := attachCommit(t, s, p, 3)
	if err := stream.Acknowledge(ctx, ref, CompletionHandoff); !errors.Is(err, ErrCompletionDenied) {
		t.Fatal("stale ACK", err)
	}
	if _, err := s.OpenCompletionStream(ctx, p.binding, 2, p); err == nil {
		t.Fatal("stale reconnect")
	}
	if replay, err := next.Wait(ctx); err != nil || replay != ref {
		t.Fatal("changed replay", err)
	}
	for _, bad := range []CompletionReference{{"other", ref.Event, 1}, {ref.Session, uuid.NewString(), 1}, {ref.Session, ref.Event, 2}} {
		if next.Acknowledge(ctx, bad, CompletionHandoff) == nil {
			t.Fatal("unbound ACK")
		}
	}
	if next.Acknowledge(ctx, ref, CompletionAccepted) == nil {
		t.Fatal("out-of-order acceptance")
	}
	p.rejectReceipt = true
	if next.Acknowledge(ctx, ref, CompletionHandoff) == nil {
		t.Fatal("unverified receipt")
	}
	p.rejectReceipt = false
	for range 2 {
		if err := next.Acknowledge(ctx, ref, CompletionHandoff); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openCommitDB(t, path)
	next = attachCommit(t, s, p, 4)
	if _, err := next.Wait(ctx); !errors.Is(err, ErrCompletionHandedOff) {
		t.Fatal("replayed after handoff", err)
	}
	page, err := next.Proof(ctx, ref, 0)
	if err != nil || len(page.Events) != 1 || page.Events[0].EventID != e.EventID || page.Events[0].Payload["status"] != "completed" || page.Events[0].Payload["result"] != "" {
		t.Fatal("unsafe proof", err)
	}
	for range 2 {
		if err := next.Acknowledge(ctx, ref, CompletionAccepted); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := next.Proof(ctx, ref, 0); err == nil {
		t.Fatal("proof still visible")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	next = attachCommit(t, openCommitDB(t, path), p, 5)
	if _, err := next.Wait(ctx); !errors.Is(err, ErrCompletionHandedOff) {
		t.Fatal("acceptance lost", err)
	}
}

func TestCompletionStreamCommitBoundary(t *testing.T) {
	s, p, e := commitFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := s.OpenCompletionStream(ctx, p.binding, 1, nil); err == nil {
		t.Fatal("missing authority")
	}
	if err := s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(commitBucket) != nil {
			t.Fatal("default enabled")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stream := attachCommit(t, s, p, 1)
	signal := s.commits.watch()
	// Force failure after recording the reference but before commit.
	rollback := errors.New("rollback")
	if err := s.db.Update(func(tx *bolt.Tx) error {
		e.Sequence = 1
		e.Timestamp = time.Now()
		if err := s.recordCompletion(tx, e); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	select {
	case <-signal:
		t.Fatal("pre-commit signal")
	default:
	}
	got := make(chan CompletionReference, 1)
	go func() { r, _ := stream.Wait(ctx); got <- r }()
	appendCommit(t, s, e)
	select {
	case r := <-got:
		if r.Event != e.EventID {
			t.Fatal("no matching commit")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestCompletionStreamIsolation(t *testing.T) {
	s, p, e := commitFixture(t)
	ctx := t.Context()
	stream := attachCommit(t, s, p, 1)
	appendCommit(t, s, e)
	for name, mutate := range map[string]func(*CompletionBinding){
		"actor":        func(b *CompletionBinding) { b.Actor = uuid.NewString() },
		"tenant":       func(b *CompletionBinding) { b.Organization = uuid.NewString() },
		"installation": func(b *CompletionBinding) { b.Installation = uuid.NewString() },
		"sibling":      func(b *CompletionBinding) { b.Subject = uuid.NewString() },
		"epoch":        func(b *CompletionBinding) { b.Epoch = uuid.NewString() },
		"turn":         func(b *CompletionBinding) { b.Turn = "other" },
		"session":      func(b *CompletionBinding) { b.Session = "other" },
		"task":         func(b *CompletionBinding) { b.Task = "other" },
		"prompt":       func(b *CompletionBinding) { b.Prompt = uuid.NewString() },
		"run":          func(b *CompletionBinding) { b.Run = "other" },
		"cursor":       func(b *CompletionBinding) { b.After++ },
		"expiry":       func(b *CompletionBinding) { b.ExpiresUnix++ },
	} {
		other := *p
		mutate(&other.binding)
		if _, err := s.OpenCompletionStream(ctx, other.binding, 2, &other); err == nil {
			t.Fatal("rebound", name)
		}
	}
	ref, err := stream.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.revoked = true
	if _, err := stream.Wait(ctx); err == nil {
		t.Fatal("revoked delivery")
	}
	if _, err := stream.Proof(ctx, ref, 0); err == nil {
		t.Fatal("revoked read")
	}
	if stream.Acknowledge(ctx, ref, CompletionHandoff) == nil {
		t.Fatal("revoked ACK")
	}
	if err := stream.Revoke(); err != nil {
		t.Fatal(err)
	}
	p.revoked = false
	path := s.db.Path()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openCommitDB(t, path)
	if _, err := s.OpenCompletionStream(ctx, p.binding, 3, p); err == nil {
		t.Fatal("revocation lost")
	}
}

func TestCompletionStreamInvalidEvidence(t *testing.T) {
	for name, mutate := range map[string]func(*AgentEvent){
		"observed":       func(e *AgentEvent) { e.Source = "observation"; e.Verification = "observed_transition" },
		"failed":         func(e *AgentEvent) { e.Type = "turn.failed" },
		"interrupted":    func(e *AgentEvent) { e.Type = "turn.interrupted" },
		"wrong task":     func(e *AgentEvent) { e.TaskID = "other" },
		"wrong prompt":   func(e *AgentEvent) { e.PromptID = uuid.NewString() },
		"wrong provider": func(e *AgentEvent) { e.Provider = "claude" },
		"missing status": func(e *AgentEvent) { e.Payload = nil },
		"upstream gap": func(e *AgentEvent) {
			e.Type = "agent.error"
			e.Payload = map[string]string{"code": "upstream_event_gap"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, p, e := commitFixture(t)
			stream := attachCommit(t, s, p, 1)
			mutate(&e)
			appendCommit(t, s, e)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if _, err := stream.Wait(ctx); !errors.Is(err, ErrCompletionGap) {
				t.Fatal("expected gap", err)
			}
		})
	}
}

func TestCompletionStreamRetention(t *testing.T) {
	s, p, e := commitFixture(t)
	ctx := t.Context()
	stream := attachCommit(t, s, p, 1)
	appendCommit(t, s, e)
	ref, err := stream.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Acknowledge(ctx, ref, CompletionHandoff); err != nil {
		t.Fatal(err)
	}
	// New unrelated entries advance the result high-water mark after handoff.
	noise := AgentEvent{SessionID: e.SessionID, TurnID: "other", Provider: "codex", Source: "provider", Type: "assistant.message", Payload: map[string]string{"text": "PRIVATE"}}
	for range agentEventRetention {
		appendCommit(t, s, noise)
	}
	normal, err := s.LoadAgentEvents(e.SessionID, 0, 1)
	if err != nil || !normal.Gap || normal.OldestSequence != 2 {
		t.Fatal("ordinary retention changed", err)
	}
	var cursor uint64
	for cursor < normal.LastSequence {
		page, err := stream.Proof(ctx, ref, cursor)
		if err != nil || page.LastSequence != normal.LastSequence || len(page.Events) == 0 || len(page.Events) > 16 {
			t.Fatal("missing pinned evidence", err)
		}
		raw, _ := json.Marshal(page)
		if strings.Contains(string(raw), "PRIVATE") {
			t.Fatal("text in proof")
		}
		for _, entry := range page.Events {
			cursor++
			if entry.Sequence != cursor {
				t.Fatal("discontinuous proof")
			}
		}
	}
	for i := cursor; i <= maxCommitProof; i++ {
		appendCommit(t, s, noise)
	}
	if _, err := stream.Proof(ctx, ref, 0); !errors.Is(err, ErrCompletionGap) {
		t.Fatal("overflow hidden", err)
	}
	appendCommit(t, s, noise)
}
