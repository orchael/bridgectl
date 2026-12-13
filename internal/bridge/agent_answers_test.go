package bridge

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestAgentAnswerLedgerConcurrentClaimsAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewBoltSessionStore(path)
	if err != nil {
		t.Fatal(err)
	}
	request := AgentQuestionAnswer{SessionID: "s", RequestID: "q", Revision: 1, Digest: "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef", Answers: []string{"Yes"}, IdempotencyKey: "key"}
	var wg sync.WaitGroup
	var mu sync.Mutex
	claimedCount := 0
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, claimed, err := store.ClaimAgentAnswer(request)
			if err != nil {
				t.Error(err)
				return
			}
			if claimed {
				mu.Lock()
				claimedCount++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if claimedCount != 1 {
		t.Fatalf("claimed %d times", claimedCount)
	}
	request.Answers = []string{"No"}
	if _, _, err := store.ClaimAgentAnswer(request); !errors.Is(err, ErrAnswerConflict) {
		t.Fatalf("conflict = %v", err)
	}
	request.Answers = []string{"Yes"}
	answer, _, err := store.ClaimAgentAnswer(request)
	if err != nil {
		t.Fatal(err)
	}
	answer.Status = "delivery_unknown"
	if err := store.UpdateAgentAnswer(answer); err != nil {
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
	got, found, err := store.GetAgentAnswer("s", "q")
	if err != nil || !found || got.Status != "delivery_unknown" || len(got.Answers) != 0 {
		t.Fatalf("restart = %+v %v %v", got, found, err)
	}
	got.Status, got.ProviderAcknowledged = "provider_acknowledged", true
	if err := store.UpdateAgentAnswer(got); err != nil {
		t.Fatal(err)
	}
	late := got
	late.Status, late.ProviderAcknowledged = "delivered", false
	if err := store.UpdateAgentAnswer(late); err != nil {
		t.Fatalf("late delivery = %v", err)
	}
	if current, _, err := store.GetAgentAnswer("s", "q"); err != nil || current.Status != "provider_acknowledged" {
		t.Fatalf("answer downgraded: %+v, %v", current, err)
	}
}

func TestValidateAgentAnswers(t *testing.T) {
	p := &AgentPendingRequest{Choices: []string{"One", "Two"}, MultipleChoice: true}
	if err := validateAgentAnswers(p, []string{"One", "Two"}); err != nil {
		t.Fatal(err)
	}
	for _, answers := range [][]string{{"Three"}, {"One", "One"}, {}} {
		if err := validateAgentAnswers(p, answers); err == nil {
			t.Fatalf("accepted %v", answers)
		}
	}
	p.FreeTextSupported = true
	if err := validateAgentAnswers(p, []string{"custom"}); err != nil {
		t.Fatal(err)
	}
}
