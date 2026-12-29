package localserver

import (
	"strings"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestConsolePreDispatchRejection(t *testing.T) {
	s := &Server{supervisor: &bridge.Supervisor{}}
	r := bridge.LocalReview{SessionID: "absent", Parameters: "{}"}
	if msg := s.ResolveLocal(r, "approve_once"); !strings.Contains(msg, "No new decision sent") {
		t.Fatal(msg)
	}
	r.Parameters = ""
	if msg := s.ResolveLocal(r, "cancel_turn"); !strings.Contains(msg, "No cancellation sent") {
		t.Fatal(msg)
	}
}
