//go:build linux

package localserver

import (
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/factoryread"
)

func TestFactoryPromptAfterDispatchDeadline(t *testing.T) {
	s := factoryread.Scope{Session: "session", Prompt: "prompt", Task: "task", Turn: "turn"}
	p := bridge.AgentPrompt{SessionID: s.Session, PromptID: s.Prompt, TaskID: s.Task, TurnID: s.Turn,
		Status: "provider_acknowledged", ExecutionDeadline: time.Unix(1, 0)}
	if !matchesFactoryPrompt(p, s) {
		t.Fatal("dispatch timeout expired an acknowledged turn")
	}
	for _, status := range []string{"failed", "cancelled", "pending", "completed"} {
		p.Status = status
		if matchesFactoryPrompt(p, s) {
			t.Fatal(status)
		}
	}
	p.Status = "delivered"
	p.TurnID = "replacement"
	if matchesFactoryPrompt(p, s) {
		t.Fatal("replacement turn accepted")
	}
}
