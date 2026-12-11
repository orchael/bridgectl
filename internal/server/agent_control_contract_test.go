package server

import (
	"encoding/json"
	"os"
	"testing"

	"strconv"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestAgentControlV1ContractFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/agent-control-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		target proto.Message
	}{
		{"prompt", &bridgev1.AgentPromptState{}},
		{"terminalInterrupt", &bridgev1.InterruptTurnResponse{}},
		{"turnResult", &bridgev1.AgentTurnResult{}},
		{"pending", &bridgev1.GetAgentPendingRequestResponse{}},
		{"events", &bridgev1.GetAgentEventsResponse{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := protojson.Unmarshal(fixture[tc.name], tc.target); err != nil {
				t.Fatal(err)
			}
		})
	}
	var events struct {
		Events []struct {
			Sequence string `json:"sequence"`
		} `json:"events"`
		NextSequence string `json:"nextSequence"`
	}
	if err := json.Unmarshal(fixture["events"], &events); err != nil {
		t.Fatal(err)
	}
	if len(events.Events) == 0 || events.NextSequence != events.Events[len(events.Events)-1].Sequence {
		t.Fatalf("replay cursor %s must equal last returned event sequence", events.NextSequence)
	}
	if _, err := strconv.ParseUint(events.NextSequence, 10, 64); err != nil {
		t.Fatal(err)
	}
}
