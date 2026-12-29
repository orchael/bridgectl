package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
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
		if _, err := s.recordCompletion(tx, e, [32]byte{}); err != nil {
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
	replayed := appendCommit(t, s, e)
	if replayed.Sequence != ref.Sequence {
		t.Fatal("pinned identity forgotten")
	}
	result, err := stream.Result(ctx, ref)
	if err != nil || result.Status != "completed" || result.Gap || result.TaskID != e.TaskID || result.PromptID != e.PromptID || result.TurnID != e.TurnID || result.Text != "" || result.LastSequence != normal.LastSequence {
		t.Fatal("lost result after rollover", err)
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

func TestCompletionStreamStartAndExpiry(t *testing.T) {
	ctx := t.Context()
	s, p, e := commitFixture(t)
	for _, seconds := range []int64{-1, 7200} {
		other := *p
		other.binding.ExpiresUnix = time.Now().Unix() + seconds
		if _, err := s.OpenCompletionStream(ctx, other.binding, 1, &other); err == nil {
			t.Fatal("unbounded scope")
		}
	}
	started := e
	started.EventID = uuid.NewString()
	started.Type = "turn.started"
	started.Payload = nil
	appendCommit(t, s, started)
	p.binding.After = 2
	if _, err := s.OpenCompletionStream(ctx, p.binding, 1, p); !errors.Is(err, ErrCompletionGap) {
		t.Fatal("cursor ahead of journal", err)
	}
	p.binding.After = 0
	stream := attachCommit(t, s, p, 1)
	appendCommit(t, s, e)
	ref, err := stream.Wait(ctx)
	if err != nil || ref.Sequence != 2 {
		t.Fatal("wrong history boundary", err)
	}
	proof, err := stream.Proof(ctx, ref, 0)
	if err != nil || len(proof.Events) != 2 || proof.Events[0].Type != "turn.started" {
		t.Fatal("missing history", err)
	}
	// Model an expired persisted grant without sleeping or changing a host clock.
	if err := s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(commitBucket)
		r, err := readCommit(bucket)
		if err != nil {
			return err
		}
		r.Binding.ExpiresUnix = time.Now().Unix() - 1
		return saveCommit(bucket, r)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Result(ctx, ref); err == nil {
		t.Fatal("expired proof")
	}
	if replay := appendCommit(t, s, e); replay.Sequence != ref.Sequence || replay.EventID != ref.Event {
		t.Fatal("expiry changed ordinary replay")
	}
	if err := s.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(commitBucket) != nil {
			return errors.New("expired pin retained")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCompletionStreamConflict(t *testing.T) {
	s, p, e := commitFixture(t)
	stream := attachCommit(t, s, p, 1)
	appendCommit(t, s, e)
	e.EventID = uuid.NewString()
	appendCommit(t, s, e)
	if _, err := stream.Wait(t.Context()); !errors.Is(err, ErrCompletionGap) {
		t.Fatal("second terminal accepted", err)
	}
}

func TestCompletionConflictSurvivesReopen(t *testing.T) {
	for _, kind := range []string{"turn.failed", "turn.interrupted"} {
		for _, task := range []string{"task1", "", "different"} {
			t.Run(kind+"/task="+task, func(t *testing.T) {
				s, p, e := commitFixture(t)
				path := s.db.Path()
				stream := attachCommit(t, s, p, 1)
				appendCommit(t, s, e)
				ref, err := stream.Wait(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				e.Type = kind
				e.TaskID = task
				e.EventID = uuid.NewString()
				e.Payload = nil
				if _, err := s.AppendAgentEvent(e); !errors.Is(err, ErrPromptConflict) {
					t.Fatal("ledger conflict not reported", err)
				}
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				s = openCommitDB(t, path)
				stream = attachCommit(t, s, p, 2)
				if _, err := stream.Wait(t.Context()); !errors.Is(err, ErrCompletionGap) {
					t.Fatal("replayed conflicting completion", err)
				}
				if _, err := stream.Proof(t.Context(), ref, 0); !errors.Is(err, ErrCompletionGap) {
					t.Fatal("exposed conflicting proof", err)
				}
				if err := stream.Acknowledge(t.Context(), ref, CompletionHandoff); !errors.Is(err, ErrCompletionGap) {
					t.Fatal("acknowledged conflict", err)
				}
				page, err := s.LoadAgentEvents(e.SessionID, 0, 2)
				if err != nil || len(page.Events) != 2 || page.Events[1].Type != kind {
					t.Fatal("lost conflict evidence", err)
				}
				prompt, err := s.GetAgentPrompt(e.SessionID, e.PromptID)
				if err != nil || prompt.Status != "completed" {
					t.Fatal("prompt overwritten", err)
				}
			})
		}
	}
}

func TestCompletionAcceptedRetryAfterEviction(t *testing.T) {
	s, p, e := commitFixture(t)
	stream := attachCommit(t, s, p, 1)
	first := appendCommit(t, s, e)
	ref, err := stream.Wait(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []CompletionPhase{CompletionHandoff, CompletionAccepted} {
		if err := stream.Acknowledge(t.Context(), ref, phase); err != nil {
			t.Fatal(err)
		}
	}
	for range agentEventRetention {
		appendCommit(t, s, AgentEvent{SessionID: e.SessionID, Provider: "codex", Source: "provider", Type: "assistant.message"})
	}
	path := s.db.Path()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openCommitDB(t, path)
	if retry := appendCommit(t, s, e); retry.Sequence != first.Sequence || !retry.Timestamp.Equal(first.Timestamp) {
		t.Fatal("accepted identity lost")
	}
	if _, err := attachCommit(t, s, p, 2).Wait(t.Context()); !errors.Is(err, ErrCompletionHandedOff) {
		t.Fatal("accepted reference replayed", err)
	}
}

type commitBarrier struct {
	*syntheticCommitPeer
	entered, release chan struct{}
	calls            int
}

func (p *commitBarrier) Current(ctx context.Context, b CompletionBinding, g uint64) bool {
	p.calls++
	// Two checks during Open. Stop Wait after it has read the reference.
	if p.calls == 4 {
		close(p.entered)
		select {
		case <-p.release:
		case <-ctx.Done():
			return false
		}
	}
	return p.syntheticCommitPeer.Current(ctx, b, g)
}

func TestCompletionWaitFences(t *testing.T) {
	for _, action := range []string{"reconnect", "revoke", "close", "unsignaled revoke"} {
		t.Run(action, func(t *testing.T) {
			s, p, e := commitFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			peer := &commitBarrier{syntheticCommitPeer: p, entered: make(chan struct{}), release: make(chan struct{})}
			stream, err := s.OpenCompletionStream(ctx, p.binding, 1, peer)
			if err != nil {
				t.Fatal(err)
			}
			appendCommit(t, s, e)
			result := make(chan error, 1)
			go func() { _, err := stream.Wait(ctx); result <- err }()
			select {
			case <-peer.entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			switch action {
			case "unsignaled revoke":
				// Model the interval after publication but before OnCommit.
				err = s.db.Update(func(tx *bolt.Tx) error {
					bucket := tx.Bucket(commitBucket)
					r, err := readCommit(bucket)
					if err != nil {
						return err
					}
					r.Revoked = true
					return saveCommit(bucket, r)
				})
				defer s.commits.notify()
			case "reconnect":
				attachCommit(t, s, p, 2)
			case "revoke":
				err = stream.Revoke()
			case "close":
				err = s.Close()
			}
			close(peer.release)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				if err == nil || ctx.Err() != nil {
					t.Fatal("stale delivery or missing wake", err)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

// A separate test process dies after Bolt publishes the write but before
// OnCommit can signal a reader. No clean Close or application flush runs.
func TestCompletionCrashBeforeNotify(t *testing.T) {
	const child = "MAR388_CRASH_FIXTURE"
	if os.Getenv(child) == "1" {
		var e AgentEvent
		if err := json.NewDecoder(os.Stdin).Decode(&e); err != nil {
			t.Fatal(err)
		}
		s := openCommitDB(t, "journal.db")
		s.commits.mu.Lock()
		go func() { _, _ = s.AppendAgentEvent(e); os.Exit(42) }()
		// Only the fixture inspects commit visibility while notification is held.
		for {
			page, err := s.LoadAgentEvents(e.SessionID, 0, 1)
			if err != nil {
				os.Exit(43)
			}
			if len(page.Events) == 1 && page.Events[0].EventID == e.EventID {
				os.Exit(41)
			}
			time.Sleep(time.Millisecond)
		}
	}
	s, p, e := commitFixture(t)
	attachCommit(t, s, p, 1)
	path := s.db.Path()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCompletionCrashBeforeNotify$")
	cmd.Dir = filepath.Dir(path)
	cmd.Env = append(os.Environ(), child+"=1")
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = strings.NewReader(string(data))
	out, err := cmd.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 41 {
		t.Fatalf("crash fixture: %v %s", err, out)
	}
	s = openCommitDB(t, path)
	stream := attachCommit(t, s, p, 2)
	ref, err := stream.Wait(ctx)
	if err != nil || ref != (CompletionReference{e.SessionID, e.EventID, 1}) {
		t.Fatal("lost reference after crash", err)
	}
	page, err := stream.Proof(ctx, ref, 0)
	if err != nil || len(page.Events) != 1 || page.Events[0].EventID != e.EventID {
		t.Fatal("lost proof after crash", err)
	}
}

func TestCompletionPromptRejection(t *testing.T) {
	for _, timing := range []string{"before", "after"} {
		t.Run(timing, func(t *testing.T) {
			s, p, e := commitFixture(t)
			path := s.db.Path()
			stream := attachCommit(t, s, p, 1)
			rejection := AgentEvent{SessionID: e.SessionID, Provider: "codex", Source: "provider", Type: "prompt.failed", PromptID: uuid.NewString()}
			appendCommit(t, s, rejection) // unrelated prompt
			var ref CompletionReference
			if timing == "after" {
				first := appendCommit(t, s, e)
				ref = CompletionReference{e.SessionID, e.EventID, first.Sequence}
				if got, err := stream.Wait(t.Context()); err != nil || got != ref {
					t.Fatal("sibling affected reference", err)
				}
			}
			rejection.PromptID = e.PromptID
			_, err := s.AppendAgentEvent(rejection)
			if timing == "before" && err != nil || timing == "after" && !errors.Is(err, ErrPromptConflict) {
				t.Fatal("rejection", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openCommitDB(t, path)
			stream = attachCommit(t, s, p, 2)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if _, err := stream.Wait(ctx); !errors.Is(err, ErrCompletionGap) {
				t.Fatal("missing rejection gap", err)
			}
			if timing == "after" {
				if _, err := stream.Proof(ctx, ref, 0); !errors.Is(err, ErrCompletionGap) {
					t.Fatal("rejected proof", err)
				}
				if err := stream.Acknowledge(ctx, ref, CompletionHandoff); !errors.Is(err, ErrCompletionGap) {
					t.Fatal("rejected ACK", err)
				}
			}
		})
	}
}

func TestCompletionConflictingReplay(t *testing.T) {
	for _, kind := range []string{"ordinary", "earlier UUID", "evicted earlier UUID", "evicted", "changed payload"} {
		t.Run(kind, func(t *testing.T) {
			s, p, e := commitFixture(t)
			path := s.db.Path()
			stream := attachCommit(t, s, p, 1)
			var earlier AgentEvent
			if strings.HasSuffix(kind, "earlier UUID") {
				earlier = e
				earlier.Type = "turn.started"
				earlier.EventID = uuid.NewString()
				earlier.Payload = nil
				earlier = appendCommit(t, s, earlier)
			}
			first := appendCommit(t, s, e)
			if strings.HasSuffix(kind, "earlier UUID") {
				e.EventID = earlier.EventID
			}
			ref := CompletionReference{first.SessionID, first.EventID, first.Sequence}
			if strings.HasPrefix(kind, "evicted") || kind == "changed payload" {
				for range agentEventRetention {
					appendCommit(t, s, AgentEvent{SessionID: e.SessionID, Provider: "codex", Source: "provider", Type: "assistant.message"})
				}
			}
			switch kind {
			case "evicted earlier UUID":
				if err := s.Close(); err != nil {
					t.Fatal(err)
				}
				s = openCommitDB(t, path)
				stream = attachCommit(t, s, p, 2)
				if replay := appendCommit(t, s, earlier); replay.Sequence != earlier.Sequence || !replay.Timestamp.Equal(earlier.Timestamp) {
					t.Fatal("earlier replay changed")
				}
				e.TurnID, e.PromptID, e.TaskID = "", "", ""
				e.Type = "assistant.message"
				e.Payload = nil
			case "changed payload":
				e.Payload = map[string]string{"status": "completed", "result": "changed"}
			default:
				e.Type = "turn.failed"
				e.Payload = nil
			}
			if _, err := s.AppendAgentEvent(e); !errors.Is(err, ErrAgentEventConflict) {
				t.Fatal("conflict", err)
			}
			if _, err := stream.Result(t.Context(), ref); !errors.Is(err, ErrCompletionGap) {
				t.Fatal("conflict still readable before restart", err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			s = openCommitDB(t, path)
			stream = attachCommit(t, s, p, 3)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			_, wait := stream.Wait(ctx)
			_, proof := stream.Proof(ctx, ref, 0)
			_, result := stream.Result(ctx, ref)
			ack := stream.Acknowledge(ctx, ref, CompletionHandoff)
			for _, err := range []error{wait, proof, result, ack} {
				if !errors.Is(err, ErrCompletionGap) {
					t.Fatal("conflicting replay did not fence access", err)
				}
			}
		})
	}
}
