package bridge

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestJournalLink(t *testing.T) {
	for _, mode := range []string{"resume", "forged", "stale", "revoked", "tenant", "wrong receipt"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			s, p, e := commitFixture(t)
			attachCommit(t, s, p, 1)
			first := appendCommit(t, s, e)
			b := p.binding
			ref := linkRef{b.Session, e.EventID, first.Sequence}
			connect := func(gen uint64) (*journalLink, <-chan error) {
				x, y := net.Pipe()
				t.Cleanup(func() { _ = y.Close() })
				k := [32]byte{byte(gen), 77}
				done := make(chan error, 1)
				go func() {
					done <- s.ServeCompletionLink(ctx, x, b, gen, k, func(_ context.Context, got CompletionBinding, g uint64) bool { return got == b && g == gen })
				}()
				return &journalLink{conn: y, key: k, scope: linkScope{b.Organization, b.Installation, b.Actor, b.Subject, b.Epoch, b.Session, b.Turn, b.Task, b.Prompt, b.Run, b.After, b.ExpiresUnix, gen}, current: func(context.Context, linkScope) bool { return true }}, done
			}
			l, done := connect(2)
			switch mode {
			case "forged":
				l.key[0]++
			case "tenant":
				l.scope.Organization = b.Installation
			case "stale":
				l.scope.Generation = 1
			}
			ask := func(m linkMessage, op string) linkMessage {
				t.Helper()
				if err := l.send(ctx, "bridge", m); err != nil {
					t.Fatal(err)
				}
				r, err := l.receive(ctx, "owner")
				if err != nil || r.Op != op || r.Ref != ref {
					t.Fatal(op, err)
				}
				return r
			}
			if mode == "tenant" || mode == "stale" || mode == "forged" {
				_ = l.send(ctx, "bridge", linkMessage{Op: "open"})
				if <-done == nil {
					t.Fatal("unauthorized")
				}
				return
			}
			ask(linkMessage{Op: "open"}, "reference")
			if mode == "wrong receipt" || mode == "revoked" {
				if mode == "revoked" {
					if err := attachCommit(t, s, p, 3).Revoke(); err != nil {
						t.Fatal(err)
					}
				} else {
					ref.Sequence++
				}
				_ = l.send(ctx, "bridge", linkMessage{Op: "pending", Ref: ref})
				if <-done == nil {
					t.Fatal("invalid receipt")
				}
				return
			}
			for _, op := range []string{"result", "proof", "pending"} {
				ask(linkMessage{Op: op, Ref: ref}, op)
			}
			_ = l.conn.Close()
			if <-done == nil {
				t.Fatal("missing acceptance")
			}
			l, done = connect(3)
			ask(linkMessage{Op: "open", Ref: ref}, "reference")
			for _, op := range []string{"result", "proof", "pending"} {
				ask(linkMessage{Op: op, Ref: ref}, op)
			}
			if err := l.send(ctx, "bridge", linkMessage{Op: "accepted", Ref: ref}); err != nil {
				t.Fatal(err)
			}
			_ = l.conn.Close()
			if <-done == nil {
				t.Fatal("expected lost receipt reply")
			}
			l, done = connect(4)
			ask(linkMessage{Op: "open", Ref: ref}, "reference")
			ask(linkMessage{Op: "accepted", Ref: ref}, "accepted")
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if _, err := attachCommit(t, s, p, 5).Proof(ctx, CompletionReference(ref), 0); err == nil {
				t.Fatal("proof retained")
			}
		})
	}
}

func TestJournalRevocationAfterCancel(t *testing.T) {
	s, p, e := commitFixture(t)
	path := s.db.Path()
	b := p.binding
	attachCommit(t, s, p, 1)
	appendCommit(t, s, e)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	x, y := net.Pipe()
	defer func() { _ = y.Close() }()
	key := [32]byte{1}
	done := make(chan error, 1)
	go func() { done <- s.ServeCompletionLink(ctx, x, b, 2, key, p.Current) }()
	l := journalLink{conn: y, key: key, scope: linkScope{b.Organization, b.Installation, b.Actor, b.Subject, b.Epoch, b.Session, b.Turn, b.Task, b.Prompt, b.Run, b.After, b.ExpiresUnix, 2}, current: func(context.Context, linkScope) bool { return true }}
	if err := l.send(ctx, "bridge", linkMessage{Op: "open"}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.receive(ctx, "owner"); err != nil {
		t.Fatal(err)
	}
	cancel()
	if <-done == nil {
		t.Fatal("unexpected acceptance")
	}
	other := b
	other.Epoch = b.Installation
	if s.RevokeCompletionBinding(other) == nil {
		t.Fatal("wrong grant revoked")
	}
	if err := s.RevokeCompletionBinding(b); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openCommitDB(t, path)
	if _, err := s.OpenCompletionStream(t.Context(), b, 3, p); err == nil {
		t.Fatal("resurrected grant")
	}
}
