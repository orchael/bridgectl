package bridge

type AgentInteractionEvidence struct {
	Status               string `json:"status"`
	Code                 string `json:"code,omitempty"`
	ProviderAcknowledged bool   `json:"providerAcknowledged"`
}

// ReadAgentInteractionEvidence returns only receipts for the exact recorded
// response. It never calls a provider or replays a response.
func (s *Supervisor) ReadAgentInteractionEvidence(method, session, request string, revision uint64, digest, key, effect string) (AgentInteractionEvidence, bool, error) {
	switch method {
	case "AnswerAgentQuestion":
		store, ok := s.store.(AgentAnswerStore)
		if ok {
			record, found, err := store.GetAgentAnswer(session, request)
			if err != nil || !found || record.Revision != revision || record.Digest != digest || record.IdempotencyKey != key || effect == "" || record.AnswerDigest != effect {
				return AgentInteractionEvidence{}, false, err
			}
			return AgentInteractionEvidence{record.Status, record.Code, record.ProviderAcknowledged}, true, nil
		}
	case "DecideAgentApproval":
		store, ok := s.store.(AgentDecisionStore)
		if ok {
			record, found, err := store.GetAgentDecision(session, request)
			if err != nil || !found || record.Revision != revision || record.Digest != digest || record.IdempotencyKey != key || effect == "" || record.Decision != effect {
				return AgentInteractionEvidence{}, false, err
			}
			return AgentInteractionEvidence{record.Status, record.Code, record.ProviderAcknowledged}, true, nil
		}
	}
	return AgentInteractionEvidence{}, false, nil
}
