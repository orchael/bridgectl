package bridgecontrol

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestInteractionReceiptSurvivesReconnectWithoutResending(t *testing.T) {
	calls := 0
	var late bool
	org, install, session := uuid.NewString(), uuid.NewString(), uuid.NewString()
	healthy := true
	cfg := Config{CommandPath: t.TempDir(), Credential: "test-credential", JournalReady: func() bool { return healthy },
		AgentReadFunc:   func(context.Context, string, json.RawMessage) (json.RawMessage, string) { return nil, "unsupported" },
		AgentPromptFunc: func(context.Context, json.RawMessage) (json.RawMessage, string) { return nil, "unsupported" },
		AgentInteractionFunc: func(ctx context.Context, method string, raw json.RawMessage) (json.RawMessage, string) {
			calls++
			if method != "DecideAgentApproval" || ctx.Err() != nil {
				t.Fatalf("invalid dispatch: %s %v", method, ctx.Err())
			}
			return nil, "unavailable"
		},
		AgentInteractionEvidenceFunc: func(method, session, request string, revision uint64, digest, key, effect string) (json.RawMessage, string) {
			if method != "DecideAgentApproval" || request != "request-1" || revision != 2 || digest != strings.Repeat("a", 64) || key == "" || effect != "approve_once" {
				t.Fatalf("receipt lost exact binding")
			}
			if !late {
				return nil, "not_found"
			}
			return json.RawMessage(`{"status":"provider_acknowledged","providerAcknowledged":true}`), ""
		},
	}
	c := New(cfg)
	defer c.stopStartWorkers()
	c.organizationID, c.installationID = org, install
	if !c.canInteract() {
		t.Fatal("complete durable configuration did not advertise interaction support")
	}
	key := uuid.NewString()
	params, _ := json.Marshal(map[string]string{"sessionId": session, "taskId": "task-1", "promptId": uuid.NewString(),
		"turnId": "turn-1", "requestId": "request-1", "revision": "2", "digest": strings.Repeat("a", 64), "idempotencyKey": key, "decision": "approve_once"})
	req := agentReadRequest{ID: uuid.NewString(), Method: "DecideAgentApproval", Deadline: time.Now().Add(5 * time.Second), Params: params}
	healthy = false
	if c.canPrompt() || c.canInteract() || c.agentInteraction(context.Background(), req).Code == "" || calls != 0 {
		t.Fatal("unhealthy journal permitted an interaction")
	}
	healthy = true
	if reply := c.agentInteraction(context.Background(), req); reply.Code != "" || !strings.Contains(string(reply.Result), "delivery_unknown") || calls != 1 {
		t.Fatalf("first dispatch: %+v calls=%d", reply, calls)
	}
	cfg.Credential = "rotated-test-credential"
	reconnected := New(cfg)
	defer reconnected.stopStartWorkers()
	reconnected.organizationID, reconnected.installationID = org, install
	if reply := reconnected.agentInteraction(context.Background(), req); reply.Code != "" || calls != 1 {
		t.Fatalf("duplicate after reconnect: %+v calls=%d", reply, calls)
	}
	equivalent := req
	var fields map[string]string
	if err := json.Unmarshal(params, &fields); err != nil {
		t.Fatal(err)
	}
	// Reverse the original (sorted) field order and use equivalent escaping.
	equivalent.Params = json.RawMessage(`{"turnId":"turn-1","taskId":"task-\u0031","sessionId":"` + fields["sessionId"] + `","revision":"2","requestId":"request-1","promptId":"` + fields["promptId"] + `","idempotencyKey":"` + key + `","digest":"` + fields["digest"] + `","decision":"approve_once"}`)
	if reply := reconnected.agentInteraction(context.Background(), equivalent); reply.Code != "" || calls != 1 {
		t.Fatalf("equivalent duplicate: %+v calls=%d", reply, calls)
	}
	changed := req
	changed.Params = json.RawMessage(strings.Replace(string(req.Params), "approve_once", "reject", 1))
	if reply := reconnected.agentInteraction(context.Background(), changed); reply.Code != "idempotency_conflict" || calls != 1 {
		t.Fatalf("conflicting duplicate: %+v calls=%d", reply, calls)
	}
	// Existing version-zero records retain the complete validated binding
	// and effect, so rotation can replay them without re-dispatching.
	path := filepath.Join(reconnected.interactionDir(), req.ID+".json")
	rawRecord, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var legacy interactionRecord
	if err := json.Unmarshal(rawRecord, &legacy); err != nil {
		t.Fatal(err)
	}
	legacy.FingerprintVersion = 0
	legacy.Fingerprint = strings.Repeat("b", 64)
	if err := writeCommandRecord(path, legacy, false); err != nil {
		t.Fatal(err)
	}
	if reply := reconnected.agentInteraction(context.Background(), equivalent); reply.Code != "" || calls != 1 {
		t.Fatalf("legacy record after rotation: %+v calls=%d", reply, calls)
	}
	if reply := reconnected.agentInteraction(context.Background(), changed); reply.Code != "idempotency_conflict" || calls != 1 {
		t.Fatalf("legacy conflicting effect: %+v calls=%d", reply, calls)
	}
	late = true
	read, _ := json.Marshal(map[string]string{"interactionId": req.ID, "taskId": "task-1", "sessionId": session})
	if raw, code := reconnected.readInteractionReceipt(read); code != "" || !strings.Contains(string(raw), `"providerAcknowledged":true`) || calls != 1 {
		t.Fatalf("late native receipt: %s %s calls=%d", code, raw, calls)
	}
	read, _ = json.Marshal(map[string]string{"interactionId": req.ID, "taskId": "other-task", "sessionId": session})
	if _, code := reconnected.readInteractionReceipt(read); code != "not_found" {
		t.Fatalf("cross-task receipt: %s", code)
	}
	read, _ = json.Marshal(map[string]string{"interactionId": req.ID, "taskId": "task-1", "sessionId": session})
	reconnected.installationID = uuid.NewString()
	if _, code := reconnected.readInteractionReceipt(read); code != "not_found" {
		t.Fatalf("cross-installation receipt: %s", code)
	}
	req.Deadline = time.Now().Add(-time.Second)
	if reply := reconnected.agentInteraction(context.Background(), req); reply.Code != "deadline_exceeded" || calls != 1 {
		t.Fatalf("expired dispatch: %+v calls=%d", reply, calls)
	}
}
