package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

type fakeUpdateServer struct {
	sessions    []*bridgev1.GetSessionResponse
	listErr     error
	running     bool
	version     string
	installed   string
	service     serverService
	detectErr   error
	restartErr  error
	comesBackAs string
	restarted   []serverService
}

func (f *fakeUpdateServer) install(t *testing.T) {
	t.Helper()
	saved := []any{updateListSessions, updateServerVersion, updateInstalledVersion, updateDetectService, updateRestartService, updateRestartWait, updateRestartPollPeriod}
	t.Cleanup(func() {
		updateListSessions = saved[0].(func(context.Context) ([]*bridgev1.GetSessionResponse, error))
		updateServerVersion = saved[1].(func(context.Context) (string, bool))
		updateInstalledVersion = saved[2].(func(context.Context) (string, error))
		updateDetectService = saved[3].(func(context.Context) (serverService, error))
		updateRestartService = saved[4].(func(*cobra.Command, serverService) error)
		updateRestartWait = saved[5].(time.Duration)
		updateRestartPollPeriod = saved[6].(time.Duration)
	})
	updateListSessions = func(context.Context) ([]*bridgev1.GetSessionResponse, error) { return f.sessions, f.listErr }
	updateServerVersion = func(context.Context) (string, bool) { return f.version, f.running }
	updateInstalledVersion = func(context.Context) (string, error) { return f.installed, nil }
	updateDetectService = func(context.Context) (serverService, error) { return f.service, f.detectErr }
	updateRestartService = func(_ *cobra.Command, svc serverService) error {
		f.restarted = append(f.restarted, svc)
		if f.restartErr != nil {
			return f.restartErr
		}
		f.version = f.comesBackAs
		return nil
	}
	updateRestartWait = 50 * time.Millisecond
	updateRestartPollPeriod = 5 * time.Millisecond
}

func testUpdateCommand() (*cobra.Command, *bytes.Buffer) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	return cmd, &out
}

func session(id string, status bridgev1.SessionStatus) *bridgev1.GetSessionResponse {
	return &bridgev1.GetSessionResponse{SessionId: id, Provider: "claude", Status: status, ProjectId: "local"}
}

func TestCheckActiveSessionsBeforeUpdate(t *testing.T) {
	tests := []struct {
		name     string
		sessions []*bridgev1.GetSessionResponse
		listErr  error
		force    bool
		wantErr  string
		wantOut  string
	}{
		{name: "no server or no sessions"},
		{name: "only finished sessions", sessions: []*bridgev1.GetSessionResponse{session("s1", bridgev1.SessionStatus_SESSION_STATUS_STOPPED), session("s2", bridgev1.SessionStatus_SESSION_STATUS_FAILED)}},
		{name: "active session aborts", sessions: []*bridgev1.GetSessionResponse{session("s1", bridgev1.SessionStatus_SESSION_STATUS_RUNNING), session("s2", bridgev1.SessionStatus_SESSION_STATUS_STOPPED)}, wantErr: "1 active session(s)", wantOut: "s1"},
		{name: "every non-terminal status counts", sessions: []*bridgev1.GetSessionResponse{session("a", bridgev1.SessionStatus_SESSION_STATUS_STARTING), session("b", bridgev1.SessionStatus_SESSION_STATUS_ATTACHED), session("c", bridgev1.SessionStatus_SESSION_STATUS_STOPPING)}, wantErr: "3 active session(s)"},
		{name: "force continues past active sessions", sessions: []*bridgev1.GetSessionResponse{session("s1", bridgev1.SessionStatus_SESSION_STATUS_ATTACHED)}, force: true, wantOut: "will end 1 active session(s)"},
		{name: "list failure aborts", listErr: errors.New("boom"), wantErr: "--force"},
		{name: "force continues past list failure", listErr: errors.New("boom"), force: true, wantOut: "could not list sessions"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			(&fakeUpdateServer{sessions: tt.sessions, listErr: tt.listErr}).install(t)
			cmd, out := testUpdateCommand()
			err := checkActiveSessionsBeforeUpdate(cmd, tt.force)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
			if !strings.Contains(out.String(), tt.wantOut) {
				t.Fatalf("output = %q, want containing %q", out.String(), tt.wantOut)
			}
		})
	}
}

