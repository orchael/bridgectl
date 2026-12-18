package claudehooks

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridge"
)

func TestExpiredRemoteWaiterCannotBeTaken(t *testing.T) {
	now := time.Now()
	p := pending{registered: true, createdAt: now.Add(-remoteWaitLimit), request: bridge.PendingRequest{ID: "expired", Type: bridge.PendingRequestInput}}
	if err := json.Unmarshal([]byte(`[{"question":"Choose one","options":[{"label":"Yes"},{"label":"No"}]}]`), &p.questions); err != nil {
		t.Fatal(err)
	}
	w := &waiter{}
	o := Observer{state: &state{
		pending: map[string]pending{"question": p},
		waiters: map[string]*waiter{"expired": w},
	}}
	if !p.remoteOpen(now.Add(-time.Nanosecond)) || p.remoteOpen(now) {
		t.Fatal("remote window must exclude its expiry instant")
	}
	if o.pendingQuestionLocked("session") != nil || o.state.takeWaiter("expired") != nil {
		t.Fatal("an expired waiter must be hidden from remote reads and ineligible for handoff")
	}
	if o.state.waiters["expired"] != w || o.state.current().Pending == nil {
		t.Fatal("expiry must leave fallback cleanup and the local pending question intact")
	}
	p.createdAt = now
	o.state.pending["question"] = p
	if o.pendingQuestionLocked("session") == nil {
		t.Fatal("an in-window question must be visible")
	}
	if o.state.takeWaiter("expired") != w || o.state.takeWaiter("expired") != nil {
		t.Fatal("an in-window waiter must be taken at most once")
	}
}
