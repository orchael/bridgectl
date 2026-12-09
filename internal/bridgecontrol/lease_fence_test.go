package bridgecontrol

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLeaseSealMatcherCannotSealAfterExpiry(t *testing.T) {
	org, inst, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	stopCalls := 0
	c := New(Config{Credential: "test", CommandPath: t.TempDir(),
		ScopedStartFunc: func(context.Context, StartRequest) error { return nil },
		ScopedSessionMatchesFunc: func(ctx context.Context, _ LeaseSealRequest) (bool, error) {
			<-ctx.Done()
			return true, nil // A late affirmative result must not seal input.
		},
		ScopedStopFunc: func(context.Context, LeaseSealRequest) error { stopCalls++; return nil },
	})
	c.organizationID, c.installationID = org, inst
	p := LeaseSealRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: sid,
		Lease: LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}, ExpiresAt: time.Now().Add(100 * time.Millisecond)}
	if got := c.executeLeaseSeal(context.Background(), p); got.Status != "unknown" || got.Code != "seal_unconfirmed" {
		t.Fatalf("expired matcher: %+v", got)
	}
	sealed, err := c.sessionInputSealed(org, inst, sid)
	if err != nil || sealed || stopCalls != 0 {
		t.Fatalf("late matcher sealed or stopped: sealed=%v stops=%d err=%v", sealed, stopCalls, err)
	}
}

func TestLeaseSealRejectsDelayedStartAfterRestart(t *testing.T) {
	org, inst, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	binding := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}
	var starts, stops atomic.Int32
	cfg := Config{Credential: "test-credential", CommandPath: t.TempDir(), StartFunc: func(context.Context, StartRequest) error { starts.Add(1); return nil }, StopFunc: func(context.Context, StopRequest) error { stops.Add(1); return nil }}
	cfg.ScopedStartFunc = cfg.StartFunc
	cfg.ScopedStopFunc = func(ctx context.Context, p LeaseSealRequest) error { return cfg.StopFunc(ctx, StopRequest{}) }
	cfg.ScopedSessionMatchesFunc = func(context.Context, LeaseSealRequest) (bool, error) { return true, nil }
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	expires := time.Now().Add(20 * time.Second)
	seal := LeaseSealRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: sid, Lease: binding, ExpiresAt: expires}
	if r := c.executeLeaseSeal(context.Background(), seal); r.Status != "pending" || r.Code != "termination_unverified" {
		t.Fatalf("seal: %+v", r)
	}
	// Losing the response and restarting must not redispatch the stop.
	c = New(cfg)
	c.organizationID, c.installationID = org, inst
	if r := c.executeLeaseSeal(context.Background(), seal); r.Status != "pending" || stops.Load() != 1 {
		t.Fatalf("duplicate seal: %+v stops=%d", r, stops.Load())
	}
	start := StartRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: seal.UserID, SessionID: sid, Directory: "/workspace", Provider: "test", ProjectID: "project", ExpiresAt: expires, Lease: &binding}
	if r := c.executeStart(context.Background(), start); r.Code != "lease_sealed" || starts.Load() != 0 {
		t.Fatalf("delayed start: %+v starts=%d", r, starts.Load())
	}
	changed := binding
	changed.WorkspaceID = uuid.NewString()
	start.Lease = &changed
	if r := c.executeStart(context.Background(), start); r.Code != "lease_binding_conflict" {
		t.Fatalf("changed workspace: %+v", r)
	}
	changed = binding
	changed.Generation++
	start.Lease = &changed
	start.ID = uuid.NewString()
	start.SessionID = uuid.NewString()
	if r := c.executeStart(context.Background(), start); r.Code != "workspace_quarantined" {
		t.Fatalf("unproven workspace reuse: %+v", r)
	}
	changed.WorkspaceID = uuid.NewString()
	if r := c.executeStart(context.Background(), start); r.Status != "accepted" || starts.Load() != 1 {
		t.Fatalf("next generation: %+v", r)
	}
	wrong := seal
	wrong.OrganizationID = uuid.NewString()
	wrong.ID = uuid.NewString()
	if r := c.executeLeaseSeal(context.Background(), wrong); r.Code != "wrong_installation" {
		t.Fatalf("wrong tenant: %+v", r)
	}
}

