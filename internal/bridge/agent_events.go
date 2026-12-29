package bridge

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/telemetry"
	bolt "go.etcd.io/bbolt"
)

// AgentEvent is a bounded, user-visible control event. Provider frames must be
// normalized before appending; raw transcripts and model reasoning are excluded.
type AgentEvent struct {
	ProtocolVersion string    `json:"protocolVersion"`
	EventID         string    `json:"eventId"`
	Sequence        uint64    `json:"sequence"`
	SessionID       string    `json:"sessionId"`
	Provider        string    `json:"provider"`
	TaskID          string    `json:"taskId,omitempty"`
	PromptID        string    `json:"promptId,omitempty"`
	TurnID          string    `json:"turnId,omitempty"`
	RequestID       string    `json:"requestId,omitempty"`
	Timestamp       time.Time `json:"timestamp"`
	Source          string    `json:"source"`
	// Verification states what was actually established by this event. A PTY
	// write is never treated as native provider acknowledgement.
	Verification string            `json:"verification"`
	Type         string            `json:"type"`
	Payload      map[string]string `json:"payload,omitempty"`
}

type AgentEventPage struct {
	Events         []AgentEvent `json:"events"`
	OldestSequence uint64       `json:"oldestSequence"`
	LastSequence   uint64       `json:"lastSequence"`
	NextSequence   uint64       `json:"nextSequence"`
	Gap            bool         `json:"gap"`
}

// AgentEventStore is optional so existing in-memory test stores remain valid.
type AgentEventStore interface {
	AppendAgentEvent(AgentEvent) (AgentEvent, error)
	LoadAgentEvents(string, uint64, int) (AgentEventPage, error)
}

// AgentEventSinkProvider emits normalized events synchronously. A provider
// must stop structured control if durable appends fail; events cannot be
// silently dropped while reporting event replay support.
type AgentEventSinkProvider interface {
	SetAgentEventSink(string, func(AgentEvent) error)
}

func (s *Supervisor) AppendAgentEvent(event AgentEvent) (AgentEvent, error) {
	store, ok := s.store.(AgentEventStore)
	if !ok {
		return AgentEvent{}, ErrRemoteResponseUnsupported
	}
	appended, err := store.AppendAgentEvent(event)
	if err != nil {
		return AgentEvent{}, err
	}
	if event.Source == "provider" && event.Type == "response.acknowledged" && event.RequestID != "" {
		if answers, ok := s.store.(AgentAnswerStore); ok {
			answer, found, err := answers.GetAgentAnswer(event.SessionID, event.RequestID)
			if err != nil {
				return appended, err
			}
			if found && !answer.ProviderAcknowledged {
				answer.Status, answer.Code, answer.ProviderAcknowledged = "provider_acknowledged", "", true
				if err := answers.UpdateAgentAnswer(answer); err != nil {
					return appended, err
				}
			}
		}
		if decisions, ok := s.store.(AgentDecisionStore); ok {
			decision, found, err := decisions.GetAgentDecision(event.SessionID, event.RequestID)
			if err != nil {
				return appended, err
			}
			if found && !decision.ProviderAcknowledged {
				decision.Status, decision.Code, decision.ProviderAcknowledged = "provider_acknowledged", "", true
				if err := decisions.UpdateAgentDecision(decision); err != nil {
					return appended, err
				}
			}
		}
	}
	if outcome := agentPromptOutcome(appended); outcome != "" && outcome != "delivery_unknown" {
		if prompts, ok := s.store.(AgentPromptStore); ok {
			if err := prompts.CompleteAgentPrompt(appended.SessionID, appended.PromptID, outcome, appended.TurnID); err != nil {
				return appended, err
			}
		}
	}
	return appended, nil
}

func agentPromptOutcome(event AgentEvent) string {
	if event.PromptID == "" {
		return ""
	}
	provider := event.Source == "provider"
	hookFailure := event.Source == "provider-hook" && event.Verification == "observed_transition" && event.Type == "turn.failed"
	observedTerminal := event.Source == "observation" && event.Verification == "observed_transition" &&
		(event.Type == "turn.interrupted" || event.Type == "turn.completed")
	streamFailure := event.Source == "observation" && event.Type == "turn.failed" &&
		(event.Payload["code"] == "sdk_stream_ended" || event.Payload["code"] == "sdk_stream_failed")
	if event.Source == "observation" && event.Type == "prompt.delivery_unknown" {
		return "delivery_unknown"
	}
	if !provider && !hookFailure && !observedTerminal && !streamFailure {
		return ""
	}
	switch event.Type {
	case "prompt.acknowledged":
		return "provider_acknowledged"
	case "prompt.failed", "turn.failed":
		return "failed"
	case "turn.completed":
		return "completed"
	case "turn.interrupted":
		return "cancelled"
	default:
		return ""
	}
}

