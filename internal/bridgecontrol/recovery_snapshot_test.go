package bridgecontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestFailedSnapshotRetiresOnlyAfterAcknowledgement(t *testing.T) {
	c := newTestClient(t, "ws://unused.invalid/v1/control", "bri_valid", nil)
	c.revisions.Next("orphan")
	c.snapshotPending = map[string]snapshotRetirement{
		"snapshot-1": {failedRevisions: map[string]int64{"orphan": 1}},
	}
	c.retireSnapshot(ackPayload{MessageID: "snapshot-1", Result: "rejected"})
	if got := c.revisions.Current("orphan"); got != 1 {
		t.Fatalf("rejected snapshot retired revision: %d", got)
	}
	c.retireSnapshot(ackPayload{MessageID: "wrong-id", Result: "applied"})
	if got := c.revisions.Current("orphan"); got != 1 {
		t.Fatalf("unrelated ack retired revision: %d", got)
	}
	c.retireSnapshot(ackPayload{MessageID: "snapshot-1", Result: "applied"})
	if got := c.revisions.Current("orphan"); got != 0 {
		t.Fatalf("acknowledged failure retained revision: %d", got)
	}
	c.snapshotPending["full-live"] = snapshotRetirement{moreFailed: true}
	c.retireSnapshot(ackPayload{MessageID: "full-live", Result: "applied"})
	select {
	case <-c.reconcileCh:
		t.Fatal("full live-session snapshot scheduled an endless reconciliation")
	default:
	}
}

func TestLateFailedAcknowledgementsPreserveNewerRevision(t *testing.T) {
	c := newTestClient(t, "ws://unused.invalid/v1/control", "bri_valid", nil)
	c.revisions.Next("reused")
	c.snapshotPending = map[string]snapshotRetirement{
		"old-snapshot": {failedRevisions: map[string]int64{"reused": 1}},
	}
	c.failedEventPending = map[string]failedEventRetirement{
		"old-event": {sessionID: "reused", revision: 1},
	}
	c.revisions.Next("reused")
	c.retireSnapshot(ackPayload{MessageID: "old-snapshot", Result: "applied"})
	c.retireFailedEvent(ackPayload{MessageID: "old-event", Result: "applied"})
	if got := c.revisions.Current("reused"); got != 2 {
		t.Fatalf("late acknowledgement erased newer revision: %d", got)
	}
}

func TestFailedEventRequiresAppliedAcknowledgement(t *testing.T) {
	c := newTestClient(t, "ws://unused.invalid/v1/control", "bri_valid", nil)
	c.revisions.Next("failed")
	c.failedEventPending = map[string]failedEventRetirement{
		"lost-before-apply": {sessionID: "failed", revision: 1},
	}
	c.retireFailedEvent(ackPayload{MessageID: "lost-before-apply", Result: "rejected"})
	if got := c.revisions.Current("failed"); got != 1 {
		t.Fatalf("failed event retired without apply: %d", got)
	}
	c.failedEventPending = nil // Reconnect cannot receive the old connection's ack.
	if got := c.revisions.Current("failed"); got != 1 {
		t.Fatalf("unacknowledged failure missing from reconnect snapshot: %d", got)
	}
	c.failedEventPending = map[string]failedEventRetirement{
		"acknowledged": {sessionID: "failed", revision: 1},
	}
	c.retireFailedEvent(ackPayload{MessageID: "acknowledged", Result: "duplicate"})
	if got := c.revisions.Current("failed"); got != 0 {
		t.Fatalf("acknowledged failure retained revision: %d", got)
	}
}

