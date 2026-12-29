package bridge

import (
	"context"
	"strings"
	"testing"
)

type consoleProbe struct {
	*agentControlProbe
	review LocalReview
}

func (p *consoleProbe) LocalReview(string) (LocalReview, error) { return p.review, nil }
func (p *consoleProbe) ResolveLocal(_ context.Context, _ LocalReview, _ string) error {
	p.decisions++
	return p.decisionErr
}

func TestConsoleLedger(t *testing.T) {
	for _, fail := range []bool{false, true} {
		s, store, base := newAgentControlTestSupervisor(t)
		r := LocalReview{SessionID: "s", TaskID: "task", PromptID: "prompt", TurnID: "turn", RequestID: "r", Revision: 1, Digest: strings.Repeat("a", 64), Parameters: "{}"}
		ms := s.sessions["s"]
		ms.provider = &consoleProbe{base, r}
		ms.info.ActiveWriterClientID = "other"
		if _, err := s.LocalReview("s"); err == nil {
			t.Fatal("writer conflict ignored")
		}
		ms.info.ActiveWriterClientID = ""
		if fail {
			base.decisionErr = ErrProviderDeliveryUnknown
		}
		if _, err := s.DecideAgentApproval(t.Context(), AgentApprovalDecision{SessionID: "s", RequestID: "r", Revision: 1, Digest: r.Digest, Decision: "approve_once", IdempotencyKey: "remote"}); err == nil {
			t.Fatal("remote approval")
		}
		d, err := s.ResolveLocal(t.Context(), r, "approve_once")
		if err != nil || d.ProviderAcknowledged || fail && d.Status != "delivery_unknown" || !fail && d.Status != "delivered" {
			t.Fatal(d.Status, err)
		}
		if _, err := s.ResolveLocal(t.Context(), r, "approve_once"); err == nil || base.decisions != 1 {
			t.Fatal("decision replayed")
		}
		if _, err := s.AppendAgentEvent(AgentEvent{SessionID: "s", Provider: "codex", Source: "provider", Type: "response.acknowledged", RequestID: "r", TurnID: "turn"}); err != nil {
			t.Fatal(err)
		}
		got, found, err := store.GetAgentDecision("s", "r")
		if err != nil || !found || !got.ProviderAcknowledged || !s.AwaitLocalReceipt(t.Context(), d) {
			t.Fatal("acknowledgement lost")
		}
	}
}
