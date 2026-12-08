package bridgecontrol

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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

func TestStopRejectsWrongTenantAndUnsupported(t *testing.T) {
	org, inst := uuid.NewString(), uuid.NewString()
	request := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(time.Second)}
	calls := 0
	c := New(Config{Credential: "test", CommandPath: t.TempDir(), StopFunc: func(context.Context, StopRequest) error { calls++; return nil }})
	c.organizationID, c.installationID = org, inst
	other := request
	other.OrganizationID = uuid.NewString()
	if r := c.executeStop(context.Background(), other); r.Status != "rejected" || r.Code != "wrong_installation" {
		t.Fatalf("cross tenant: %+v", r)
	}
	c.cfg.StopFunc = nil
	if r := c.executeStop(context.Background(), request); r.Status != "rejected" || r.Code != "unsupported" {
		t.Fatalf("unsupported: %+v", r)
	}
	if calls != 0 {
		t.Fatalf("dispatched %d unauthorized stops", calls)
	}
}

func TestStopCapabilityRequiresHandlerAndWritableLedger(t *testing.T) {
	path := t.TempDir()
	stop := func(context.Context, StopRequest) error { return nil }
	for _, tc := range []struct {
		name string
		cfg  Config
		want bool
	}{
		{"ready", Config{StopFunc: stop, CommandPath: filepath.Join(path, "ledger")}, true},
		{"no handler", Config{CommandPath: path}, false},
		{"no ledger", Config{StopFunc: stop}, false},
		{"unwritable ledger", Config{StopFunc: stop, CommandPath: filepath.Join(path, "file")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unwritable ledger" {
				if err := os.WriteFile(tc.cfg.CommandPath, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got := New(tc.cfg).canStop(); got != tc.want {
				t.Fatalf("canStop = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStopCapabilityProvisionsNestedLedger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "control", "commands")
	c := New(Config{CommandPath: path, StopFunc: func(context.Context, StopRequest) error { return nil }})
	if !c.canStop() {
		t.Fatal("durable ledger could not be provisioned")
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		t.Fatalf("ledger directory: %v, %v", info, err)
	}
}

func TestStopExplicitRPCRejectionAndUnknownDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, wantStatus, wantCode string
		err                        error
	}{
		{"missing", "rejected", "session_unavailable", status.Error(codes.NotFound, "missing")},
		{"denied", "rejected", "permission_denied", status.Error(codes.PermissionDenied, "denied")},
		{"limited", "rejected", "resource_limit", status.Error(codes.ResourceExhausted, "limited")},
		{"unavailable", "rejected", "server_or_provider_unavailable", status.Error(codes.Unavailable, "unavailable")},
		{"deadline", "unknown", "delivery_unknown", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			org, inst := uuid.NewString(), uuid.NewString()
			calls := 0
			cfg := Config{Credential: "test", CommandPath: t.TempDir(), StopFunc: func(context.Context, StopRequest) error { calls++; return tc.err }}
			request := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(10 * time.Second)}
			c := New(cfg)
			c.organizationID, c.installationID = org, inst
			if r := c.executeStop(context.Background(), request); r.Status != tc.wantStatus || r.Code != tc.wantCode {
				t.Fatalf("first stop: %+v", r)
			}
			c = New(cfg)
			c.organizationID, c.installationID = org, inst
			if r := c.executeStop(context.Background(), request); r.Status != tc.wantStatus || r.Code != tc.wantCode || calls != 1 {
				t.Fatalf("replayed stop: %+v, calls %d", r, calls)
			}
		})
	}
}

func TestStopDuplicateDuringDispatchAndAfterReconnect(t *testing.T) {
	org, inst := uuid.NewString(), uuid.NewString()
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	cfg := Config{Credential: "test", CommandPath: t.TempDir(), StopFunc: func(context.Context, StopRequest) error {
		calls.Add(1)
		close(entered)
		<-release
		return nil
	}}
	request := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(10 * time.Second)}
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	first := make(chan CommandResult, 1)
	go func() { first <- c.executeStop(context.Background(), request) }()
	<-entered
	if r := c.executeStop(context.Background(), request); r.Status != "unknown" || r.Code != "delivery_unknown" {
		t.Fatalf("in-flight replay: %+v", r)
	}
	close(release)
	if r := <-first; r.Status != "accepted" {
		t.Fatalf("first result: %+v", r)
	}
	c = New(cfg) // A new control connection or daemon must use the same ledger.
	c.organizationID, c.installationID = org, inst
	if r := c.executeStop(context.Background(), request); r.Status != "accepted" || calls.Load() != 1 {
		t.Fatalf("reconnected replay: %+v, calls %d", r, calls.Load())
	}
}

func TestStopDisconnectedBeforeClaimCanRetryAfterReconnect(t *testing.T) {
	org, inst := uuid.NewString(), uuid.NewString()
	calls := 0
	cfg := Config{Credential: "test", CommandPath: t.TempDir(), StopFunc: func(context.Context, StopRequest) error { calls++; return nil }}
	request := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(10 * time.Second)}
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	offline, cancel := context.WithCancel(context.Background())
	cancel()
	if r := c.executeStop(offline, request); r.Status != "rejected" || r.Code != "server_or_provider_unavailable" || calls != 0 {
		t.Fatalf("offline: %+v, calls %d", r, calls)
	}
	c = New(cfg)
	c.organizationID, c.installationID = org, inst
	if r := c.executeStop(context.Background(), request); r.Status != "accepted" || calls != 1 {
		t.Fatalf("reconnected: %+v, calls %d", r, calls)
	}
}

