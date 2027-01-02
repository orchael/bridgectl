package factoryread

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

type dispatchOnly struct {
	*testAuthority
	reply Result
	err   error
}

func (a dispatchOnly) Dispatch(context.Context, Scope, Request, Plan) (Result, error) {
	return a.reply, a.err
}

func TestNoLocalFallbackOnBrokerFailure(t *testing.T) {
	e, r, a := fixture(t, Operation{Kind: "dev_status"})
	e.transport = testTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("daemon attempted HTTP")
		return nil, ErrDenied
	})
	plan, _ := Compile(r.Operation)
	good := Result{Plan: plan, Status: 204}
	for _, tc := range []dispatchOnly{
		{a, good, ErrDenied},
		{a, Result{Status: 204}, nil},
		{a, Result{Plan: plan, Status: 204, SHA: "unexpected"}, nil},
		{a, Result{Plan: plan, Status: 302}, nil},
	} {
		e.authority = tc
		if _, err := e.Run(context.Background(), "org", "desktop", r); err == nil {
			t.Fatal("accepted invalid reply")
		}
	}
	e.authority = dispatchOnly{a, good, nil}
	if got, err := e.Run(context.Background(), "org", "desktop", r); err != nil || got.Status != 204 || a.used.Load() {
		t.Fatal("unexpected dispatch or claim")
	}
}

func TestDevGrantRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "grants")
	open := func() *bolt.DB {
		db, err := bolt.Open(path, 0600, nil)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	e, r, _ := fixture(t, Operation{Kind: "dev_status"})
	g := DevGrant{e.policy, r, "review", "owner"}
	ctx := context.Background()
	allowed := false
	hold := func(_ context.Context, _ DevGrant, f func() error) error {
		if !allowed {
			return ErrDenied
		}
		return f()
	}
	calls := 0
	bind := func() *DevBroker {
		b, err := BindDevStatus(db, g, hold)
		if err != nil {
			t.Fatal(err)
		}
		b.executor.transport = testTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if len(req.Header) != 0 || req.Method != "HEAD" || req.URL.String() != "https://desktops.orchael.dev/" {
				t.Fatal("unexpected request")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		return b
	}
	b := bind()
	deny := func(b *DevBroker, org string, r Request) {
		if _, err := b.Run(ctx, org, "desktop", r); err == nil {
			t.Fatal("admitted")
		}
	}
	deny(b, "org", r)
	allowed = true
	deny(b, "other", r)
	other := r
	other.ID = "other"
	deny(b, "org", other)
	if _, err := b.Run(ctx, "org", "desktop", r); err != nil {
		t.Fatal(err)
	}
	g.Request = other
	if err := bind().Revoke(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer func() { _ = db.Close() }()
	deny(bind(), "org", other)
	g.Request = r
	deny(bind(), "org", r)
	if calls != 1 {
		t.Fatal(calls)
	}
	g.Policy.Until = g.Policy.From.Add(6 * time.Minute)
	if _, err := BindDevStatus(db, g, hold); err == nil {
		t.Fatal("long grant")
	}
}
