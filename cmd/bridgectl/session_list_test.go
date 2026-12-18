package main

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/protobuf/types/known/timestamppb"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

func TestSessionListProjectFlagDefaultsToAllProjects(t *testing.T) {
	flag := newSessionListCmd().Flags().Lookup("project")
	if assert.NotNil(t, flag) {
		assert.Empty(t, flag.DefValue, "omitting --project must list every project, not just local")
	}
}

func listedSession(id, project string, created time.Time) *bridgev1.GetSessionResponse {
	return &bridgev1.GetSessionResponse{
		SessionId:   id,
		ProjectId:   project,
		Provider:    "claude",
		Status:      bridgev1.SessionStatus_SESSION_STATUS_RUNNING,
		CreatedAt:   timestamppb.New(created),
		Interaction: &bridgev1.SessionInteraction{State: "idle"},
	}
}

func TestWriteSessionList(t *testing.T) {
	base := time.Date(2026, 12, 18, 9, 0, 0, 0, time.Local)
	header := "SESSION ID                            PROVIDER    STATUS      INTERACTION             CREATED\n"
	row := padRow
	sessions := func() []*bridgev1.GetSessionResponse {
		return []*bridgev1.GetSessionResponse{
			listedSession("web-2", "web", base.Add(3*time.Minute)),
			listedSession("local-1", "local", base.Add(2*time.Minute)),
			listedSession("web-1", "web", base.Add(time.Minute)),
			listedSession("orphan", "", base),
		}
	}

	tests := []struct {
		name     string
		sessions []*bridgev1.GetSessionResponse
		grouped  bool
		want     string
	}{
		{
			name:     "grouped by project, projects sorted, sessions oldest first",
			sessions: sessions(),
			grouped:  true,
			want: "PROJECT: (no project) (1 session)\n" + header + row("orphan", base) +
				"\nPROJECT: local (1 session)\n" + header + row("local-1", base.Add(2*time.Minute)) +
				"\nPROJECT: web (2 sessions)\n" + header + row("web-1", base.Add(time.Minute)) + row("web-2", base.Add(3*time.Minute)),
		},
		{
			name:     "single project keeps the flat table",
			sessions: []*bridgev1.GetSessionResponse{listedSession("web-2", "web", base.Add(time.Minute)), listedSession("web-1", "web", base)},
			grouped:  false,
			want:     header + row("web-1", base) + row("web-2", base.Add(time.Minute)),
		},
		{
			name:    "no sessions",
			grouped: true,
			want:    "No active sessions.\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			writeSessionList(&out, tt.sessions, tt.grouped)
			assert.Equal(t, tt.want, out.String())
		})
	}
}

func padRow(id string, at time.Time) string {
	var b bytes.Buffer
	b.WriteString(id)
	for b.Len() < 36 {
		b.WriteByte(' ')
	}
	b.WriteString("  claude      running     idle                    " + at.UTC().Format("15:04:05") + "\n")
	return b.String()
}
