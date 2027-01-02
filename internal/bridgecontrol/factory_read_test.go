package bridgecontrol

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/factoryread"
)

type denyClaim struct{}

func (denyClaim) Current(context.Context, factoryread.Scope, uint64) bool { return true }
func (denyClaim) Claim(context.Context, factoryread.Scope, factoryread.Request, factoryread.Plan) (string, bool) {
	return "", false
}

func TestFactoryReadControlBoundary(t *testing.T) {
	ctx := context.Background()
	session, org, install := uuid.NewString(), uuid.NewString(), uuid.NewString()
	s := factoryread.Scope{Organization: org, Installation: install, Session: session, Provider: "codex", Project: "dev", CWD: "/workspace/example", SessionGeneration: "g", ControlGeneration: 1, Prompt: uuid.NewString(), Task: "t", Turn: "turn", Lease: uuid.NewString()}
	op := factoryread.Operation{Kind: "pr_view", Repository: "orchael/crew", Argument: "56"}
	executor, err := factoryread.New(factoryread.Policy{Version: 1, Scope: s, Operations: []factoryread.Operation{op}, From: time.Now().Add(-time.Minute), Until: time.Now().Add(time.Minute)}, denyClaim{})
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{organizationID: org, installationID: install, cfg: Config{CommandPath: t.TempDir()}}
	w := agentReadRequest{ID: uuid.NewString(), Deadline: time.Now().Add(5 * time.Second), Method: "Discover", Params: json.RawMessage(`{"sessionId":"` + session + `"}`)}
	if c.factoryRead(ctx, w).Code != "unsupported" {
		t.Fatal("default enabled")
	}
	c.cfg.FactoryRead = func(context.Context, string, string, string) *factoryread.Executor { return executor }
	if c.factoryRead(ctx, w).Code != "" {
		t.Fatal("discovery denied")
	}
	c.organizationID = uuid.NewString()
	if c.factoryRead(ctx, w).Code != "escalate" {
		t.Fatal("cross tenant discovery")
	}
	c.organizationID = org
	plan, _ := factoryread.Compile(op)
	w.Method = "Execute"
	w.Params, _ = json.Marshal(factoryread.Request{Session: session, Task: s.Task, Prompt: s.Prompt, Turn: s.Turn, Lease: s.Lease, PolicyVersion: 1, ID: w.ID, Revision: 1, Digest: plan.Digest(), Operation: op})
	if c.factoryRead(ctx, w).Code != "escalate" {
		t.Fatal("missing owner claim")
	}
	w.Params = append(w.Params[:len(w.Params)-1], []byte(`,"command":"id"}`)...)
	if c.factoryRead(ctx, w).Code != "invalid_request" {
		t.Fatal("shell field accepted")
	}
}
