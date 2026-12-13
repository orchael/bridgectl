package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

type terminalCapabilityProbe struct{ testProvider }

func (*terminalCapabilityProbe) AgentControlCapabilities(string) AgentControlCapabilities {
	return AgentControlCapabilities{ControlLevel: "partial", StructuredPromptSupported: true, TurnInterruptionSupported: true}
}
func (*terminalCapabilityProbe) TerminalControlEnabled(string) bool { return true }
func (*terminalCapabilityProbe) ObserveTerminal(TerminalSnapshot) TerminalObservation {
	return TerminalObservation{}
}
func (*terminalCapabilityProbe) TerminalInterruptSequence(string) []byte { return []byte{0x1b} }

func TestTerminalCapabilitiesNeedDurablePromptLedger(t *testing.T) {
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = read.Close() }()
	defer func() { _ = write.Close() }()
	s := &Supervisor{sessions: map[string]*managedSession{"s": {provider: &terminalCapabilityProbe{}, ptmx: write,
		info: SessionInfo{State: SessionStateRunning}}}}
	got, err := s.GetAgentControlCapabilities("s")
	if err != nil || got.StructuredPromptSupported || got.TurnInterruptionSupported || got.ControlLevel != "observation_only" {
		t.Fatalf("unsupported control was advertised: %+v, %v", got, err)
	}
}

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
