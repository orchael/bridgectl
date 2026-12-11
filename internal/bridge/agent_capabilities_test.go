package bridge

import (
	"path/filepath"
	"testing"
)

type capabilityTestProvider struct {
	testProvider
	caps AgentControlCapabilities
}

func (p *capabilityTestProvider) AgentControlCapabilities(string) AgentControlCapabilities {
	return p.caps
}

func TestAgentControlCapabilitiesFailClosed(t *testing.T) {
	store, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, tc := range []struct {
		name      string
		provider  Provider
		state     SessionState
		recovered bool
		want      bool
	}{
		{"terminal", &testProvider{}, SessionStateRunning, false, false},
		{"structured", &capabilityTestProvider{caps: AgentControlCapabilities{ControlLevel: "partial", StructuredPromptSupported: true}}, SessionStateRunning, false, true},
		{"recovered", &capabilityTestProvider{caps: AgentControlCapabilities{ControlLevel: "partial", StructuredPromptSupported: true}}, SessionStateRunning, true, false},
		{"stopped", &capabilityTestProvider{caps: AgentControlCapabilities{ControlLevel: "partial", StructuredPromptSupported: true}}, SessionStateStopped, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Supervisor{store: store, sessions: map[string]*managedSession{"s": {provider: tc.provider, recovered: tc.recovered, info: SessionInfo{State: tc.state}}}}
			got, err := s.GetAgentControlCapabilities("s")
			if err != nil || got.ProtocolVersion != AgentControlProtocolVersion || got.StructuredPromptSupported != tc.want {
				t.Fatalf("caps=%+v err=%v", got, err)
			}
			if !tc.want && got.ControlLevel != "observation_only" {
				t.Fatalf("unsupported mode advertised %q", got.ControlLevel)
			}
		})
	}
}