func TestStopWorkerHasCapacityWhenStartsAndSealsAreFull(t *testing.T) {
	org, inst := uuid.NewString(), uuid.NewString()
	calls := 0
	c := New(Config{Credential: "test", CommandPath: t.TempDir(), StopFunc: func(context.Context, StopRequest) error { calls++; return nil }})
	c.organizationID, c.installationID = org, inst
	entered := make(chan struct{}, cap(c.workerSlots)+cap(c.sealSlots))
	release := make(chan struct{})
	defer func() { close(release); c.workerWG.Wait() }()
	block := func(context.Context) { entered <- struct{}{}; <-release }
	for i := 0; i < cap(c.workerSlots); i++ {
		if !c.launchStartWorker(block) {
			t.Fatalf("start worker %d was not admitted", i)
		}
	}
	for i := 0; i < cap(c.sealSlots); i++ {
		if !c.launchSealWorker(block) {
			t.Fatalf("seal worker %d was not admitted", i)
		}
	}
	for i := 0; i < cap(entered); i++ {
		<-entered
	}
	request := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(10 * time.Second)}
	result := make(chan CommandResult, 1)
	if !c.launchStopWorker(func(ctx context.Context) { result <- c.executeStop(ctx, request) }) {
		t.Fatal("stop worker was blocked by start and seal workers")
	}
	if r := <-result; r.Status != "accepted" || calls != 1 {
		t.Fatalf("stop result: %+v, calls %d", r, calls)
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

func TestStopClaimsAreBoundedWithoutConsumingOrdinaryCapacity(t *testing.T) {
	org, inst := uuid.NewString(), uuid.NewString()
	path := t.TempDir()
	stopCalls, startCalls := 0, 0
	cfg := Config{Credential: "test", CommandPath: path,
		StopFunc:  func(context.Context, StopRequest) error { stopCalls++; return status.Error(codes.NotFound, "missing") },
		StartFunc: func(context.Context, StartRequest) error { startCalls++; return nil },
	}
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	claimDir := filepath.Join(path, stopClaimDir)
	if err := ensureDurableCommandDir(claimDir); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < stopClaimLimit-1; i++ {
		file := filepath.Join(claimDir, uuid.NewString()+".json")
		if err := os.WriteFile(file, []byte(`{}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	stop := StopRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), ExpiresAt: time.Now().Add(10 * time.Second)}
	if got := c.executeStop(context.Background(), stop); got.Code != "session_unavailable" || stopCalls != 1 {
		t.Fatalf("last admitted stop: %+v, calls %d", got, stopCalls)
	}
	if c.canStop() {
		t.Fatal("advertised stop with a full claim ledger")
	}
	stop.ID = uuid.NewString()
	if got := c.executeStop(context.Background(), stop); got.Code != "ledger_full" || stopCalls != 1 {
		t.Fatalf("over-capacity stop: %+v, calls %d", got, stopCalls)
	}
	start := StartRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), Directory: "/tmp", Provider: "codex", ProjectID: "p", ExpiresAt: time.Now().Add(10 * time.Second)}
	if got := c.executeStart(context.Background(), start); got.Status != "accepted" || startCalls != 1 {
		t.Fatalf("ordinary start after rejected stops: %+v, calls %d", got, startCalls)
	}
}
