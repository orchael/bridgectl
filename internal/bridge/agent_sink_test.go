package bridge

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type agentSinkProvider struct {
	testProvider
	sink func(AgentEvent) error
}

func (p *agentSinkProvider) SetAgentEventSink(_ string, sink func(AgentEvent) error) { p.sink = sink }

func TestAgentEventSinkDoesNotTakeSupervisorRegistryLock(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s := &Supervisor{store: store}
	p := &agentSinkProvider{}
	activity := new(atomic.Int64)
	s.bindAgentEventSink(p, "s", activity)
	if p.sink == nil {
		t.Fatal("event sink not bound")
	}
	s.mu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- p.sink(AgentEvent{SessionID: "s", Provider: "test", Source: "provider", Type: "turn.started"})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		s.mu.Unlock()
		t.Fatal("provider callback waited on supervisor registry lock")
	}
	s.mu.Unlock()
	if activity.Load() == 0 {
		t.Fatal("structured event did not refresh activity")
	}
}