func TestLeaseSealWithoutScopedStopLeavesSessionInputOpen(t *testing.T) {
	org, inst, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	commandPath := t.TempDir()
	c := New(Config{
		Credential:  "test",
		CommandPath: commandPath,
		StartFunc:   func(context.Context, StartRequest) error { return nil },
		StopFunc:    func(context.Context, StopRequest) error { return nil },
	})
	c.organizationID, c.installationID = org, inst
	request := LeaseSealRequest{
		ID: uuid.NewString(), OrganizationID: org, InstallationID: inst,
		UserID: uuid.NewString(), SessionID: sid,
		Lease:     LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()},
		ExpiresAt: time.Now().Add(20 * time.Second),
	}
	if result := c.executeLeaseSeal(context.Background(), request); result.Status != "pending" || result.Code != "termination_unverified" {
		t.Fatalf("unsupported seal: %+v", result)
	}
	sealed, err := c.sessionInputSealed(org, inst, sid)
	if err != nil || sealed {
		t.Fatalf("session input sealed without scoped stop: sealed=%t err=%v", sealed, err)
	}
}

func TestConflictingLeaseSealDoesNotReserveDifferentWorkspace(t *testing.T) {
	org, inst, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	c := New(Config{Credential: "test", CommandPath: t.TempDir(), ScopedStartFunc: func(context.Context, StartRequest) error { return nil }, ScopedStopFunc: func(context.Context, LeaseSealRequest) error { return nil }})
	c.organizationID, c.installationID = org, inst
	original := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}
	if code := c.leaseFence(org, inst, sid, original, false, true); code != "" {
		t.Fatalf("original lease: %s", code)
	}
	other := original
	other.WorkspaceID = uuid.NewString()
	seal := LeaseSealRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: sid, Lease: other, ExpiresAt: time.Now().Add(20 * time.Second)}
	if result := c.executeLeaseSeal(context.Background(), seal); result.Code != "lease_binding_conflict" {
		t.Fatalf("conflicting seal: %+v", result)
	}
	fresh := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: other.WorkspaceID}
	if code := c.leaseFence(org, inst, uuid.NewString(), fresh, false, true); code != "" {
		t.Fatalf("unrelated workspace reserved: %s", code)
	}
}

func TestUnmatchedLeaseSealLeavesSessionInputOpen(t *testing.T) {
	org, inst, sid, uid := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	var stops, inputs atomic.Int32
	c := New(Config{
		Credential: "test", CommandPath: t.TempDir(),
		ScopedStartFunc:          func(context.Context, StartRequest) error { return nil },
		ScopedStopFunc:           func(context.Context, LeaseSealRequest) error { stops.Add(1); return nil },
		ScopedSessionMatchesFunc: func(context.Context, LeaseSealRequest) (bool, error) { return false, nil },
		InstructionFunc:          func(context.Context, string, string, string) error { inputs.Add(1); return nil },
	})
	c.organizationID, c.installationID = org, inst
	expires := time.Now().Add(20 * time.Second)
	seal := LeaseSealRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Lease: LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}, ExpiresAt: expires}
	if result := c.executeLeaseSeal(context.Background(), seal); result.Status != "pending" || result.Code != "termination_unverified" {
		t.Fatalf("unmatched seal: %+v", result)
	}
	sealed, err := c.sessionInputSealed(org, inst, sid)
	if err != nil || sealed || stops.Load() != 0 {
		t.Fatalf("unmatched seal affected session: sealed=%t err=%v stops=%d", sealed, err, stops.Load())
	}
	command := Command{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Action: "instruct", Text: "hello", ExpiresAt: expires}
	if result := c.executeCommand(context.Background(), command); result.Status != "accepted" || inputs.Load() != 1 {
		t.Fatalf("session input blocked: %+v inputs=%d", result, inputs.Load())
	}
}

func TestRejectedScopedStartDoesNotReserveWorkspace(t *testing.T) {
	for _, reason := range []string{"unsupported", "expired", "cancelled", "idempotency_conflict"} {
		t.Run(reason, func(t *testing.T) {
			org, inst := uuid.NewString(), uuid.NewString()
			cfg := Config{Credential: "test", CommandPath: t.TempDir(), StartFunc: func(context.Context, StartRequest) error { return nil }, StopFunc: func(context.Context, StopRequest) error { return nil }}
			cfg.ScopedStartFunc = cfg.StartFunc
			cfg.ScopedStopFunc = func(context.Context, LeaseSealRequest) error { return nil }
			cfg.ScopedSessionMatchesFunc = func(context.Context, LeaseSealRequest) (bool, error) { return true, nil }
			c := New(cfg)
			c.organizationID, c.installationID = org, inst
			request := StartRequest{
				ID: uuid.NewString(), OrganizationID: org, InstallationID: inst,
				UserID: uuid.NewString(), SessionID: uuid.NewString(), Directory: "/workspace",
				Provider: "test", ProjectID: "project", ExpiresAt: time.Now().Add(20 * time.Second),
				Lease: &LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()},
			}
			ctx := context.Background()
			switch reason {
			case "unsupported":
				c.cfg.ScopedStartFunc = nil
			case "expired":
				request.ExpiresAt = time.Now().Add(-time.Second)
			case "cancelled":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			case "idempotency_conflict":
				previous := request
				previous.Lease = nil
				previous.SessionID = uuid.NewString()
				if result := c.executeStart(ctx, previous); result.Status != "accepted" {
					t.Fatalf("previous start: %+v", result)
				}
			}
			if result := c.executeStart(ctx, request); result.Status != "rejected" {
				t.Fatalf("rejected start: %+v", result)
			}
			c.cfg.ScopedStartFunc = cfg.ScopedStartFunc
			request.ID = uuid.NewString()
			request.SessionID = uuid.NewString()
			request.Lease = &LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: request.Lease.WorkspaceID}
			request.ExpiresAt = time.Now().Add(20 * time.Second)
			if result := c.executeStart(context.Background(), request); result.Status != "accepted" {
				t.Fatalf("rejected request reserved workspace: %+v", result)
			}
		})
	}
}