func TestUnacknowledgedFailedEventReappearsOnReconnect(t *testing.T) {
	firstReady := make(chan struct{}, 1)
	secondSnapshot := make(chan envelope, 1)
	fs := newFakeServer(t, nil, func(conn *websocket.Conn, n int) {
		_, snapshot, err := serverHandshake(conn, 30)
		if err != nil {
			t.Errorf("handshake %d: %v", n, err)
			return
		}
		if n == 1 {
			firstReady <- struct{}{}
			event, readErr := serverReadEnvelope(conn)
			if readErr != nil {
				t.Errorf("failed event: %v", readErr)
				return
			}
			if event.Type != msgSessionStopped {
				t.Errorf("failed event type = %q", event.Type)
			}
			return // Drop the socket without acknowledging the terminal event.
		}
		secondSnapshot <- snapshot
	})
	defer fs.Close()
	var failed atomic.Bool
	c := newTestClient(t, fs.wsURL(), "bri_valid", func() []SessionSnapshot {
		status := StatusRunning
		if failed.Load() {
			status = StatusFailed
		}
		return []SessionSnapshot{{SessionID: "event-lost", Provider: "codex", ProjectID: "p1", Status: status, CreatedAt: time.Now()}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	c.Start(ctx)
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), testTimeout)
		defer closeCancel()
		_ = c.Close(closeCtx)
	}()
	select {
	case <-firstReady:
	case <-ctx.Done():
		t.Fatal("first connection not ready")
	}
	failed.Store(true)
	c.Notify(SessionSnapshot{SessionID: "event-lost", Provider: "codex", ProjectID: "p1", Status: StatusFailed, CreatedAt: time.Now()})
	select {
	case env := <-secondSnapshot:
		var payload sessionSnapshotPayload
		if err := json.Unmarshal(env.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Sessions) != 1 || payload.Sessions[0].Status != StatusFailed || payload.Sessions[0].Revision != 2 {
			t.Fatalf("reconnect did not reconcile lost failure: %+v", payload.Sessions)
		}
	case <-ctx.Done():
		t.Fatal("reconnect snapshot not received")
	}
}

func TestFailedSnapshotCapacityDrainsAfterAcknowledgement(t *testing.T) {
	first := make(chan envelope, 1)
	second := make(chan envelope, 1)
	fs := newFakeServer(t, nil, func(conn *websocket.Conn, _ int) {
		conn.SetReadLimit(maxMessageBytes)
		_, snap, err := serverHandshake(conn, 30)
		if err != nil {
			t.Errorf("handshake: %v", err)
			return
		}
		first <- snap
		snap, err = serverReadEnvelope(conn)
		if err != nil {
			t.Errorf("second snapshot: %v", err)
			return
		}
		second <- snap
		_ = serverWriteEnvelope(conn, msgAck, "srv-ack-second", ackPayload{MessageID: snap.MessageID, Result: "applied"})
	})
	defer fs.Close()
	snapshots := make([]SessionSnapshot, maxSnapshotSessions+3)
	snapshots[0] = SessionSnapshot{SessionID: "unknown-failure", Provider: "codex", ProjectID: "p1", Status: StatusFailed, CreatedAt: time.Now()}
	for i := 1; i < len(snapshots); i++ {
		snapshots[i] = SessionSnapshot{SessionID: fmt.Sprintf("failed-%03d", i-1), Provider: "codex", ProjectID: "p1", Status: StatusFailed, CreatedAt: time.Now()}
	}
	c := newTestClient(t, fs.wsURL(), "bri_valid", func() []SessionSnapshot { return snapshots })
	c.revisions = NewRevisionStore("")
	c.interactions = NewRevisionStore("")
	for _, s := range snapshots[1:] {
		c.revisions.Next(s.SessionID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	go func() { _ = c.connectAndServe(ctx) }()
	for index, ch := range []<-chan envelope{first, second} {
		select {
		case env := <-ch:
			if env.Type != msgSessionSnapshot {
				t.Fatalf("snapshot %d type = %q", index, env.Type)
			}
			var payload sessionSnapshotPayload
			if err := json.Unmarshal(env.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			want := maxSnapshotSessions
			if index == 1 {
				want = 2
			}
			if len(payload.Sessions) != want {
				t.Fatalf("snapshot %d has %d sessions, want %d", index, len(payload.Sessions), want)
			}
		case <-ctx.Done():
			t.Fatalf("snapshot %d was not sent", index)
		}
	}
	if snapshots[0].SessionID != "unknown-failure" {
		t.Fatalf("snapshot callback's reusable slice was mutated: %+v", snapshots[0])
	}
}

func TestDeferredFailureReconcilesAfterLiveSessionStops(t *testing.T) {
	firstReady := make(chan struct{}, 1)
	secondSnapshot := make(chan envelope, 1)
	fs := newFakeServer(t, nil, func(conn *websocket.Conn, _ int) {
		conn.SetReadLimit(maxMessageBytes)
		_, _, err := serverHandshake(conn, 30)
		if err != nil {
			t.Errorf("handshake: %v", err)
			return
		}
		firstReady <- struct{}{}
		event, err := serverReadEnvelope(conn)
		if err != nil || event.Type != msgSessionStopped {
			t.Errorf("stopped event: type=%q err=%v", event.Type, err)
			return
		}
		snapshot, err := serverReadEnvelope(conn)
		if err != nil {
			t.Errorf("follow-up snapshot: %v", err)
			return
		}
		secondSnapshot <- snapshot
	})
	defer fs.Close()
	var stopped atomic.Bool
	c := newTestClient(t, fs.wsURL(), "bri_valid", func() []SessionSnapshot {
		limit := maxSnapshotSessions
		if stopped.Load() {
			limit--
		}
		out := make([]SessionSnapshot, 0, limit+1)
		for i := 0; i < limit; i++ {
			out = append(out, SessionSnapshot{SessionID: fmt.Sprintf("live-%03d", i), Provider: "codex", ProjectID: "p1", Status: StatusRunning, CreatedAt: time.Now()})
		}
		return append(out, SessionSnapshot{SessionID: "deferred-failure", Provider: "codex", ProjectID: "p1", Status: StatusFailed, CreatedAt: time.Now()})
	})
	c.revisions.Next("deferred-failure")
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	c.Start(ctx)
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), testTimeout)
		defer closeCancel()
		_ = c.Close(closeCtx)
	}()
	select {
	case <-firstReady:
	case <-ctx.Done():
		t.Fatal("first snapshot not acknowledged")
	}
	stopped.Store(true)
	c.Notify(SessionSnapshot{SessionID: fmt.Sprintf("live-%03d", maxSnapshotSessions-1), Provider: "codex", ProjectID: "p1", Status: StatusStopped, CreatedAt: time.Now()})
	select {
	case env := <-secondSnapshot:
		if env.Type != msgSessionSnapshot {
			t.Fatalf("follow-up type = %q", env.Type)
		}
		var payload sessionSnapshotPayload
		if err := json.Unmarshal(env.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Sessions) != maxSnapshotSessions || payload.Sessions[len(payload.Sessions)-1].SessionID != "deferred-failure" {
			t.Fatalf("deferred failure absent after capacity opened: count=%d", len(payload.Sessions))
		}
	case <-ctx.Done():
		t.Fatal("deferred failure was not reconciled")
	}
}

