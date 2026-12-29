package bridge

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"
)

// CompletionBinding comes only from independently authenticated control state.
// One preauthorized turn per store. No config, CLI or wire method enables it.
type CompletionBinding struct {
	Organization, Installation, Actor, Subject, Epoch string
	Session, Turn, Task, Prompt, Run                  string

	After       uint64
	ExpiresUnix int64
}

// CompletionReference is the entire notification. Origin and generation
// belong to the authenticated channel, never to this payload.
type CompletionReference struct {
	Session  string `json:"sessionId"`
	Event    string `json:"eventId"`
	Sequence uint64 `json:"sequence,string"`
}

// CompletionAuthority must verify the negotiated capability, current connection,
// installation, tenant, membership and exact unrevoked turn grant. Receipt must
// independently authenticate the phase and reference on that connection.
// There is deliberately no production adapter until Bridge supports this contract.
type CompletionAuthority interface {
	Current(context.Context, CompletionBinding, uint64) bool
	Receipt(context.Context, CompletionBinding, uint64, CompletionReference, CompletionPhase) bool
}

type CompletionPhase string

const (
	CompletionHandoff  CompletionPhase = "pending"
	CompletionAccepted CompletionPhase = "accepted"
)

var (
	ErrCompletionDenied    = errors.New("completion scope unavailable")
	ErrCompletionGap       = errors.New("completion proof unavailable")
	ErrCompletionHandedOff = errors.New("completion already handed off")
	commitBucket           = []byte("native_completion_v1")
	commitStateKey         = []byte("state")
	commitProofKey         = []byte("proof")
	commitIdentifier       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$`)
)

const maxCommitProof = 2 * agentEventRetention

type completionState struct {
	Binding      CompletionBinding
	Generation   uint64
	Last         uint64
	Ref          CompletionReference
	Digest       [32]byte
	Occurred     time.Time
	Phase        CompletionPhase
	Gap, Revoked bool
}

// CompletionStream is a single-generation, single-turn capability.
type CompletionStream struct {
	store      *BoltSessionStore
	binding    CompletionBinding
	generation uint64
	auth       CompletionAuthority
}

type commitSignal struct {
	mu      sync.Mutex
	changed chan struct{}
}

func (s *commitSignal) watch() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (s *commitSignal) notify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

func commitUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func (b CompletionBinding) valid() bool {
	for _, id := range []string{b.Organization, b.Installation, b.Actor, b.Subject, b.Epoch, b.Prompt} {
		if !commitUUID(id) {
			return false
		}
	}
	for _, id := range []string{b.Session, b.Turn, b.Task, b.Run} {
		if !commitIdentifier.MatchString(id) {
			return false
		}
	}
	now := time.Now().Unix()
	return b.Subject != b.Actor && b.ExpiresUnix > now && b.ExpiresUnix <= now+3600
}

func (s *CompletionStream) current(ctx context.Context) bool {
	return s.auth != nil && s.generation != 0 && s.binding.valid() && ctx.Err() == nil &&
		s.auth.Current(ctx, s.binding, s.generation) && ctx.Err() == nil && time.Now().Unix() < s.binding.ExpiresUnix
}

func readCommit(b *bolt.Bucket) (completionState, error) {
	var r completionState
	if b == nil || json.Unmarshal(b.Get(commitStateKey), &r) != nil || r.Generation == 0 ||
		r.Last < r.Binding.After || (r.Phase != "" && r.Phase != CompletionHandoff && r.Phase != CompletionAccepted) {
		return r, ErrCompletionDenied
	}
	return r, nil
}

func saveCommit(b *bolt.Bucket, r completionState) error {
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return b.Put(commitStateKey, data)
}

// OpenCompletionStream arms before completion, or reattaches an identical
// binding with a strictly newer generation. The transaction serializes the
// history boundary with appends. No retroactive registration for settled turns.
func (store *BoltSessionStore) OpenCompletionStream(ctx context.Context, b CompletionBinding, gen uint64, auth CompletionAuthority) (*CompletionStream, error) {
	s := &CompletionStream{store, b, gen, auth}
	if !s.current(ctx) {
		return nil, ErrCompletionDenied
	}
	err := store.db.Update(func(tx *bolt.Tx) error {
		tx.OnCommit(store.commits.notify)
		if bucket := tx.Bucket(commitBucket); bucket != nil {
			old, err := readCommit(bucket)
			if err != nil {
				return err
			}
			if old.Binding.ExpiresUnix > time.Now().Unix() {
				if old.Binding != b || old.Generation >= gen || old.Revoked {
					return ErrCompletionDenied
				}
				old.Generation = gen
				return saveCommit(bucket, old)
			}
			if old.Binding.Epoch == b.Epoch {
				return ErrCompletionDenied
			}
			if err := tx.DeleteBucket(commitBucket); err != nil {
				return err
			}
		}
		var session SessionInfo
		var prompt AgentPrompt
		if json.Unmarshal(tx.Bucket(sessionsBucket).Get([]byte(b.Session)), &session) != nil ||
			session.SessionID != b.Session || session.Provider != "codex" ||
			json.Unmarshal(tx.Bucket(agentPromptsBucket).Get(promptKey(b.Session, b.Prompt)), &prompt) != nil ||
			prompt.SessionID != b.Session || prompt.PromptID != b.Prompt || prompt.TaskID != b.Task || prompt.TurnID != b.Turn ||
			(prompt.Status != "delivered" && prompt.Status != "provider_acknowledged") {
			return ErrCompletionDenied
		}
		var meta eventMeta
		raw := tx.Bucket(agentEventMetaBucket).Get([]byte(b.Session))
		if (raw != nil && json.Unmarshal(raw, &meta) != nil) || b.After > meta.Last ||
			(meta.Last != 0 && (meta.Oldest == 0 || meta.Oldest-1 > b.After)) || meta.Last-b.After > agentEventRetention {
			return ErrCompletionGap
		}
		bucket, err := tx.CreateBucket(commitBucket)
		if err != nil {
			return err
		}
		if _, err = bucket.CreateBucket(commitProofKey); err != nil {
			return err
		}
		r := completionState{Binding: b, Generation: gen, Last: b.After}
		for r.Last < meta.Last {
			var e AgentEvent
			if json.Unmarshal(tx.Bucket(agentEventsBucket).Get(chunkKey(b.Session, r.Last+1)), &e) != nil {
				return ErrCompletionGap
			}
			var prior struct {
				Sequence uint64
				Digest   string
			}
			var digest [32]byte
			if json.Unmarshal(tx.Bucket(agentEventIDsBucket).Get([]byte(e.SessionID+"/"+e.EventID)), &prior) != nil || prior.Sequence != e.Sequence || len(prior.Digest) != 64 {
				return ErrCompletionGap
			}
			if _, err := hex.Decode(digest[:], []byte(prior.Digest)); err != nil {
				return ErrCompletionGap
			}
			if err := r.record(bucket, e, digest); err != nil {
				return err
			}
			if r.Gap || r.Ref.Sequence != 0 {
				return ErrCompletionGap
			}
		}
		return saveCommit(bucket, r)
	})
	if err != nil {
		return nil, err
	}
	if !s.current(ctx) {
		return nil, ErrCompletionDenied
	}
	return s, nil
}

func (b CompletionBinding) matchesTerminal(e AgentEvent) bool {
	return e.SessionID == b.Session && e.TurnID == b.Turn && e.Type == "turn.completed" &&
		e.Provider == "codex" && e.Source == "provider" && e.Verification == "native_provider" &&
		e.Payload["status"] == "completed" && e.TaskID == b.Task && e.PromptID == b.Prompt &&
		commitUUID(e.EventID) && !e.Timestamp.IsZero()
}

// Keep only the proof projection, never text, commands, requests or answers.
// A bounded independent pin keeps the ordinary journal's visibility unchanged.
func (r *completionState) record(bucket *bolt.Bucket, e AgentEvent, digest [32]byte) error {
	b := r.Binding
	if e.SessionID != b.Session || e.Sequence == 0 || e.Sequence != r.Last+1 || e.Sequence-b.After > maxCommitProof ||
		(e.Type == "agent.error" && e.Payload["code"] == "upstream_event_gap") {
		r.Gap = true
		return nil
	}
	// A provider can reject a prompt before it assigns a turn ID.
	// Follow the same authority rules as the durable prompt ledger.
	if e.PromptID == b.Prompt {
		outcome := agentPromptOutcome(e)
		if outcome == "failed" || outcome == "cancelled" ||
			(outcome == "completed" && e.TurnID != b.Turn) ||
			(outcome == "provider_acknowledged" && e.TurnID != "" && e.TurnID != b.Turn) {
			r.Gap = true
			return nil
		}
	}
	key := proofIdentityKey(e.EventID)
	pin := proofIdentity{Sequence: e.Sequence, Occurred: e.Timestamp, Digest: digest, Bound: e.TurnID == b.Turn || e.PromptID == b.Prompt}
	native := b.matchesTerminal(e)
	e.Payload = nil
	e.RequestID = ""
	if e.TurnID == b.Turn {
		if (e.TaskID != "" && e.TaskID != b.Task) || (e.PromptID != "" && e.PromptID != b.Prompt) ||
			e.Type == "turn.failed" || e.Type == "turn.interrupted" {
			r.Gap = true
			return nil
		}
		if e.Type == "turn.completed" {
			if r.Ref.Sequence != 0 || !native {
				r.Gap = true
				return nil
			}
			r.Ref = CompletionReference{b.Session, e.EventID, e.Sequence}
			e.Payload = map[string]string{"status": "completed"}
		}
	} else {
		// Unrelated entries only establish continuity.
		e = AgentEvent{ProtocolVersion: e.ProtocolVersion, SessionID: e.SessionID, Sequence: e.Sequence, Type: e.Type}
	}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	proof := bucket.Bucket(commitProofKey)
	if proof == nil {
		r.Gap = true
		return nil
	}
	if key == nil || proof.Get(key) != nil {
		r.Gap = true
		return nil
	}
	raw, err := json.Marshal(pin)
	if err != nil {
		return err
	}
	if err := proof.Put(key, raw); err != nil {
		return err
	}
	r.Last = e.Sequence
	return proof.Put(chunkKey(b.Session, e.Sequence), data)
}

// Check both sides of an ordinary UUID collision. A changed replay can
// remove the correlation fields or reuse an unrelated ID for a bound turn.
func (store *BoltSessionStore) invalidateCollision(tx *bolt.Tx, incoming, prior AgentEvent) error {
	bucket := tx.Bucket(commitBucket)
	if bucket == nil {
		return nil
	}
	r, err := readCommit(bucket)
	if err != nil || r.Binding.Session != incoming.SessionID || r.Gap || r.Revoked || r.Phase == CompletionAccepted || time.Now().Unix() >= r.Binding.ExpiresUnix {
		return nil
	}
	bound := func(e AgentEvent) bool {
		return e.PromptID == r.Binding.Prompt || e.TurnID == r.Binding.Turn || (e.Type == "agent.error" && e.Payload["code"] == "upstream_event_gap")
	}
	if !bound(incoming) && !bound(prior) && prior.EventID != "" {
		return nil
	}
	r.Gap = true
	tx.OnCommit(store.commits.notify)
	return saveCommit(bucket, r)
}

// Keep at most one identity per proof position. A binary prefix separates
// these keys from session-prefixed sequence keys. Acceptance drops both.
type proofIdentity struct {
	Sequence uint64
	Occurred time.Time
	Digest   [32]byte
	Bound    bool
}

func canonicalEventID(id string) string {
	u, err := uuid.Parse(id)
	if err != nil {
		return ""
	}
	return u.String()
}

func proofIdentityKey(id string) []byte {
	u, err := uuid.Parse(id)
	if err != nil {
		return nil
	}
	return append([]byte{0}, u[:]...)
}

// The terminal alone stays deduplicated after downstream acceptance.
func (store *BoltSessionStore) restorePinnedIdentity(tx *bolt.Tx, e *AgentEvent, digest [32]byte) (matched, conflict bool, err error) {
	bucket := tx.Bucket(commitBucket)
	if bucket == nil {
		return false, false, nil
	}
	r, err := readCommit(bucket)
	// Sweep before either deduplication path can return an existing event.
	if err == nil && time.Now().Unix() >= r.Binding.ExpiresUnix {
		tx.OnCommit(store.commits.notify)
		return false, false, tx.DeleteBucket(commitBucket)
	}
	if err != nil || r.Binding.Session != e.SessionID {
		return false, false, nil
	}
	var pin proofIdentity
	if r.Ref.Sequence != 0 && canonicalEventID(r.Ref.Event) == canonicalEventID(e.EventID) {
		pin = proofIdentity{Sequence: r.Ref.Sequence, Occurred: r.Occurred, Digest: r.Digest, Bound: true}
	} else {
		proof := bucket.Bucket(commitProofKey)
		if proof == nil {
			return false, false, nil
		}
		raw := proof.Get(proofIdentityKey(e.EventID))
		if raw == nil {
			return false, false, nil
		}
		if json.Unmarshal(raw, &pin) != nil || pin.Sequence <= r.Binding.After || pin.Sequence > r.Last || pin.Occurred.IsZero() {
			pin = proofIdentity{Bound: true}
		}
	}
	if pin.Sequence == 0 || pin.Digest != digest {
		prior := AgentEvent{EventID: e.EventID}
		if pin.Bound {
			prior.TurnID = r.Binding.Turn
		}
		return true, true, store.invalidateCollision(tx, *e, prior)
	}
	e.Sequence, e.Timestamp = pin.Sequence, pin.Occurred
	return true, false, nil
}

// Called inside the journal's write transaction. OnCommit can only signal
// after Bolt commits the event, prompt outcome and reference together.
func (store *BoltSessionStore) recordCompletion(tx *bolt.Tx, e AgentEvent, digest [32]byte) (bool, error) {
	bucket := tx.Bucket(commitBucket)
	if bucket == nil {
		return false, nil
	}
	r, err := readCommit(bucket)
	if err != nil {
		return false, nil
	} // unreadable side state cannot authorize replay
	if time.Now().Unix() >= r.Binding.ExpiresUnix {
		tx.OnCommit(store.commits.notify)
		return false, tx.DeleteBucket(commitBucket)
	}
	if r.Binding.Session != e.SessionID || r.Gap || r.Phase == CompletionAccepted || r.Revoked {
		return false, nil
	}
	before := r.Ref
	if err := r.record(bucket, e, digest); err != nil {
		return false, err
	}
	if r.Ref != before {
		r.Digest = digest
		r.Occurred = e.Timestamp
	}
	if r.Gap || r.Ref != before {
		tx.OnCommit(store.commits.notify)
	}
	// Report the transition itself. Contradictory evidence may lack matching metadata.
	return r.Gap, saveCommit(bucket, r)
}

func (s *CompletionStream) state(tx *bolt.Tx) (completionState, error) {
	r, err := readCommit(tx.Bucket(commitBucket))
	if err != nil || r.Generation != s.generation || r.Binding != s.binding || r.Revoked || !r.Binding.valid() {
		return r, ErrCompletionDenied
	}
	if r.Gap {
		return r, ErrCompletionGap
	}
	if r.Phase != CompletionAccepted {
		var meta eventMeta
		raw := tx.Bucket(agentEventMetaBucket).Get([]byte(s.binding.Session))
		if (raw != nil && json.Unmarshal(raw, &meta) != nil) || meta.Last != r.Last {
			return r, ErrCompletionGap
		}
		if r.Ref.Sequence != 0 {
			proof := tx.Bucket(commitBucket).Bucket(commitProofKey)
			var terminal AgentEvent
			if proof == nil || json.Unmarshal(proof.Get(chunkKey(s.binding.Session, r.Ref.Sequence)), &terminal) != nil ||
				r.Ref.Session != s.binding.Session || r.Ref.Sequence <= s.binding.After || r.Ref.Sequence > r.Last ||
				terminal.Sequence != r.Ref.Sequence || terminal.EventID != r.Ref.Event || !terminal.Timestamp.Equal(r.Occurred) ||
				!s.binding.matchesTerminal(terminal) {
				return r, ErrCompletionGap
			}
		}
	}

	return r, nil
}

// Wait observes commits without polling. Attach before inspecting durable state
// so a commit racing reconnect cannot be missed. Retransmission before ACK
// always returns the same identity. The authenticated sender must fence writes.
func (s *CompletionStream) Wait(ctx context.Context) (CompletionReference, error) {
	ctx, cancel := context.WithDeadline(ctx, time.Unix(s.binding.ExpiresUnix, 0))
	defer cancel()
	for {
		changed := s.store.commits.watch()
		if !s.current(ctx) {
			return CompletionReference{}, ErrCompletionDenied
		}
		var ref CompletionReference
		err := s.store.db.View(func(tx *bolt.Tx) error {
			r, err := s.state(tx)
			if err != nil {
				return err
			}
			if r.Phase != "" {
				return ErrCompletionHandedOff
			}
			ref = r.Ref
			return nil
		})
		if err != nil {
			return CompletionReference{}, err
		}
		if ref.Sequence != 0 {
			if !s.current(ctx) {
				return CompletionReference{}, ErrCompletionDenied
			}
			// Bolt publishes state before OnCommit signals. The channel
			// wakes sleeping readers but cannot fence this return.
			err = s.store.db.View(func(tx *bolt.Tx) error {
				r, err := s.state(tx)
				if err != nil {
					return err
				}
				if r.Phase != "" {
					return ErrCompletionHandedOff
				}
				if r.Ref != ref {
					return ErrCompletionGap
				}
				return nil
			})
			if err != nil {
				return CompletionReference{}, err
			}
			return ref, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return CompletionReference{}, ctx.Err()
		}
	}
}

// A receipt, disconnect or revocation can race the external authority
// check. Revalidate durable state after that check without holding Bolt
// locks while calling the adapter.
func (s *CompletionStream) readable(ctx context.Context, ref CompletionReference) bool {
	if !s.current(ctx) {
		return false
	}
	return s.store.db.View(func(tx *bolt.Tx) error {
		r, err := s.state(tx)
		if err != nil || r.Ref != ref || r.Phase == CompletionAccepted {
			return ErrCompletionDenied
		}
		return nil
	}) == nil
}

// Result returns the correlation-only projection for the authorized
// readback adapter. The receiver still has to verify every proof page.
func (s *CompletionStream) Result(ctx context.Context, ref CompletionReference) (AgentTurnResult, error) {
	if !s.current(ctx) || ref.Sequence == 0 {
		return AgentTurnResult{}, ErrCompletionDenied
	}
	var result AgentTurnResult
	err := s.store.db.View(func(tx *bolt.Tx) error {
		r, err := s.state(tx)
		if err != nil {
			return err
		}
		if r.Phase == CompletionAccepted || r.Ref != ref {
			return ErrCompletionDenied
		}
		var prompt AgentPrompt
		b := s.binding
		if json.Unmarshal(tx.Bucket(agentPromptsBucket).Get(promptKey(b.Session, b.Prompt)), &prompt) != nil ||
			prompt.SessionID != b.Session || prompt.PromptID != b.Prompt || prompt.TaskID != b.Task ||
			prompt.TurnID != b.Turn || prompt.Status != "completed" {
			return ErrCompletionGap
		}
		result = AgentTurnResult{SessionID: b.Session, TurnID: b.Turn, TaskID: b.Task, PromptID: b.Prompt, Status: prompt.Status, LastSequence: r.Last}
		return nil
	})
	if err != nil {
		return AgentTurnResult{}, err
	}
	if !s.readable(ctx, ref) {
		return AgentTurnResult{}, ErrCompletionDenied
	}
	return result, nil
}

// Proof provides the pinned metadata for authorized readback only. The
// notification never carries proof. Each read is bounded to one protocol page.
func (s *CompletionStream) Proof(ctx context.Context, ref CompletionReference, after uint64) (AgentEventPage, error) {
	if !s.current(ctx) || after < s.binding.After || ref.Sequence == 0 {
		return AgentEventPage{}, ErrCompletionDenied
	}
	var page AgentEventPage
	err := s.store.db.View(func(tx *bolt.Tx) error {
		r, err := s.state(tx)
		if err != nil {
			return err
		}
		if r.Ref != ref || r.Phase == CompletionAccepted {
			return ErrCompletionDenied
		}
		proof := tx.Bucket(commitBucket).Bucket(commitProofKey)
		if proof == nil || after > r.Last {
			return ErrCompletionGap
		}
		page = AgentEventPage{OldestSequence: s.binding.After + 1, NextSequence: after, LastSequence: r.Last}
		for page.NextSequence < r.Last && len(page.Events) < 16 {
			var e AgentEvent
			seq := page.NextSequence + 1
			if json.Unmarshal(proof.Get(chunkKey(ref.Session, seq)), &e) != nil || e.Sequence != seq || e.SessionID != ref.Session {
				return ErrCompletionGap
			}
			page.Events = append(page.Events, e)
			page.NextSequence = seq
		}
		return nil
	})
	if err != nil {
		return AgentEventPage{}, err
	}
	if !s.readable(ctx, ref) {
		return AgentEventPage{}, ErrCompletionDenied
	}
	return page, nil
}

// Acknowledge requires independent authenticated receipts. The handoff ACK
// stops replay only. Downstream acceptance releases the pin.
func (s *CompletionStream) Acknowledge(ctx context.Context, ref CompletionReference, phase CompletionPhase) error {
	if ref.Sequence == 0 || (phase != CompletionHandoff && phase != CompletionAccepted) || !s.current(ctx) ||
		!s.auth.Receipt(ctx, s.binding, s.generation, ref, phase) || !s.current(ctx) {
		return ErrCompletionDenied
	}
	return s.store.db.Update(func(tx *bolt.Tx) error {
		r, err := s.state(tx)
		if err != nil {
			return err
		}
		if r.Ref != ref || (phase == CompletionAccepted && r.Phase == "") {
			return ErrCompletionDenied
		}
		if r.Phase == phase || r.Phase == CompletionAccepted {
			return nil
		}
		if phase == CompletionAccepted {
			if err := tx.Bucket(commitBucket).DeleteBucket(commitProofKey); err != nil {
				return err
			}
		}
		r.Phase = phase
		tx.OnCommit(s.store.commits.notify)
		return saveCommit(tx.Bucket(commitBucket), r)
	})
}

// Revoke tombstones this exact binding even after membership has disappeared.
// Never release proof on revocation alone. Expired data is swept on append.
func (s *CompletionStream) Revoke() error {
	return s.store.db.Update(func(tx *bolt.Tx) error {
		r, err := readCommit(tx.Bucket(commitBucket))
		if err != nil || r.Binding != s.binding || r.Generation != s.generation {
			return ErrCompletionDenied
		}
		r.Revoked = true
		tx.OnCommit(s.store.commits.notify)
		return saveCommit(tx.Bucket(commitBucket), r)
	})
}
