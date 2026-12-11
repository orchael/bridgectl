package bridge

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestAgentDecisionLedgerConcurrentClaimsAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	request := AgentApprovalDecision{SessionID: "s", RequestID: "request", Revision: 1, Digest: "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef", Decision: "approve_once", IdempotencyKey: "key"}
	var wg sync.WaitGroup
	var accepted, duplicates int
	var mu sync.Mutex
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, claimed, err := store.ClaimAgentDecision(request)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			if claimed {
				accepted++
			} else {
				duplicates++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if accepted != 1 || duplicates != 15 {
		t.Fatalf("accepted=%d duplicates=%d", accepted, duplicates)
	}
	request.Decision = "reject"
	if _, _, err := store.ClaimAgentDecision(request); !errors.Is(err, ErrDecisionConflict) {
		t.Fatalf("conflict = %v", err)
	}
	request.Decision = "approve_once"
	decision, _, _ := store.ClaimAgentDecision(request)
	decision.Status = "delivery_unknown"
	if err := store.UpdateAgentDecision(decision); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	got, found, err := store.GetAgentDecision("s", "request")
	if err != nil || !found || got.Status != "delivery_unknown" {
		t.Fatalf("restart = %+v %v %v", got, found, err)
	}
	got.Status, got.ProviderAcknowledged = "provider_acknowledged", true
	if err := store.UpdateAgentDecision(got); err != nil {
		t.Fatal(err)
	}
	late := got
	late.Status, late.ProviderAcknowledged = "delivered", false
	if err := store.UpdateAgentDecision(late); err != nil {
		t.Fatalf("late delivery = %v", err)
	}
	if current, _, err := store.GetAgentDecision("s", "request"); err != nil || current.Status != "provider_acknowledged" {
		t.Fatalf("decision downgraded: %+v, %v", current, err)
	}
}