func TestSnapshotAcknowledgementClearsSupersededFailedEvents(t *testing.T) {
	c := newTestClient(t, "ws://unused.invalid/v1/control", "bri_valid", nil)
	c.revisions.Next("failed")
	c.failedEventPending = map[string]failedEventRetirement{
		"older": {sessionID: "failed", revision: 1},
		"newer": {sessionID: "failed", revision: 2},
	}
	c.snapshotPending = map[string]snapshotRetirement{
		"snapshot": {failedRevisions: map[string]int64{"failed": 1}},
	}
	c.retireSnapshot(ackPayload{MessageID: "snapshot", Result: "applied"})
	if _, ok := c.failedEventPending["older"]; ok {
		t.Fatal("superseded failed event still pending")
	}
	if _, ok := c.failedEventPending["newer"]; !ok {
		t.Fatal("newer failed event was removed")
	}
}

func TestFailedEventAckFreesCapacityBeforeSnapshotAck(t *testing.T) {
	c := newTestClient(t, "ws://unused.invalid/v1/control", "bri_valid", nil)
	c.revisions.Next("new-failure")
	c.deferredFailed = true
	c.failedEventPending = map[string]failedEventRetirement{
		"event": {sessionID: "new-failure", revision: 1},
	}
	c.snapshotPending = map[string]snapshotRetirement{
		"snapshot": {failedRevisions: map[string]int64{"new-failure": 1}, moreFailed: true},
	}
	c.retireFailedEvent(ackPayload{MessageID: "event", Result: "applied"})
	select {
	case <-c.reconcileCh:
	case <-time.After(time.Second):
		t.Fatal("event acknowledgement did not schedule deferred failure")
	}
	c.retireSnapshot(ackPayload{MessageID: "snapshot", Result: "applied"})
	if got := c.revisions.Current("new-failure"); got != 0 {
		t.Fatalf("acknowledged failed event retained revision: %d", got)
	}
}
