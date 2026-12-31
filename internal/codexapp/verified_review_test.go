package codexapp

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestDesktopApprovalSwitch(t *testing.T) {
	const dev = "BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS"
	t.Setenv(dev, "1")
	t.Setenv(verifiedReviewEnv, "")
	if err := os.Unsetenv(verifiedReviewEnv); err != nil {
		t.Fatal(err)
	}
	if !RemoteReviewEnabled() || verifiedReviewOnly() {
		t.Fatal("legacy DEV mode must remain distinct")
	}
	for _, value := range []string{"", "0", "true", " 1"} {
		t.Setenv(verifiedReviewEnv, value)
		if RemoteReviewEnabled() {
			t.Fatal("explicit setting must override the DEV flag")
		}
		c, p := fixtureEnvironment()
		p.Command = "gh repo view orchael/bridgectl"
		fixtureCapture(c, p)
		d := c.GetPendingRequest()
		if d == nil || d.ReasonCode != "experimental_disabled" || len(d.AvailableDecisions) != 0 {
			t.Fatal("short local command became actionable with review disabled")
		}
	}
}

func TestDesktopExactReview(t *testing.T) {
	t.Setenv("BRIDGECTL_EXPERIMENTAL_LONG_CODEX_APPROVALS", "")
	t.Setenv(verifiedReviewEnv, "1")
	for _, command := range []string{"gh repo view orchael/bridgectl", "printf " + strings.Repeat("x", 240)} {
		c, p := fixtureEnvironment()
		p.Command = command
		e := fixtureCapture(c, p)
		d := c.GetPendingRequest()
		if d == nil || d.ReasonCode != "" || d.Command != command || d.Digest == requestDigest(e) ||
			strings.Join(d.AvailableDecisions, ",") != "approve_once,reject" || c.approval || !c.exactApproval {
			t.Fatal("expected complete, one-time review only")
		}
		if err := c.DecideExact(context.Background(), d.ID, d.Revision, d.Digest, "approve_session"); !errors.Is(err, bridge.ErrInvalidResponse) {
			t.Fatal("accepted persistent approval")
		}
		fixtureCapture(c, p)
		if err := c.DecideExact(context.Background(), d.ID, d.Revision, d.Digest, "approve_once"); !errors.Is(err, bridge.ErrStaleAgentRequest) {
			t.Fatal("replayed old digest")
		}
		c.peer.live = func() bool { return false }
		if c.GetPendingRequest() != nil {
			t.Fatal("peer exit did not expire approval")
		}
	}
}

func TestDesktopReviewNoDowngrade(t *testing.T) {
	t.Setenv(verifiedReviewEnv, "1")
	for _, reason := range []string{"environment_missing", "executor_version_unverified", "executor_turn_unverified", "environment_not_local", "unknown_scope"} {
		t.Run(reason, func(t *testing.T) {
			c, p := fixtureEnvironment()
			p.Command = "git status"
			switch reason {
			case "environment_missing":
				c.peer = peerProof{}
				p.EnvironmentID = nil
			case "executor_version_unverified":
				c.peer = peerProof{reason: reason}
			case "executor_turn_unverified":
				c.acknowledged = nil
			case "environment_not_local":
				p.EnvironmentID = mustJSON("remote")
			case "unknown_scope":
				p.StartedAtMs = nil
			}
			fixtureCapture(c, p)
			d := c.GetPendingRequest()
			if d == nil || d.ReasonCode != reason || len(d.AvailableDecisions) != 0 || c.approval || c.exactApproval {
				t.Fatalf("unexpected decision path for %s: %+v", reason, d)
			}
		})
	}
}
