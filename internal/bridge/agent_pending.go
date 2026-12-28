package bridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// AgentPendingRequest is a live provider request. Its digest binds remote
// decisions to the exact provider frame, including command and scope. Details
// are never stored in session metadata or the event journal.
type AgentPendingRequest struct {
	ID                 string
	Revision           uint64
	Digest             string
	Type               PendingRequestType
	SessionID          string
	TaskID             string
	PromptID           string
	TurnID             string
	Question           string
	Choices            []string
	MultipleChoice     bool
	FreeTextSupported  bool
	Command            string
	WorkingDirectory   string
	PermissionScope    string
	Justification      string
	ReasonCode         string
	AvailableDecisions []string
	CreatedAt          time.Time
	ExpiresAt          time.Time
}

var ErrStaleAgentRequest = errors.New("agent request is stale or changed")

type AgentPendingRequestProvider interface {
	GetAgentPendingRequest(string) (*AgentPendingRequest, error)
}

func (s *Supervisor) GetAgentPendingRequest(sessionID string) (*AgentPendingRequest, error) {
	s.mu.RLock()
	ms := s.sessions[sessionID]
	s.mu.RUnlock()
	if ms == nil {
		return nil, ErrSessionNotFound
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.recovered {
		return nil, ErrSessionRecoveryUnavailable
	}
	provider, ok := ms.provider.(AgentPendingRequestProvider)
	if !ok {
		return nil, ErrRemoteResponseUnsupported
	}
	pending, err := provider.GetAgentPendingRequest(sessionID)
	if err != nil || pending == nil {
		return pending, err
	}
	if turn := ms.terminalTurn; turn != nil {
		pending.TaskID, pending.PromptID, pending.TurnID = turn.taskID, turn.promptID, turn.turnID
	}
	return pending, nil
}

// AgentQuestionContext preserves the provider's display-only labels for the
// existing pending request projection. The answer keys remain in Choices.
func AgentQuestionContext(header string, descriptions []string) string {
	present := header != ""
	for _, text := range descriptions {
		present = present || text != ""
	}
	if !present {
		return ""
	}
	raw, _ := json.Marshal(struct {
		Header             string   `json:"header,omitempty"`
		ChoiceDescriptions []string `json:"choiceDescriptions,omitempty"`
	}{header, descriptions})
	return string(raw)
}

// ValidReviewJSON requires a single bounded-depth value with unique object
// keys throughout. Last-key-wins decoding can hide earlier sensitive values
// when the original JSON is retained for display.
func ValidReviewJSON(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if uniqueJSONValue(decoder, 0) != nil {
		return false
	}
	return decoder.Decode(new(any)) == io.EOF
}

func uniqueJSONValue(decoder *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("JSON nesting exceeds review bound")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]struct{}{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("invalid JSON key")
			}
			if _, exists := seen[key]; exists {
				return errors.New("duplicate JSON key")
			}
			seen[key] = struct{}{}
			if err := uniqueJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for decoder.More() {
			if err := uniqueJSONValue(decoder, depth+1); err != nil {
				return err
			}
		}
	default:
		return errors.New("invalid JSON delimiter")
	}
	_, err = decoder.Token()
	return err
}
