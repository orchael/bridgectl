package bridgecontrol

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
)

func TestMAR66CommandReplayAndScope(t *testing.T) {
	calls := 0
	cfg := Config{Credential: "test-key", CommandPath: t.TempDir(), RespondFunc: func(context.Context, string, string, string) error { calls++; return nil }}
	client := New(cfg)
	client.organizationID = "org"
	client.installationID = "inst"
	cmd := Command{ID: uuid.NewString(), OrganizationID: "org", InstallationID: "inst", SessionID: "s", UserID: "user", Action: "respond", PendingRequestID: "p", ExpiresAt: time.Now().Add(20 * time.Second), Text: "private response"}
	for i := 0; i < 2; i++ {
		if result := client.executeCommand(context.Background(), cmd); result.Status != "accepted" {
			t.Fatalf("%+v", result)
		}
	}
	restarted := New(cfg)
	restarted.organizationID = "org"
	restarted.installationID = "inst"
	if result := restarted.executeCommand(context.Background(), cmd); result.Status != "accepted" {
		t.Fatalf("restart: %+v", result)
	}
	if calls != 1 {
		t.Fatalf("submitted %d times", calls)
	}
	raw, err := os.ReadFile(filepath.Join(cfg.CommandPath, cmd.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), cmd.Text) {
		t.Fatal("ledger retained text")
	}
	for _, tc := range []struct {
		name   string
		change func(*Command)
		code   string
	}{
		{"changed text", func(c *Command) { c.Text = "changed" }, "idempotency_conflict"},
		{"other session", func(c *Command) { c.SessionID = "other" }, "idempotency_conflict"},
		{"other request", func(c *Command) { c.PendingRequestID = "other" }, "idempotency_conflict"},
		{"other org", func(c *Command) { c.OrganizationID = "other" }, "wrong_installation"},
		{"other installation", func(c *Command) { c.InstallationID = "other" }, "wrong_installation"},
		{"oversize", func(c *Command) { c.Text = strings.Repeat("a", 16385) }, "invalid_command"},
		{"terminal escape", func(c *Command) { c.Text = "\x1by" }, "invalid_command"},
		{"approval", func(c *Command) { c.Action = "approve" }, "invalid_command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := cmd
			tc.change(&copy)
			if result := client.executeCommand(context.Background(), copy); result.Code != tc.code {
				t.Fatalf("%+v", result)
			}
		})
	}
	if calls != 1 {
		t.Fatal("rejection reached provider")
	}
}

func TestMAR66UnknownOutcomeNeverRetries(t *testing.T) {
	calls := 0
	c := New(Config{Credential: "test", CommandPath: t.TempDir(), RespondFunc: func(context.Context, string, string, string) error { calls++; return context.DeadlineExceeded }})
	c.organizationID = "o"
	c.installationID = "i"
	cmd := Command{ID: uuid.NewString(), OrganizationID: "o", InstallationID: "i", SessionID: "s", UserID: "u", Action: "respond", PendingRequestID: "p", ExpiresAt: time.Now().Add(time.Second), Text: "answer"}
	for i := 0; i < 2; i++ {
		if got := c.executeCommand(context.Background(), cmd); got.Status != "unknown" {
			t.Fatalf("%+v", got)
		}
	}
	if calls != 1 {
		t.Fatal("ambiguous delivery retried")
	}
}

func TestCommandUnknownReplayAfterSeal(t *testing.T) {
	org, inst, sid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	lease := LeaseBinding{LeaseID: uuid.NewString(), Generation: 1, WorkspaceID: uuid.NewString()}
	calls := 0
	cfg := Config{Credential: "test", CommandPath: t.TempDir(), InstructionFunc: func(context.Context, string, string, string) error {
		calls++
		return context.DeadlineExceeded
	}}
	c := New(cfg)
	c.organizationID, c.installationID = org, inst
	cmd := Command{ID: uuid.NewString(), OrganizationID: org, InstallationID: inst, SessionID: sid, UserID: uuid.NewString(), Action: "instruct", Text: "run", ExpiresAt: time.Now().Add(20 * time.Second)}
	if got := c.executeCommand(context.Background(), cmd); got.Status != "unknown" {
		t.Fatalf("initial command: %+v", got)
	}
	if code := c.sealSessionInput(org, inst, sid, lease); code != "" {
		t.Fatalf("seal: %s", code)
	}
	c = New(cfg)
	c.organizationID, c.installationID = org, inst
	if got := c.executeCommand(context.Background(), cmd); got.Status != "unknown" || calls != 1 {
		t.Fatalf("replay after seal: %+v, calls %d", got, calls)
	}
	changed := cmd
	changed.Text = "different"
	if got := c.executeCommand(context.Background(), changed); got.Code != "idempotency_conflict" || calls != 1 {
		t.Fatalf("conflicting replay: %+v, calls %d", got, calls)
	}
}

