package bridgecontrol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestScopedInstructionBindingReplayAndRecovery(t *testing.T) {
	org, inst, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	lease := LeaseBinding{LeaseID: uuid.NewString(), Generation: 3, WorkspaceID: uuid.NewString()}
	var normal, scoped atomic.Int32
	cfg := Config{Credential: "test", CommandPath: t.TempDir(), InstructionFunc: func(context.Context, string, string, string) error { normal.Add(1); return nil }}
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	if err := c.reserveSessionExecution(org, inst, sid, lease); err != nil {
		t.Fatal(err)
	}
	text := "run this"
	sum := sha256.Sum256([]byte(text))
	cmd := Command{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, SessionID: sid, UserID: uuid.NewString(), Action: "instruct", Text: text, ExpiresAt: time.Now().Add(20 * time.Second)}
	if got := c.executeCommand(context.Background(), cmd); got.Code != "execution_binding_required" || normal.Load() != 0 {
		t.Fatalf("unbound: %+v", got)
	}
	cmd.Execution = &ExecutionInput{TenantID: uuid.NewString(), Lease: lease, OperationID: uuid.NewString(), EffectID: uuid.NewString(), AttemptID: uuid.NewString(), HostIncarnation: uuid.NewString(), BindingDigest: strings.Repeat("a", 64), Checkpoint: strings.Repeat("b", 64), PayloadSHA256: hex.EncodeToString(sum[:])}
	if got := c.executeCommand(context.Background(), cmd); got.Code != "execution_authority_unavailable" {
		t.Fatalf("missing authority: %+v", got)
	}
	cfg.ScopedInstructionFunc = func(_ context.Context, got Command) error {
		if got.Execution == nil || *got.Execution != *cmd.Execution {
			t.Error("lost execution binding")
		}
		scoped.Add(1)
		return errors.New("delivery outcome uncertain")
	}
	c = New(cfg)
	c.organizationID, c.installationID = org, inst
	for _, change := range []func(*Command){
		func(x *Command) { e := *x.Execution; e.Lease.Generation++; x.Execution = &e },
		func(x *Command) { e := *x.Execution; e.Lease.WorkspaceID = uuid.NewString(); x.Execution = &e },
		func(x *Command) { e := *x.Execution; e.PayloadSHA256 = "bad"; x.Execution = &e },
		func(x *Command) { x.InstallationID = uuid.NewString() },
		func(x *Command) { x.OrganizationID = uuid.NewString() },
	} {
		changed := cmd
		change(&changed)
		if got := c.executeCommand(context.Background(), changed); got.Status != "rejected" || scoped.Load() != 0 {
			t.Fatalf("substitution: %+v", got)
		}
	}
	if got := c.executeCommand(context.Background(), cmd); got.Status != "unknown" || got.Code != "delivery_unknown" || scoped.Load() != 1 {
		t.Fatalf("delivery: %+v", got)
	}
	c = New(cfg)
	c.organizationID, c.installationID = org, inst
	if got := c.executeCommand(context.Background(), cmd); got.Status != "unknown" || scoped.Load() != 1 {
		t.Fatalf("recovery replay: %+v", got)
	}
	withoutAuthority := cfg
	withoutAuthority.ScopedInstructionFunc = nil
	recovered := New(withoutAuthority)
	recovered.organizationID, recovered.installationID = org, inst
	if got := recovered.executeCommand(context.Background(), cmd); got.Status != "unknown" || scoped.Load() != 1 {
		t.Fatalf("reconcile without authority: %+v", got)
	}
	changed := cmd
	changed.Text = "different"
	digest := sha256.Sum256([]byte(changed.Text))
	e := *changed.Execution
	e.PayloadSHA256 = hex.EncodeToString(digest[:])
	changed.Execution = &e
	if got := c.executeCommand(context.Background(), changed); got.Code != "idempotency_conflict" || scoped.Load() != 1 {
		t.Fatalf("payload conflict: %+v", got)
	}
	changed = cmd
	changed.ID = uuid.NewString()
	if got := c.executeCommand(context.Background(), changed); got.Code != "idempotency_conflict" || scoped.Load() != 1 {
		t.Fatalf("effect reuse: %+v", got)
	}
	ordinary := cmd
	ordinary.ID = uuid.NewString()
	ordinary.SessionID = uuid.NewString()
	ordinary.Execution = nil
	if got := c.executeCommand(context.Background(), ordinary); got.Status != "accepted" || normal.Load() != 1 {
		t.Fatalf("ordinary session: %+v", got)
	}
}

