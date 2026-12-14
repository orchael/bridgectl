package bridgecontrol

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestAgentReadDeadlineAndAllowlist(t *testing.T) {
	called := 0
	c := &Client{cfg: Config{AgentReadFunc: func(ctx context.Context, method string, payload json.RawMessage) (json.RawMessage, string) {
		called++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("dispatch has no deadline")
		}
		return json.RawMessage(`{"sessionId":"s1","promptId":"p1","status":"delivery_unknown"}`), ""
	}}}
	request := agentReadRequest{
		ID: "5b644704-ae03-4d26-9bc2-d2335d52550c", Method: "GetAgentPrompt",
		Deadline: time.Now().Add(-time.Second), Params: json.RawMessage(`{"sessionId":"s1","promptId":"p1"}`),
	}
	if reply := c.agentRead(context.Background(), request); reply.Code != "deadline_exceeded" || called != 0 {
		t.Fatalf("expired dispatch: %+v, calls=%d", reply, called)
	}
	request.Deadline = time.Now().Add(time.Second)
	request.Method = "SendAgentPrompt"
	if reply := c.agentRead(context.Background(), request); reply.Code != "unsupported" || called != 0 {
		t.Fatalf("mutation dispatch: %+v, calls=%d", reply, called)
	}
	request.Method = "GetAgentPrompt"
	if reply := c.agentRead(context.Background(), request); reply.Code != "" || len(reply.Result) == 0 ||
		reply.ID != request.ID || reply.Method != request.Method || called != 1 {
		t.Fatalf("correlated dispatch: %+v, calls=%d", reply, called)
	}
}
