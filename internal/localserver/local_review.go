package localserver

import (
	"context"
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
		current, err := s.supervisor.LocalReview(r.SessionID)
		if err != nil || current != r {
			return "Stale turn. No cancellation sent."
		}
		receipt, err := s.supervisor.InterruptTurnWithReceipt(ctx, r.SessionID, r.TurnID)
		if err != nil || !receipt.ProviderAccepted {
			return "Cancellation unconfirmed. Check provider events."
		}
		return "Provider acknowledged interrupt. Check turn/completed for outcome."
	}
	d, err := s.supervisor.ResolveLocal(ctx, r, decision)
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