func TestScopedInstructionCancellationAndSeal(t *testing.T) {
	org, inst, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	lease := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}
	var called atomic.Int32
	c := New(Config{Credential: "test", CommandPath: t.TempDir(), ScopedInstructionFunc: func(context.Context, Command) error { called.Add(1); return nil }})
	c.organizationID, c.installationID = org, inst
	if err := c.reserveSessionExecution(org, inst, sid, lease); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("hello"))
	cmd := Command{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, SessionID: sid, UserID: uuid.NewString(), Action: "instruct", Text: "hello", ExpiresAt: time.Now().Add(time.Second), Execution: &ExecutionInput{TenantID: uuid.NewString(), Lease: lease, OperationID: uuid.NewString(), EffectID: uuid.NewString(), AttemptID: uuid.NewString(), HostIncarnation: uuid.NewString(), BindingDigest: strings.Repeat("a", 64), Checkpoint: strings.Repeat("b", 64), PayloadSHA256: hex.EncodeToString(digest[:])}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := c.executeCommand(ctx, cmd); got.Status != "unknown" || called.Load() != 0 {
		t.Fatalf("canceled: %+v", got)
	}
	if code := c.sealSessionInput(org, inst, sid, lease); code != "" {
		t.Fatal(code)
	}
	cmd.ID = uuid.NewString()
	cmd.Execution.EffectID = uuid.NewString()
	if got := c.executeCommand(context.Background(), cmd); got.Code != "lease_sealed" || called.Load() != 0 {
		t.Fatalf("sealed: %+v", got)
	}
}

func TestScopedInstructionSealWaitsForEffect(t *testing.T) {
	org, inst, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	lease := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}
	entered, release := make(chan struct{}), make(chan struct{})
	c := New(Config{Credential: "test", CommandPath: t.TempDir(), ScopedInstructionFunc: func(ctx context.Context, _ Command) error { close(entered); <-release; return ctx.Err() }})
	c.organizationID, c.installationID = org, inst
	if err := c.reserveSessionExecution(org, inst, sid, lease); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("hello"))
	cmd := Command{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, SessionID: sid, UserID: uuid.NewString(), Action: "instruct", Text: "hello", ExpiresAt: time.Now().Add(10 * time.Second), Execution: &ExecutionInput{TenantID: uuid.NewString(), Lease: lease, OperationID: uuid.NewString(), EffectID: uuid.NewString(), AttemptID: uuid.NewString(), HostIncarnation: uuid.NewString(), BindingDigest: strings.Repeat("a", 64), Checkpoint: strings.Repeat("b", 64), PayloadSHA256: hex.EncodeToString(digest[:])}}
	done := make(chan CommandResult, 1)
	go func() { done <- c.executeCommand(context.Background(), cmd) }()
	<-entered
	sealed := make(chan string, 1)
	go func() {
		c.leaseMu.Lock()
		defer c.leaseMu.Unlock()
		sealed <- c.sealSessionInput(org, inst, sid, lease)
	}()
	select {
	case <-sealed:
		t.Fatal("seal crossed in-flight input")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if result := <-done; result.Status != "accepted" {
		t.Fatal(result)
	}
	if code := <-sealed; code != "" {
		t.Fatal(code)
	}
	cmd.ID = uuid.NewString()
	cmd.Execution.EffectID = uuid.NewString()
	cmd.Execution.AttemptID = uuid.NewString()
	if result := c.executeCommand(context.Background(), cmd); result.Code != "lease_sealed" {
		t.Fatal(result)
	}
}
