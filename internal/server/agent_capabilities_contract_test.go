package server

import (
	"os"
	"testing"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

// Bridge #93 may use this fixture to verify capability negotiation. It is a
// wire contract test, not proof that Bridge has implemented its consumer.
func TestAgentCapabilitiesJSONContract(t *testing.T) {
	raw, err := os.ReadFile("testdata/agent-capabilities-codex-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var response bridgev1.GetAgentCapabilitiesResponse
	if err := protojson.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	c := response.GetCapabilities()
	if c.GetProtocolVersion() != "1.0" || c.GetControlLevel() != "partial" || !c.GetStructuredPromptSupported() || !c.GetTurnInterruptionSupported() || c.GetEventReplaySupported() || c.GetSessionResumeSupported() || c.GetStructuredMessagesSupported() {
		t.Fatalf("misleading capability contract: %+v", c)
	}
}
