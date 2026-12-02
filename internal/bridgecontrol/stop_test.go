package bridgecontrol

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestStopDurableClaimAndScope(t *testing.T) {
	org, inst := uuid.NewString(), uuid.NewString()
	calls := 0
	cfg := Config{Credential: "test", CommandPath: t.TempDir(), StopFunc: func(_ context.Context, req StopRequest) error { calls++; return errors.New("uncertain") }}
	request := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(15 * time.Second)}
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	wrong := request
	wrong.InstallationID = uuid.NewString()
	if r := c.executeStop(context.Background(), wrong); r.Code != "wrong_installation" || calls != 0 {
		t.Fatalf("wrong installation: %+v, calls %d", r, calls)
	}
	if r := c.executeStop(context.Background(), request); r.Status != "unknown" || calls != 1 {
		t.Fatalf("first: %+v, calls %d", r, calls)
	}
	c = New(cfg)
	c.organizationID, c.installationID = org, inst
	if r := c.executeStop(context.Background(), request); r.Status != "unknown" || calls != 1 {
		t.Fatalf("restart replay: %+v, calls %d", r, calls)
	}
	changed := request
	changed.SessionID = uuid.NewString()
	if r := c.executeStop(context.Background(), changed); r.Code != "idempotency_conflict" || calls != 1 {
		t.Fatalf("changed replay: %+v, calls %d", r, calls)
	}
}

func TestStopAcceptedAndExpired(t *testing.T) {
	org, inst := uuid.NewString(), uuid.NewString()
	calls := 0
	c := New(Config{Credential: "test", CommandPath: t.TempDir(), StopFunc: func(context.Context, StopRequest) error { calls++; return nil }})
	c.organizationID, c.installationID = org, inst
	p := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(time.Second)}
	if r := c.executeStop(context.Background(), p); r.Status != "accepted" {
		t.Fatalf("accepted: %+v", r)
	}
	if r := c.executeStop(context.Background(), p); r.Status != "accepted" || calls != 1 {
		t.Fatalf("replay: %+v, calls %d", r, calls)
	}
	p.ID = uuid.NewString()
	p.ExpiresAt = time.Now().Add(-time.Second)
	if r := c.executeStop(context.Background(), p); r.Code != "expired" || calls != 1 {
		t.Fatalf("expired: %+v, calls %d", r, calls)
	}
}

func TestStopCanClaimWhenOrdinaryLedgerIsFull(t *testing.T) {
	org, inst := uuid.NewString(), uuid.NewString()
	path := t.TempDir()
	for i := 0; i < 10000; i++ {
		name := filepath.Join(path, uuid.NewString()+".json")
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	cfg := Config{Credential: "test", CommandPath: path, StopFunc: func(context.Context, StopRequest) error { calls++; return nil }}
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	request := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(20 * time.Second)}
	if result := c.executeStop(context.Background(), request); result.Status != "accepted" || calls != 1 {
		t.Fatalf("full-ledger stop: %+v calls=%d", result, calls)
	}
	c = New(cfg)
	c.organizationID, c.installationID = org, inst
	if result := c.executeStop(context.Background(), request); result.Status != "accepted" || calls != 1 {
		t.Fatalf("replayed stop: %+v calls=%d", result, calls)
	}
}
