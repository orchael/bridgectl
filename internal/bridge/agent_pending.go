package bridge

import (
	"encoding/json"
	"errors"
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
