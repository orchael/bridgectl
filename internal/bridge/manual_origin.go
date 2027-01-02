package bridge

import "time"

// ManualOrigin is short-lived observation evidence. It grants no permission
// to answer a request and never substitutes for a prompt ledger entry.
type ManualOrigin struct {
	Version           int       `json:"version"`
	Verified          bool      `json:"verified"`
	Provider          string    `json:"provider"`
	SessionGeneration string    `json:"sessionGeneration"`
	TurnID            string    `json:"turnId"`
	RequestID         string    `json:"requestId"`
	Revision          string    `json:"revision"`
	Digest            string    `json:"digest"`
	ExpiresAt         time.Time `json:"expiresAt"`
}

type ManualOriginProvider interface {
	ManualOrigin(sessionID, requestID, digest string) *ManualOrigin
}

func (s *Supervisor) ManualOrigin(sessionID, requestID, digest string) *ManualOrigin {
	s.mu.RLock()
	ms := s.sessions[sessionID]
	s.mu.RUnlock()
	if ms == nil {
		return nil
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	p, ok := ms.provider.(ManualOriginProvider)
	if !ok || ms.recovered || ms.terminalTurn != nil || (ms.info.State != SessionStateRunning && ms.info.State != SessionStateAttached) {
		return nil
	}
	return p.ManualOrigin(sessionID, requestID, digest)
}
