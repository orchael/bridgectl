//go:build linux

package localserver

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/factoryread"
	bolt "go.etcd.io/bbolt"
)

func TestDevBrokerProtocolRejectsClaimAndSubstitution(t *testing.T) {
	ctx := context.Background()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "claims"), 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	s := factoryread.Scope{Organization: "org", Installation: "dev", Session: "session", Project: "project", Provider: "codex",
		CWD: "/fixture", Task: "task", Prompt: "prompt", Turn: "turn", Lease: "lease", SessionGeneration: "gen", ControlGeneration: 1}
	op := factoryread.Operation{Kind: "dev_status"}
	plan, err := factoryread.Compile(op)
	if err != nil {
		t.Fatal(err)
	}
	p := factoryread.Policy{Scope: s, Version: 1, From: time.Now().Add(-time.Minute), Until: time.Now().Add(time.Minute), Operations: []factoryread.Operation{op}}
	r := factoryread.Request{Session: s.Session, Task: s.Task, Prompt: s.Prompt, Turn: s.Turn, Lease: s.Lease, PolicyVersion: 1, ID: "request", Revision: 1, Digest: plan.Digest(), Operation: op}
	b, err := factoryread.BindDevStatus(db, factoryread.DevGrant{Policy: p, Request: r, Review: "review", Owner: "owner"},
		func(_ context.Context, _ factoryread.DevGrant, f func() error) error { return f() })
	if err != nil {
		t.Fatal(err)
	}
	q := brokerRequest{Method: "Discover", Organization: s.Organization, Installation: s.Installation, Session: s.Session}
	out, err := devReply(ctx, b, q)
	if err != nil || out.Policy == nil {
		t.Fatal("missing policy")
	}
	q.Method = "Current"
	q.Policy = out.Policy
	if _, err := devReply(ctx, b, q); err != nil {
		t.Fatal(err)
	}
	q.Method = "Claim"
	q.Request = &r
	q.Plan = &plan
	if _, err := devReply(ctx, b, q); err == nil {
		t.Fatal("credential claim allowed")
	}
	q.Method = "ExecuteDevStatus"
	r.ID = "other"
	if _, err := devReply(ctx, b, q); err == nil {
		t.Fatal("substitution allowed")
	}
	if err := b.Revoke(); err != nil {
		t.Fatal(err)
	}
	r.ID = "request"
	if _, err := devReply(ctx, b, q); err == nil {
		t.Fatal("revocation ignored")
	}
}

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