func TestScopedStartWithoutBindingMatcherIsRejected(t *testing.T) {
	org, inst := uuid.NewString(), uuid.NewString()
	starts := 0
	c := New(Config{
		Credential: "test", CommandPath: t.TempDir(),
		ScopedStartFunc: func(context.Context, StartRequest) error { starts++; return nil },
		ScopedStopFunc:  func(context.Context, LeaseSealRequest) error { return nil },
	})
	c.organizationID, c.installationID = org, inst
	request := StartRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uuid.NewString(), SessionID: uuid.NewString(), Directory: "/workspace", Provider: "test", ProjectID: "project", ExpiresAt: time.Now().Add(20 * time.Second), Lease: &LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}}
	if result := c.executeStart(context.Background(), request); result.Code != "containment_unavailable" || starts != 0 {
		t.Fatalf("incomplete scoped start: %+v starts=%d", result, starts)
	}
}

func TestLeaseSealWaitsForInFlightStartAndNeverClaimsProof(t *testing.T) {
	org, inst, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	entered, release := make(chan struct{}), make(chan struct{})
	binding := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}
	c := New(Config{Credential: "test", CommandPath: t.TempDir(), StartFunc: func(context.Context, StartRequest) error { close(entered); <-release; return errors.New("unknown") }, StopFunc: func(context.Context, StopRequest) error { return errors.New("unknown") }})
	c.cfg.ScopedStartFunc = c.cfg.StartFunc
	c.cfg.ScopedStopFunc = func(context.Context, LeaseSealRequest) error { return errors.New("unknown") }
	c.cfg.ScopedSessionMatchesFunc = func(context.Context, LeaseSealRequest) (bool, error) { return true, nil }
	c.organizationID, c.installationID = org, inst
	expiry := time.Now().Add(20 * time.Second)
	uid := uuid.NewString()
	start := StartRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Directory: "/workspace", Provider: "test", ProjectID: "project", ExpiresAt: expiry, Lease: &binding}
	seal := LeaseSealRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Lease: binding, ExpiresAt: expiry}
	startDone := make(chan CommandResult, 1)
	go func() { startDone <- c.executeStart(context.Background(), start) }()
	<-entered
	sealDone := make(chan CommandResult, 1)
	go func() { sealDone <- c.executeLeaseSeal(context.Background(), seal) }()
	select {
	case result := <-sealDone:
		t.Fatalf("sealed while start in flight: %+v", result)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case result := <-startDone:
		if result.Status != "unknown" {
			t.Fatalf("start: %+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("start deadlock")
	}
	select {
	case result := <-sealDone:
		if result.Status != "pending" || result.Code != "termination_unverified" {
			t.Fatalf("seal: %+v", result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("seal deadlock")
	}
	start.ID = uuid.NewString()
	if r := c.executeStart(context.Background(), start); r.Code != "lease_sealed" {
		t.Fatalf("later start: %+v", r)
	}
}

func TestLeaseSealFencesInputAcrossRestart(t *testing.T) {
	org, inst, sid, uid := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	binding := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}
	var inputs atomic.Int32
	cfg := Config{Credential: "test", CommandPath: t.TempDir(), StartFunc: func(context.Context, StartRequest) error { return nil }, StopFunc: func(context.Context, StopRequest) error { return nil }, InstructionFunc: func(context.Context, string, string, string) error { inputs.Add(1); return nil }}
	cfg.ScopedStartFunc = cfg.StartFunc
	cfg.ScopedStopFunc = func(context.Context, LeaseSealRequest) error { return nil }
	cfg.ScopedSessionMatchesFunc = func(context.Context, LeaseSealRequest) (bool, error) { return true, nil }
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	expires := time.Now().Add(20 * time.Second)
	seal := LeaseSealRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Lease: binding, ExpiresAt: expires}
	if r := c.executeLeaseSeal(context.Background(), seal); r.Status != "pending" {
		t.Fatal(r)
	}
	c = New(cfg)
	c.organizationID, c.installationID = org, inst
	cmd := Command{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Action: "instruct", Text: "hello", ExpiresAt: expires}
	if r := c.executeCommand(context.Background(), cmd); r.Code != "lease_sealed" {
		t.Fatalf("delayed input: %+v", r)
	}
	cmd.OrganizationID = uuid.NewString()
	if r := c.executeCommand(context.Background(), cmd); r.Code != "wrong_installation" {
		t.Fatalf("wrong tenant: %+v", r)
	}
	cmd.OrganizationID = org
	cmd.SessionID = uuid.NewString()
	if r := c.executeCommand(context.Background(), cmd); r.Status != "accepted" || inputs.Load() != 1 {
		t.Fatalf("other session: %+v", r)
	}
}

func TestLeaseSealWaitsForInflightInput(t *testing.T) {
	org, inst, sid, uid := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	binding := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}
	entered, release := make(chan struct{}), make(chan struct{})
	c := New(Config{Credential: "test", CommandPath: t.TempDir(), StartFunc: func(context.Context, StartRequest) error { return nil }, StopFunc: func(context.Context, StopRequest) error { return nil }, InstructionFunc: func(context.Context, string, string, string) error { close(entered); <-release; return nil }})
	c.cfg.ScopedStartFunc = c.cfg.StartFunc
	c.cfg.ScopedStopFunc = func(context.Context, LeaseSealRequest) error { return nil }
	c.cfg.ScopedSessionMatchesFunc = func(context.Context, LeaseSealRequest) (bool, error) { return true, nil }
	c.organizationID, c.installationID = org, inst
	expires := time.Now().Add(20 * time.Second)
	cmd := Command{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Action: "instruct", Text: "hello", ExpiresAt: expires}
	done := make(chan CommandResult, 1)
	go func() { done <- c.executeCommand(context.Background(), cmd) }()
	<-entered
	sealed := make(chan CommandResult, 1)
	go func() {
		sealed <- c.executeLeaseSeal(context.Background(), LeaseSealRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Lease: binding, ExpiresAt: expires})
	}()
	select {
	case r := <-sealed:
		t.Fatalf("seal passed active input: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if r := <-done; r.Status != "accepted" {
		t.Fatal(r)
	}
	if r := <-sealed; r.Status != "pending" {
		t.Fatal(r)
	}
	if r := c.executeCommand(context.Background(), cmd); r.Status != "accepted" {
		t.Fatalf("replay after seal: %+v", r)
	}
	cmd.ID = uuid.NewString()
	if r := c.executeCommand(context.Background(), cmd); r.Code != "lease_sealed" {
		t.Fatalf("late input: %+v", r)
	}
}