func TestMAR66BoundedErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{{bridge.ErrWriterConflict, "writer_conflict"}, {bridge.ErrPendingRequestMismatch, "pending_request_mismatch"}, {bridge.ErrSessionNotRunning, "session_unavailable"}, {bridge.ErrRemoteResponseUnsupported, "unsupported"}} {
		c := New(Config{Credential: "test", CommandPath: t.TempDir(), RespondFunc: func(context.Context, string, string, string) error { return tc.err }})
		c.organizationID = "o"
		c.installationID = "i"
		cmd := Command{ID: uuid.NewString(), OrganizationID: "o", InstallationID: "i", SessionID: "s", UserID: "u", Action: "respond", PendingRequestID: "p", ExpiresAt: time.Now().Add(time.Second), Text: "answer"}
		if got := c.executeCommand(context.Background(), cmd); got.Code != tc.code {
			t.Fatalf("%+v", got)
		}
	}
}

func TestMAR66ApprovalReplay(t *testing.T) {
	calls := 0
	cfg := Config{Credential: "key", CommandPath: t.TempDir(), ApprovalFunc: func(context.Context, string, string, string) error { calls++; return nil }}
	c := New(cfg)
	c.organizationID = "o"
	c.installationID = "i"
	cmd := Command{ID: uuid.NewString(), OrganizationID: "o", InstallationID: "i", SessionID: "s", UserID: "u", Action: "approve", PendingRequestID: "rpc", Decision: "cancel", ExpiresAt: time.Now().Add(20 * time.Second)}
	for i := 0; i < 2; i++ {
		if got := c.executeCommand(context.Background(), cmd); got.Status != "accepted" {
			t.Fatal(got)
		}
	}
	restarted := New(cfg)
	restarted.organizationID = "o"
	restarted.installationID = "i"
	if got := restarted.executeCommand(context.Background(), cmd); got.Status != "accepted" {
		t.Fatal(got)
	}
	cmd.Decision = "accept"
	if got := c.executeCommand(context.Background(), cmd); got.Code != "idempotency_conflict" {
		t.Fatal(got)
	}
	cmd.Decision = "acceptForSession"
	if got := c.executeCommand(context.Background(), cmd); got.Code != "invalid_command" {
		t.Fatal(got)
	}
	if calls != 1 {
		t.Fatal("duplicate approval dispatched")
	}
}

