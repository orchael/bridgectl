package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

func TestMatchingLiveSessions(t *testing.T) {
	dir := t.TempDir()
	other := t.TempDir()
	older := timestamppb.New(time.Unix(10, 0))
	newer := timestamppb.New(time.Unix(20, 0))
	sessions := []*bridgev1.GetSessionResponse{
		{SessionId: "old", RepoPath: dir, Status: bridgev1.SessionStatus_SESSION_STATUS_RUNNING, CreatedAt: older},
		{SessionId: "stopped", RepoPath: dir, Status: bridgev1.SessionStatus_SESSION_STATUS_STOPPED},
		{SessionId: "elsewhere", RepoPath: other, Status: bridgev1.SessionStatus_SESSION_STATUS_RUNNING},
		{SessionId: "new", RepoPath: filepath.Join(dir, "."), Status: bridgev1.SessionStatus_SESSION_STATUS_ATTACHED, CreatedAt: newer},
	}
	got := matchingLiveSessions(sessions, dir)
	if len(got) != 2 || got[0].GetSessionId() != "new" || got[1].GetSessionId() != "old" {
		t.Fatalf("matching sessions = %v, want new then old", got)
	}
}

func TestAttachExistingSessionChecksBridgePolicy(t *testing.T) {
	t.Run("required enrollment missing", func(t *testing.T) {
		t.Setenv("BRIDGECTL_STATE_DIR", t.TempDir())
		err := attachExistingSession(&cobra.Command{}, resolvedLaunch{BridgeRequired: true}, launchChoice{sessionID: "existing"})
		if err == nil || !strings.Contains(err.Error(), "enrollment is missing") {
			t.Fatalf("existing session bypassed required Bridge enrollment: %v", err)
		}
	})

	t.Run("enrolled origin differs", func(t *testing.T) {
		t.Setenv("BRIDGECTL_STATE_DIR", t.TempDir())
		metadataPath, _ := bridgeStatePaths()
		if err := atomicJSON(metadataPath, bridgeEnrollment{BridgeURL: "https://one.example"}); err != nil {
			t.Fatal(err)
		}
		err := attachExistingSession(&cobra.Command{}, resolvedLaunch{BridgeURL: "https://two.example"}, launchChoice{sessionID: "existing"})
		if err == nil || !strings.Contains(err.Error(), "enrolled with") {
			t.Fatalf("existing session bypassed Bridge origin: %v", err)
		}
	})
}

func TestPromptLiveSession(t *testing.T) {
	sessions := []*bridgev1.GetSessionResponse{
		{SessionId: "free", Provider: "codex", Status: bridgev1.SessionStatus_SESSION_STATUS_RUNNING},
		{SessionId: "busy", Provider: "codex", Status: bridgev1.SessionStatus_SESSION_STATUS_ATTACHED, ActiveWriterClientId: "hidden-client", Interaction: &bridgev1.SessionInteraction{State: "working"}},
	}
	tests := []struct {
		name      string
		input     string
		sessionID string
		role      bridgev1.AttachRole
		takeOver  bool
		cancel    bool
	}{
		{name: "new", input: "n\n"},
		{name: "attach free", input: "1\n", sessionID: "free", role: bridgev1.AttachRole_ATTACH_ROLE_WRITER},
		{name: "observe busy", input: "2\no\n", sessionID: "busy", role: bridgev1.AttachRole_ATTACH_ROLE_OBSERVER},
		{name: "take over busy", input: "2\nt\n", sessionID: "busy", role: bridgev1.AttachRole_ATTACH_ROLE_WRITER, takeOver: true},
		{name: "cancel", input: "c\n", cancel: true},
		{name: "end of input", input: "", cancel: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			got, err := promptLiveSession(strings.NewReader(tt.input), &out, "/workspace", sessions)
			if (err != nil) != tt.cancel {
				t.Fatalf("prompt error = %v, cancel = %v", err, tt.cancel)
			}
			if got.sessionID != tt.sessionID || got.role != tt.role || got.takeOver != tt.takeOver {
				t.Fatalf("choice = %+v, want session=%q role=%v takeOver=%v", got, tt.sessionID, tt.role, tt.takeOver)
			}
			text := out.String()
			if !strings.Contains(text, "working") || !strings.Contains(text, "controlled") || strings.Contains(text, "hidden-client") {
				t.Fatalf("status display = %q", text)
			}
		})
	}
}