func TestUncontainedLeaseFailsClosedWithoutStoppingNormalSession(t *testing.T) {
	org, inst, sid, uid := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	var starts, stops atomic.Int32
	cfg := Config{Credential: "test", CommandPath: t.TempDir(), StartFunc: func(context.Context, StartRequest) error { starts.Add(1); return nil }, StopFunc: func(context.Context, StopRequest) error { stops.Add(1); return nil }}
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	expires := time.Now().Add(20 * time.Second)
	binding := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}
	start := StartRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Directory: "/workspace", Provider: "test", ProjectID: "project", ExpiresAt: expires, Lease: &binding}
	if r := c.executeStart(context.Background(), start); r.Status != "rejected" || r.Code != "containment_unavailable" || starts.Load() != 0 {
		t.Fatalf("uncontained start: %+v", r)
	}
	seal := LeaseSealRequest{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, UserID: uid, SessionID: sid, Lease: binding, ExpiresAt: expires}
	if r := c.executeLeaseSeal(context.Background(), seal); r.Status != "pending" || r.Code != "termination_unverified" || stops.Load() != 0 {
		t.Fatalf("unscoped stop: %+v", r)
	}
	c = New(cfg)
	c.organizationID, c.installationID = org, inst
	if r := c.executeStart(context.Background(), start); r.Code != "lease_sealed" {
		t.Fatalf("restart delayed start: %+v", r)
	}
	start.Lease = nil
	start.ID = uuid.NewString()
	start.SessionID = uuid.NewString()
	if r := c.executeStart(context.Background(), start); r.Status != "accepted" || starts.Load() != 1 {
		t.Fatalf("normal start: %+v", r)
	}
}