func (s *Supervisor) GetAgentEvents(sessionID string, after uint64, limit int) (AgentEventPage, error) {
	s.mu.RLock()
	_, active := s.sessions[sessionID]
	s.mu.RUnlock()
	s.histMu.RLock()
	_, historical := s.history[sessionID]
	s.histMu.RUnlock()
	if !active && !historical {
		return AgentEventPage{}, ErrSessionNotFound
	}
	store, ok := s.store.(AgentEventStore)
	if !ok {
		return AgentEventPage{}, ErrRemoteResponseUnsupported
	}
	return store.LoadAgentEvents(sessionID, after, limit)
}

var ErrAgentEventInvalid = errors.New("invalid agent event")
var ErrAgentEventConflict = errors.New("agent event ID conflicts with existing event")

const agentEventRetention = 1024
const agentEventPageLimit = 128
const agentEventMaxBytes = 4096

type eventMeta struct {
	Last   uint64 `json:"last"`
	Oldest uint64 `json:"oldest"`
}

// AppendAgentEvent atomically allocates a session-local cursor and deduplicates
// a provider event ID. At most 1024 events survive per session. Values are
// redacted before persistence; no raw provider frame is stored.
func (s *BoltSessionStore) AppendAgentEvent(event AgentEvent) (AgentEvent, error) {
	if event.SessionID == "" || len(event.SessionID) > 256 || event.Provider == "" || len(event.Provider) > 64 ||
		len(event.Type) == 0 || len(event.Type) > 64 || len(event.TaskID) > 256 || len(event.PromptID) > 256 ||
		len(event.TurnID) > 256 || len(event.RequestID) > 256 ||
		(event.Source != "provider" && event.Source != "bridgectl" && event.Source != "observation" && event.Source != "provider-hook") || len(event.Payload) > 16 ||
		(event.Verification != "" && event.Verification != "native_provider" && event.Verification != "terminal_write" && event.Verification != "observed_transition" && event.Verification != "local") {
		return AgentEvent{}, ErrAgentEventInvalid
	}
	if event.Verification == "" {
		switch event.Source {
		case "provider":
			event.Verification = "native_provider"
		case "observation", "provider-hook":
			event.Verification = "observed_transition"
		default:
			event.Verification = "local"
		}
	}
	if event.Source == "provider" && event.Verification != "native_provider" ||
		(event.Source == "observation" || event.Source == "provider-hook") && event.Verification != "observed_transition" ||
		event.Source == "bridgectl" && event.Verification != "local" && event.Verification != "terminal_write" {
		return AgentEvent{}, ErrAgentEventInvalid
	}
	if event.EventID == "" {
		event.EventID = uuid.NewString()
	}
	if _, err := uuid.Parse(event.EventID); err != nil {
		return AgentEvent{}, ErrAgentEventInvalid
	}
	for k, v := range event.Payload {
		if len(k) == 0 || len(k) > 64 || len(v) > 2048 || !utf8.ValidString(v) {
			return AgentEvent{}, ErrAgentEventInvalid
		}
		event.Payload[k] = telemetry.DefaultRedactor(v)
	}
	event.ProtocolVersion = AgentControlProtocolVersion
	event.Timestamp = time.Now().UTC()
	event.Sequence = 0
	identity := event
	identity.Timestamp = time.Time{}
	canonical, err := json.Marshal(identity)
	// Provider-visible text can be within the per-field byte bound while JSON
	// escaping expands it beyond the durable record bound. Preserve the event
	// and its correlation by omitting the largest payload fields first.
	for len(canonical) > agentEventMaxBytes && len(identity.Payload) > 0 {
		longest := ""
		for key, value := range identity.Payload {
			if longest == "" || len(value) > len(identity.Payload[longest]) {
				longest = key
			}
		}
		if len(identity.Payload[longest]) <= len("[omitted: event size limit]") {
			break
		}
		identity.Payload[longest] = "[omitted: event size limit]"
		canonical, err = json.Marshal(identity)
	}
	if err != nil || len(canonical) > agentEventMaxBytes {
		return AgentEvent{}, ErrAgentEventInvalid
	}
	event.Payload = identity.Payload
	digest := sha256.Sum256(canonical)
	idKey := []byte(event.SessionID + "/" + event.EventID)
	var committedConflict error
	err = s.db.Update(func(tx *bolt.Tx) error {
		events, ids, metas := tx.Bucket(agentEventsBucket), tx.Bucket(agentEventIDsBucket), tx.Bucket(agentEventMetaBucket)
		// Check the pin first so eviction cannot change conflict handling.
		if matched, conflict, err := s.restorePinnedIdentity(tx, &event, digest); matched || err != nil {
			if conflict {
				committedConflict = ErrAgentEventConflict
			}
			return err
		}
		if previous := ids.Get(idKey); previous != nil {
			var old AgentEvent
			collision := func() error {
				committedConflict = ErrAgentEventConflict
				return s.invalidateCollision(tx, event, old)
			}
			var ref struct {
				Sequence uint64 `json:"sequence"`
				Digest   string `json:"digest"`
			}
			if json.Unmarshal(previous, &ref) != nil {
				return collision()
			}
			stored := events.Get(chunkKey(event.SessionID, ref.Sequence))
			if stored == nil {
				return collision()
			}

			if json.Unmarshal(stored, &old) != nil {
				return collision()
			}
			if hex.EncodeToString(digest[:]) != ref.Digest {
				return collision()
			}
			event = old
			return nil
		}
		var meta eventMeta
		if raw := metas.Get([]byte(event.SessionID)); raw != nil && json.Unmarshal(raw, &meta) != nil {
			return fmt.Errorf("corrupt event metadata")
		}
		meta.Last++
		if meta.Oldest == 0 {
			meta.Oldest = 1
		}
		event.Sequence = meta.Last
		stored, err := json.Marshal(event)
		if err != nil {
			return err
		}
		if err := events.Put(chunkKey(event.SessionID, event.Sequence), stored); err != nil {
			return err
		}
		ref, _ := json.Marshal(struct {
			Sequence uint64 `json:"sequence"`
			Digest   string `json:"digest"`
		}{event.Sequence, hex.EncodeToString(digest[:])})
		if err := ids.Put(idKey, ref); err != nil {
			return err
		}
		for meta.Last-meta.Oldest+1 > agentEventRetention {
			key := chunkKey(event.SessionID, meta.Oldest)
			if raw := events.Get(key); raw != nil {
				var removed AgentEvent
				if json.Unmarshal(raw, &removed) == nil {
					if err := ids.Delete([]byte(event.SessionID + "/" + removed.EventID)); err != nil {
						return err
					}
				}
			}
			if err := events.Delete(key); err != nil {
				return err
			}
			meta.Oldest++
		}
		encoded, _ := json.Marshal(meta)
		if err := metas.Put([]byte(event.SessionID), encoded); err != nil {
			return err
		}
		invalidated, err := s.recordCompletion(tx, event, digest)
		if err != nil {
			return err
		}
		if outcome := agentPromptOutcome(event); outcome != "" {
			if outcome == "delivery_unknown" {
				return markAgentPromptUnknownTx(tx, event.SessionID, event.PromptID, event.Payload["code"])
			}
			err = completeAgentPromptTx(tx, event.SessionID, event.PromptID, outcome, event.TurnID, true)
			if errors.Is(err, ErrPromptConflict) && invalidated {
				// Preserve the prior ledger outcome, but commit the contradictory
				// journal evidence and its gap before reporting the conflict.
				committedConflict = ErrPromptConflict
				return nil
			}
			return err
		}
		return nil
	})
	if err == nil {
		err = committedConflict
	}
	return event, err
}

