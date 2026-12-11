package bridge

// AgentControlProtocolVersion is the capability document version. It is
// independent of the existing terminal and Bridge control-plane protocols.
const AgentControlProtocolVersion = "1.0"

// AgentControlCapabilities describes structured operations available to a
// session in its selected execution mode. A false value is authoritative.
// Request-specific approval/answer eligibility is still determined by the
// current pending request; these booleans describe adapter support only.
type AgentControlCapabilities struct {
	ProtocolVersion                string
	ControlLevel                   string
	StructuredMessagesSupported    bool
	StructuredPromptSupported      bool
	PromptAcknowledgementSupported bool
	StructuredQuestionsSupported   bool
	StructuredApprovalSupported    bool
	PendingSummarySupported        bool
	RemoteResponseSupported        bool
	TurnInterruptionSupported      bool
	EventReplaySupported           bool
	SessionResumeSupported         bool
	StructuredResultsSupported     bool
}

// AgentControlCapabilityProvider reports actual support for a live provider
// instance. It must return all-false when its structured connection is lost.
type AgentControlCapabilityProvider interface {
	AgentControlCapabilities(sessionID string) AgentControlCapabilities
}

// GetAgentControlCapabilities fails closed for terminal-only, recovered and
// stopped sessions. A local writer can temporarily prevent a control command
// without changing the provider's underlying capability.
func (s *Supervisor) GetAgentControlCapabilities(sessionID string) (AgentControlCapabilities, error) {
	s.mu.RLock()
	ms, ok := s.sessions[sessionID]
	s.mu.RUnlock()
	if !ok {
		return AgentControlCapabilities{}, ErrSessionNotFound
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	caps := AgentControlCapabilities{ProtocolVersion: AgentControlProtocolVersion, ControlLevel: "observation_only"}
	if ms.recovered || ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached {
		return caps, nil
	}
	if p, ok := ms.provider.(AgentControlCapabilityProvider); ok {
		caps = p.AgentControlCapabilities(sessionID)
		caps.ProtocolVersion = AgentControlProtocolVersion
		if caps.ControlLevel == "" {
			caps.ControlLevel = "observation_only"
		}
	}
	if _, ok := s.store.(AgentEventStore); !ok {
		caps.EventReplaySupported = false
	}
	if _, ok := s.store.(AgentPromptStore); !ok {
		caps.StructuredPromptSupported = false
		// A translated PTY turn exists only after its prompt has been
		// durably claimed. Without that ledger there is no exact remote
		// turn ID to interrupt.
		if terminal, ok := ms.provider.(TerminalInteractionProvider); ok && terminal.TerminalControlEnabled(sessionID) && ms.ptmx != nil {
			caps.TurnInterruptionSupported = false
		}
	}
	if terminal, ok := ms.provider.(TerminalInteractionProvider); ok && terminal.TerminalControlEnabled(sessionID) && ms.ptmx != nil {
		interrupter, supported := ms.provider.(TerminalTurnInterrupter)
		if !supported || len(interrupter.TerminalInterruptSequence(sessionID)) == 0 {
			caps.TurnInterruptionSupported = false
		}
	}
	if ms.screen != nil && ms.screen.disabled {
		if terminal, ok := ms.provider.(TerminalInteractionProvider); ok && terminal.TerminalControlEnabled(sessionID) {
			caps.StructuredPromptSupported = false
			caps.TurnInterruptionSupported = false
		}
	}
	if !caps.StructuredPromptSupported && !caps.StructuredQuestionsSupported && !caps.StructuredApprovalSupported && !caps.TurnInterruptionSupported {
		caps.ControlLevel = "observation_only"
	}
	return caps, nil
}