func TestRestartServerAfterUpdate(t *testing.T) {
	systemd := serverService{kind: "systemd", name: "bridge.service"}
	tests := []struct {
		name        string
		srv         fakeUpdateServer
		wantRestart bool
		wantErr     string
		wantOut     string
	}{
		{name: "no server running", srv: fakeUpdateServer{installed: "1.8.0"}, wantOut: "No bridgectl server is running"},
		{name: "already on new version", srv: fakeUpdateServer{installed: "1.8.0", running: true, version: "1.8.0"}, wantOut: "already running 1.8.0"},
		{name: "restarts old server", srv: fakeUpdateServer{installed: "1.8.0", running: true, version: "1.6.0", service: systemd, comesBackAs: "1.8.0"}, wantRestart: true, wantOut: "is running 1.8.0"},
		{name: "server comes back on old version", srv: fakeUpdateServer{installed: "1.8.0", running: true, version: "1.6.0", service: systemd, comesBackAs: "1.6.0"}, wantRestart: true, wantErr: "running 1.6.0, not 1.8.0"},
		{name: "restart failure", srv: fakeUpdateServer{installed: "1.8.0", running: true, version: "1.6.0", service: systemd, restartErr: errors.New("unit failed")}, wantRestart: true, wantErr: "unit failed"},
		{name: "service detection failure", srv: fakeUpdateServer{installed: "1.8.0", running: true, version: "1.6.0", detectErr: errors.New("both active")}, wantErr: "both active"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := tt.srv
			srv.install(t)
			cmd, out := testUpdateCommand()
			err := restartServerAfterUpdate(cmd)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
			if got := len(srv.restarted) > 0; got != tt.wantRestart {
				t.Fatalf("restarted = %v, want %v", srv.restarted, tt.wantRestart)
			}
			if tt.wantRestart && srv.restarted[0] != tt.srv.service {
				t.Fatalf("restarted %v, want %v", srv.restarted[0], tt.srv.service)
			}
			if !strings.Contains(out.String(), tt.wantOut) {
				t.Fatalf("output = %q, want containing %q", out.String(), tt.wantOut)
			}
		})
	}
}

func TestUpdateCommandAbortsOnActiveSessionsBeforeUpgrading(t *testing.T) {
	srv := &fakeUpdateServer{sessions: []*bridgev1.GetSessionResponse{session("s1", bridgev1.SessionStatus_SESSION_STATUS_RUNNING)}}
	srv.install(t)
	// An empty PATH makes any upgrade attempt fail with a different error, so
	// reaching the session error proves the check runs first.
	t.Setenv("PATH", t.TempDir())
	cmd := newUpdateCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--config", filepath.Join(t.TempDir(), "missing.yaml")})
	err := cmd.ExecuteContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), "active session") {
		t.Fatalf("error = %v, want active-session abort", err)
	}
	if len(srv.restarted) != 0 {
		t.Fatalf("restarted %v despite abort", srv.restarted)
	}
}

func TestLoadUpdateConfigCanDisableDoctor(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".bridgectl.yaml")
	if err := os.WriteFile(path, []byte("version: 1\nupdate:\n  doctor: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadUpdateConfig(path)
	if err != nil || cfg.Doctor {
		t.Fatalf("config = %+v, %v", cfg, err)
	}
}

func TestParseVersionOutput(t *testing.T) {
	for in, want := range map[string]string{"bridgectl version 1.8.0\n": "1.8.0", "bridgectl version v2.0.0-rc.1": "2.0.0-rc.1", "1.2.3": "1.2.3"} {
		got, err := parseVersionOutput(in)
		if err != nil || got != want {
			t.Fatalf("parseVersionOutput(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := parseVersionOutput("  "); err == nil {
		t.Fatal("empty output parsed")
	}
}

func TestServerServiceString(t *testing.T) {
	for svc, want := range map[serverService]string{
		{kind: "systemd", name: "bridgectl.service"}: "systemctl --user restart bridgectl.service",
		{kind: "launchd", name: "/p.plist"}:          "launch agent " + launchAgentLabel,
		{}:                                           "bridgectl server stop/start",
	} {
		if got := svc.String(); got != want {
			t.Fatalf("%+v.String() = %q, want %q", svc, got, want)
		}
	}
}

func writeFakeCommand(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestInstalledBridgectlVersionRunsBinaryOnPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command fixture")
	}
	bin := t.TempDir()
	writeFakeCommand(t, bin, "bridgectl", "[ \"$1\" = --version ] && echo 'bridgectl version 1.8.0'\n")
	t.Setenv("PATH", bin)
	got, err := installedBridgectlVersion(context.Background())
	if err != nil || got != "1.8.0" {
		t.Fatalf("installedBridgectlVersion = %q, %v", got, err)
	}
}

func TestRestartServerServiceSystemd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command fixture")
	}
	bin := t.TempDir()
	logPath := filepath.Join(bin, "systemctl.log")
	writeFakeCommand(t, bin, "systemctl", "echo \"$*\" >> '"+logPath+"'\n")
	t.Setenv("PATH", bin)
	cmd, _ := testUpdateCommand()
	if err := restartServerService(cmd, serverService{kind: "systemd", name: "bridgectl.service"}); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(log); got != "--user daemon-reload\n--user restart bridgectl.service\n" {
		t.Fatalf("systemctl calls = %q", got)
	}
}

func TestDetectServerServiceSystemd(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd detection is Linux-only")
	}
	tests := []struct {
		name    string
		active  string // space-separated units that report active
		want    serverService
		wantErr string
	}{
		{name: "no active unit"},
		{name: "package unit", active: "bridge.service", want: serverService{kind: "systemd", name: "bridge.service"}},
		{name: "ai-desktop unit", active: "bridgectl.service", want: serverService{kind: "systemd", name: "bridgectl.service"}},
		{name: "both active", active: "bridge.service bridgectl.service", wantErr: "both"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			// Args: --user is-active --quiet <unit>
			writeFakeCommand(t, bin, "systemctl", "for u in "+tt.active+"; do [ \"$4\" = \"$u\" ] && exit 0; done\nexit 3\n")
			t.Setenv("PATH", bin)
			got, err := detectServerService(context.Background())
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("detectServerService = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}
