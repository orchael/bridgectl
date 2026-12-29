package localserver

import (
	"context"
	"errors"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
)

// These methods are only called in process by the daemon's controlling TTY.
// No listener, RPC metadata or client-provided flag conveys this authority.
func (s *Server) LocalReview(id string) (bridge.LocalReview, error) {
	return s.supervisor.LocalReview(id)
}

func (s *Server) ResolveLocal(r bridge.LocalReview, decision string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	if decision == "cancel_turn" && r.Parameters == "" {
		if err := s.supervisor.CancelLocal(ctx, r); err != nil {
			if errors.Is(err, bridge.ErrStaleAgentRequest) || errors.Is(err, bridge.ErrSessionNotFound) {
				return "No cancellation sent. Review the current turn again."
			}
			return "Cancellation unconfirmed. Check provider events."
		}
		return "Provider acknowledged interrupt. Check turn/completed for outcome."
	}
	d, err := s.supervisor.ResolveLocal(ctx, r, decision)
	if d.RequestID == "" && (errors.Is(err, bridge.ErrStaleAgentRequest) || errors.Is(err, bridge.ErrInvalidResponse) ||
		errors.Is(err, bridge.ErrDecisionConflict) || errors.Is(err, bridge.ErrSessionNotFound) || errors.Is(err, bridge.ErrSessionNotRunning) ||
		errors.Is(err, bridge.ErrSessionRecoveryUnavailable) || errors.Is(err, bridge.ErrRemoteResponseUnsupported)) {
		return "No new decision sent. Review the current request again."
	}
	if err != nil || d.Status == "delivery_unknown" {
		return "Delivery unconfirmed. Do not retry. Check provider events."
	}
	if d.Status == "rejected" {
		return "Stale request. No decision delivered."
	}
	if d.ProviderAcknowledged || s.supervisor.AwaitLocalReceipt(ctx, d) {
		return "Delivered. Provider acknowledged request resolution. Check turn/completed for outcome."
	}
	return "Delivered. Provider acknowledgement and outcome unconfirmed. Do not retry."
}