// LoadAgentEvents reports a gap even when the requested cursor is ahead of
// the durable tail (for example after restoring an older database snapshot).
func (s *BoltSessionStore) LoadAgentEvents(sessionID string, after uint64, limit int) (AgentEventPage, error) {
	if sessionID == "" || len(sessionID) > 256 {
		return AgentEventPage{}, ErrAgentEventInvalid
	}
	if limit <= 0 || limit > agentEventPageLimit {
		limit = agentEventPageLimit
	}
	page := AgentEventPage{Events: []AgentEvent{}, NextSequence: after}
	err := s.db.View(func(tx *bolt.Tx) error {
		var meta eventMeta
		if raw := tx.Bucket(agentEventMetaBucket).Get([]byte(sessionID)); raw != nil && json.Unmarshal(raw, &meta) != nil {
			return fmt.Errorf("corrupt event metadata")
		}
		page.OldestSequence, page.LastSequence = meta.Oldest, meta.Last
		if meta.Last == 0 {
			page.Gap = after != 0
			page.NextSequence = 0
			return nil
		}
		page.Gap = after < meta.Oldest-1 || after > meta.Last
		if page.Gap {
			after = meta.Oldest - 1
			page.NextSequence = after
		}
		prefix := []byte(sessionID + "/")
		cursor := tx.Bucket(agentEventsBucket).Cursor()
		for key, value := cursor.Seek(chunkKey(sessionID, after+1)); key != nil && bytes.HasPrefix(key, prefix) && len(page.Events) < limit; key, value = cursor.Next() {
			var event AgentEvent
			if err := json.Unmarshal(value, &event); err != nil {
				return err
			}
			page.Events = append(page.Events, event)
			page.NextSequence = event.Sequence
		}
		return nil
	})
	return page, err
}
