package bridge

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type timeoutJournal struct {
	*BoltSessionStore
	failed    chan struct{}
	available chan struct{}
}

func (j *timeoutJournal) AppendAgentEvent(event AgentEvent) (AgentEvent, error) {
	if event.Type == "agent.error" {
		select {
		case <-j.available:
		default:
			select {
			case j.failed <- struct{}{}:
			default:
			}
			return AgentEvent{}, errors.New("journal unavailable")
		}
	}
	return j.BoltSessionStore.AppendAgentEvent(event)
}

func TestTerminalTimeoutPersistence(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
	}{
		{"recover stop", true},
		{"recover interrupt", false},
		{"new stop revision", true},
		{"new interrupt revision", false},
		{"late completion", true},
		{"session stopped", false},
		{"shutdown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			journal := &timeoutJournal{db, make(chan struct{}, 1), make(chan struct{})}
			turn := &terminalTurnCorrelation{turnID: "t", promptID: "p", taskID: "task", stopPending: tc.stop,
				stopRevision: 1, interruptRequested: !tc.stop, interruptRevision: 1}
			ms := &managedSession{terminalTurn: turn, info: SessionInfo{SessionID: "s", Provider: "claude", State: SessionStateRunning}}
			sup := &Supervisor{store: journal, sessions: map[string]*managedSession{"s": ms}, done: make(chan struct{})}
			defer sup.closeOnce.Do(func() { close(sup.done) })
			event := AgentEvent{SessionID: "s", TurnID: "t", Provider: "claude", Source: "observation", Type: "turn.started"}
			_, err = sup.AppendAgentEvent(event)
			require.NoError(t, err)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				sup.recordTerminalTimeout("s", "t", 1, tc.stop)
			}()
			select {
			case <-journal.failed:
			case <-time.After(3 * time.Second):
				t.Fatal("timeout event was never attempted")
			}
			result, err := sup.GetAgentTurnResult("s", "t")
			require.NoError(t, err)
			require.Equal(t, "unknown", result.Status)
			require.Equal(t, uint64(1), result.LastSequence)

			wantSeq, wantStatus := uint64(1), "unknown"
			ms.mu.Lock()
			switch tc.name {
			case "new stop revision":
				turn.stopRevision++
			case "new interrupt revision":
				turn.interruptRevision++
			case "late completion":
				ms.terminalTurn = nil
				event.Type = "turn.completed"
				_, err = sup.AppendAgentEvent(event)
				wantSeq, wantStatus = 2, "completed"
			case "session stopped":
				ms.info.State = SessionStateStopped
			case "shutdown":
				sup.closeOnce.Do(func() { close(sup.done) })
			default:
				wantSeq = 2
			}
			close(journal.available)
			ms.mu.Unlock()
			require.NoError(t, err)
			select {
			case <-finished:
			case <-time.After(3 * time.Second):
				t.Fatal("timeout journal retry did not stop")
			}
			result, err = sup.GetAgentTurnResult("s", "t")
			require.NoError(t, err)
			require.Equal(t, wantStatus, result.Status)
			require.Equal(t, wantSeq, result.LastSequence)
			if wantSeq == 2 && wantStatus == "unknown" {
				page, err := sup.GetAgentEvents("s", 1, 10)
				require.NoError(t, err)
				require.Len(t, page.Events, 1)
				code := "terminal_interrupt_unconfirmed"
				if tc.stop {
					code = "terminal_stop_unconfirmed"
				}
				require.Equal(t, code, page.Events[0].Payload["code"])
				require.Same(t, turn, ms.terminalTurn)
			}
		})
	}
}
