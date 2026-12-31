package factoryread

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type testAuthority struct {
	current bool
	used    atomic.Bool
}

func (a *testAuthority) Current(context.Context, Scope, uint64) bool { return a.current }
func (a *testAuthority) Claim(context.Context, Scope, Request, Plan) (string, bool) {
	return "test-only", a.used.CompareAndSwap(false, true)
}

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func fixture(t *testing.T, op Operation) (*Executor, Request, *testAuthority) {
	t.Helper()
	s := Scope{Organization: "org", Installation: "desktop", Project: "dev", Provider: "codex", CWD: "/workspace/repo", Session: "session", Task: "task", Prompt: "prompt", Turn: "turn", Lease: "lease", SessionGeneration: "gen", ControlGeneration: 1}
	a := &testAuthority{current: true}
	p := Policy{Scope: s, Version: 1, From: time.Now().Add(-time.Minute), Until: time.Now().Add(time.Minute), Operations: []Operation{op}}
	e, err := New(p, a)
	if err != nil {
		t.Fatal(err)
	}
	plan, _ := Compile(op)
	return e, Request{s.Session, s.Task, s.Prompt, s.Turn, s.Lease, 1, "id", 1, plan.Digest(), op}, a
}

func TestFactoryReads(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		op       Operation
		response string
	}{
		{Operation{"pr_view", "orchael/crew", "56"}, `{"number":56,"state":"open","body":"sensitive"}`},
		{Operation{"pr_view", "orchael/crew", "49"}, `{"number":49,"state":"closed"}`},
		{Operation{"pr_view", "orchael/crew", "50"}, `{"number":50,"state":"open"}`},
		{Operation{"pr_list", "orchael/desktops", ""}, `[]`},
		{Operation{"ref", "orchael/bridge", "heads/main"}, `{"ref":"refs/heads/main","object":{"sha":"` + sha + `"}}`},
		{Operation{"ref", "orchael/bridgectl", "tags/v1.14.3"}, `{"ref":"refs/tags/v1.14.3","object":{"sha":"` + sha + `"}}`},
		{Operation{"commit_lookup", "orchael/bridge", sha}, `{"sha":"` + sha + `"}`},
		{Operation{Kind: "dev_status"}, "sensitive"},
	} {
		e, r, _ := fixture(t, tc.op)
		calls := 0
		e.transport = testTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if (req.Header.Get("Authorization") != "") != (req.URL.Host == "api.github.com") || req.URL.Scheme != "https" {
				t.Fatal("wrong credential scope")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(tc.response))}, nil
		})
		ctx := context.Background()
		d, ok := e.Discover(ctx, "org", "desktop", "session")
		if !ok {
			t.Fatal("missing discovery")
		}
		d.Operations[0].Kind = "push"
		out, err := e.Run(ctx, "org", "desktop", r)
		raw, _ := json.Marshal(out)
		if err != nil || strings.Contains(string(raw), "sensitive") || strings.Contains(string(raw), "test-only") {
			t.Fatal("read or redaction failed", tc.op.Kind)
		}
		if _, err = e.Run(ctx, "org", "desktop", r); err == nil || calls != 1 {
			t.Fatal("replay")
		}
	}
}

func TestFactoryDenials(t *testing.T) {
	for _, op := range []Operation{
		{"ref", "orchael/crew", "heads/main;id"}, {"ref", "orchael/crew", "heads/$(id)"}, {"pr_view", "orchael/crew", "56>file"},
		{"pr_list", "orchael/crew@evil.invalid", ""}, {"dev_status", "", "https://evil.invalid"}, {"pr_list", "orchael/repo", "--token=x"},
		{"push", "orchael/crew", "heads/main"}, {"ref", "orchael/../secrets", "heads/main"}, {"shell", "orchael/crew", "gh pr list"},
	} {
		if _, err := Compile(op); err == nil {
			t.Fatal("accepted unsafe plan")
		}
	}
	for _, kind := range []string{"tenant", "installation", "session", "lease", "digest", "repo", "expired", "revoked", "changed", "redirect"} {
		e, r, a := fixture(t, Operation{"pr_list", "orchael/crew", ""})
		calls := 0
		e.transport = testTransport(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 302, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		org, inst := "org", "desktop"
		switch kind {
		case "tenant":
			org = "foreign"
		case "installation":
			inst = "other"
		case "session":
			r.Session = "other"
		case "lease":
			r.Lease = "changed"
		case "digest":
			r.Digest = "changed"
		case "repo":
			r.Operation.Repository = "orchael/bridge"
			p, _ := Compile(r.Operation)
			r.Digest = p.Digest()
		case "expired":
			e.policy.Until = time.Now()
		case "revoked":
			e.Revoke()
		case "changed":
			a.current = false
		}
		if _, err := e.Run(context.Background(), org, inst, r); err == nil || (kind != "redirect" && calls != 0) || (kind == "redirect" && calls != 1) {
			t.Fatal(kind)
		}
	}
}

func TestCancelledFactoryRead(t *testing.T) {
	e, r, _ := fixture(t, Operation{Kind: "dev_status"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := e.Discover(ctx, "org", "desktop", r.Session); ok {
		t.Fatal("cancelled discovery")
	}
	if _, err := e.Run(ctx, "org", "desktop", r); err != ErrDenied {
		t.Fatal("cancelled read")
	}
}

func TestControllerRace(t *testing.T) {
	e, r, _ := fixture(t, Operation{Kind: "dev_status"})
	var calls atomic.Int32
	e.transport = testTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = e.Run(context.Background(), "org", "desktop", r) }()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("duplicate dispatch")
	}
}