func TestMAR95InstructionLedger(t *testing.T) {
	calls := 0
	cfg := Config{Credential: "key", CommandPath: t.TempDir(), InstructionAcknowledgesProvider: true, InstructionFunc: func(context.Context, string, string, string) error { calls++; return nil }}
	c := New(cfg)
	c.organizationID = "o"
	c.installationID = "i"
	cmd := Command{ID: uuid.NewString(), OrganizationID: "o", InstallationID: "i", SessionID: "s", UserID: "u", Action: "instruct", Text: "Do the work", ExpiresAt: time.Now().Add(20 * time.Second)}
	for i := 0; i < 2; i++ {
		if got := c.executeCommand(context.Background(), cmd); got.Status != "accepted" || !got.ProviderAcknowledged {
			t.Fatal(got)
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
	cmd.Text = "different"
	if got := c.executeCommand(context.Background(), cmd); got.Code != "idempotency_conflict" {
		t.Fatal(got)
	}
}

func TestInterruptCommandIsIdempotentAndRejectsPayload(t *testing.T) {
	calls := 0
	cfg := Config{Credential: "key", CommandPath: t.TempDir(), InterruptAcknowledgesProvider: true, InterruptFunc: func(_ context.Context, _, _, turnID string) error {
		if turnID != "turn-1" {
			t.Fatalf("wrong turn dispatched: %q", turnID)
		}
		calls++
		return nil
	}}
	c := New(cfg)
	c.organizationID, c.installationID = "o", "i"
	cmd := Command{ID: uuid.NewString(), OrganizationID: "o", InstallationID: "i", SessionID: "s", UserID: "u", Action: "interrupt", TurnID: "turn-1", ExpiresAt: time.Now().Add(20 * time.Second)}
	for i := 0; i < 2; i++ {
		if got := c.executeCommand(context.Background(), cmd); got.Status != "accepted" || !got.ProviderAcknowledged {
			t.Fatal(got)
		}
	}
	if calls != 1 {
		t.Fatalf("interrupt dispatched %d times", calls)
	}
	for _, change := range []func(*Command){func(c *Command) { c.Text = "ignore this" }, func(c *Command) { c.Decision = "accept" }, func(c *Command) { c.PendingRequestID = "request" }, func(c *Command) { c.TurnID = "" }} {
		changed := cmd
		change(&changed)
		if got := c.executeCommand(context.Background(), changed); got.Code != "invalid_command" {
			t.Fatal(got)
		}
	}
}

func TestInterruptReceiptDistinguishesTerminalDeliveryFromProviderAck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		receipt bridge.InterruptReceipt
	}{
		{"terminal", bridge.InterruptReceipt{TerminalInputDelivered: true, Verification: "terminal_write"}},
		{"native", bridge.InterruptReceipt{ProviderAccepted: true, Verification: "native_provider"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			cfg := Config{Credential: "key", CommandPath: t.TempDir(), InterruptWithReceiptFunc: func(context.Context, string, string, string) (bridge.InterruptReceipt, error) {
				calls++
				return tc.receipt, nil
			}}
			c := New(cfg)
			c.organizationID, c.installationID = "o", "i"
			cmd := Command{ID: uuid.NewString(), OrganizationID: "o", InstallationID: "i", SessionID: "s", UserID: "u", Action: "interrupt", TurnID: "turn-1", ExpiresAt: time.Now().Add(20 * time.Second)}
			for range 2 {
				got := c.executeCommand(context.Background(), cmd)
				if got.Status != "accepted" || got.ProviderAcknowledged != tc.receipt.ProviderAccepted || got.TerminalInputDelivered != tc.receipt.TerminalInputDelivered || got.Verification != tc.receipt.Verification {
					t.Fatalf("receipt was misreported: %+v", got)
				}
			}
			if calls != 1 {
				t.Fatalf("interrupt dispatched %d times", calls)
			}
		})
	}
}

// TestSetStatusDoesNotBlockOnInFlightCommand reproduces a Copilot review
// finding on PR #268: setStatus previously shared executeCommand's
// commandMu, which executeCommand holds for the full dispatch deadline (up
// to 30s). Close's deferred setStatus(StateDisconnected) could then block
// behind an in-flight command for that long, blowing past a caller's much
// shorter deadline (e.g. enrollment reload's 5s budget). setStatus must
// stay fast regardless of how long a concurrent command dispatch takes.
func TestSetStatusDoesNotBlockOnInFlightCommand(t *testing.T) {
	dispatching := make(chan struct{})
	release := make(chan struct{})
	cfg := Config{
		Credential:  "key",
		CommandPath: t.TempDir(),
		StatusPath:  filepath.Join(t.TempDir(), "status.json"),
		Logger:      testLogger(),
		InstructionFunc: func(ctx context.Context, _, _, _ string) error {
			close(dispatching)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		},
	}
	c := New(cfg)
	c.organizationID = "o"
	c.installationID = "i"
	cmd := Command{ID: uuid.NewString(), OrganizationID: "o", InstallationID: "i", SessionID: "s", UserID: "u", Action: "instruct", Text: "do work", ExpiresAt: time.Now().Add(20 * time.Second)}

	done := make(chan CommandResult, 1)
	go func() { done <- c.executeCommand(context.Background(), cmd) }()

	select {
	case <-dispatching:
	case <-time.After(5 * time.Second):
		t.Fatal("command never started dispatching")
	}

	statusDone := make(chan struct{})
	go func() {
		c.setStatus(StateDisconnected, "")
		close(statusDone)
	}()
	select {
	case <-statusDone:
	case <-time.After(time.Second):
		t.Fatal("setStatus blocked behind an in-flight command dispatch")
	}

	close(release)
	if result := <-done; result.Status != "accepted" {
		t.Fatalf("%+v", result)
	}
}
