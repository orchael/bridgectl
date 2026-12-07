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

// fakeUpdateServer stands in for the local server and its supervisor.
type fakeUpdateServer struct {
	state       serverSnapshot
	probeErr    error
	sessions    []*bridgev1.GetSessionResponse
	listErr     error
	installed   string
	services    map[int]serverService
	serviceErr  error
	restartErr  error
	comesBackAs serverSnapshot
	restarted   []serverService
	// afterInstall, when set, replaces state once the first probe after
	// prepareUpdate runs, simulating what the package manager did.
	afterInstall *serverSnapshot
	// sessionsAfterInstall replaces sessions the same way.
	sessionsAfterInstall []*bridgev1.GetSessionResponse
	// probeErrAfterInstall makes probes after the install fail.
	probeErrAfterInstall error
}

func (f *fakeUpdateServer) install(t *testing.T) {
	t.Helper()
	probe, acquire, list, version, service, restart := updateProbeServer, updateAcquireLease, updateListSessions, updateInstalledVersion, updateServiceForPID, updateRestartService
	wait, poll, floor := updateRestartWait, updateRestartPollPeriod, updateSafeguardVersion
	t.Cleanup(func() {
		updateProbeServer, updateAcquireLease, updateListSessions, updateInstalledVersion, updateServiceForPID, updateRestartService = probe, acquire, list, version, service, restart
		updateRestartWait, updateRestartPollPeriod, updateSafeguardVersion = wait, poll, floor
	})
	// The fixtures use small versions; the safeguard floor has its own cases.
	updateSafeguardVersion = "1.5.0"
	updateProbeServer = func(context.Context) (serverSnapshot, error) { return f.state, f.probeErr }
	updateAcquireLease = func() (func(), error) { return func() {}, nil }
	updateListSessions = func(context.Context) ([]*bridgev1.GetSessionResponse, error) { return f.sessions, f.listErr }
	updateInstalledVersion = func(context.Context, string) (string, error) { return f.installed, nil }
	updateServiceForPID = func(_ context.Context, pid int) (serverService, error) { return f.services[pid], f.serviceErr }
	updateRestartService = func(_ *cobra.Command, svc serverService) error {
		f.restarted = append(f.restarted, svc)
		if f.restartErr != nil {
			return f.restartErr
		}
		f.state = f.comesBackAs
		f.probeErr = nil
		return nil
	}
	updateRestartWait = 50 * time.Millisecond
	updateRestartPollPeriod = 5 * time.Millisecond
}

// simulateInstall applies what the package manager did to the server.
func (f *fakeUpdateServer) simulateInstall() {
	if f.afterInstall != nil {
		f.state = *f.afterInstall
	}
	if f.sessionsAfterInstall != nil {
		f.sessions = f.sessionsAfterInstall
	}
	if f.probeErrAfterInstall != nil {
		f.probeErr = f.probeErrAfterInstall
	}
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

func running(version string, pid int) serverSnapshot {
	return serverSnapshot{running: true, responding: true, version: version, pid: pid}
}

func TestPrepareUpdate(t *testing.T) {
	systemd := serverService{kind: "systemd", name: "bridge.service"}
	tests := []struct {
		name        string
		srv         fakeUpdateServer
		force       bool
		wantErr     string
		wantOut     string
		wantService serverService
	}{
		{name: "no server"},
		{name: "only finished sessions", srv: fakeUpdateServer{state: running("1.6.0", 10), sessions: []*bridgev1.GetSessionResponse{session("s1", bridgev1.SessionStatus_SESSION_STATUS_STOPPED), session("s2", bridgev1.SessionStatus_SESSION_STATUS_FAILED)}}},
		{name: "active session aborts", srv: fakeUpdateServer{state: running("1.6.0", 10), sessions: []*bridgev1.GetSessionResponse{session("s1", bridgev1.SessionStatus_SESSION_STATUS_RUNNING)}}, wantErr: "1 active session(s)", wantOut: "s1"},
		{name: "every non-terminal status counts", srv: fakeUpdateServer{state: running("1.6.0", 10), sessions: []*bridgev1.GetSessionResponse{session("a", bridgev1.SessionStatus_SESSION_STATUS_STARTING), session("b", bridgev1.SessionStatus_SESSION_STATUS_ATTACHED), session("c", bridgev1.SessionStatus_SESSION_STATUS_STOPPING)}}, wantErr: "3 active session(s)"},
		{name: "force continues past active sessions", srv: fakeUpdateServer{state: running("1.6.0", 10), sessions: []*bridgev1.GetSessionResponse{session("s1", bridgev1.SessionStatus_SESSION_STATUS_ATTACHED)}}, force: true, wantOut: "will end 1 active session(s)"},
		{name: "list failure aborts", srv: fakeUpdateServer{state: running("1.6.0", 10), listErr: errors.New("boom")}, wantErr: "--force"},
		{name: "force continues past list failure", srv: fakeUpdateServer{state: running("1.6.0", 10), listErr: errors.New("boom")}, force: true, wantOut: "could not list sessions"},
		{name: "unresponsive server aborts", srv: fakeUpdateServer{state: serverSnapshot{running: true, pid: 10}, probeErr: errors.New("not responding")}, wantErr: "not responding"},
		{name: "force continues past unresponsive server", srv: fakeUpdateServer{state: serverSnapshot{running: true, pid: 10}, probeErr: errors.New("not responding"), services: map[int]serverService{10: systemd}}, force: true, wantOut: "not responding", wantService: systemd},
		{name: "records owning service", srv: fakeUpdateServer{state: running("1.6.0", 10), services: map[int]serverService{10: systemd}}, wantService: systemd},
		{name: "service lookup failure aborts", srv: fakeUpdateServer{state: running("1.6.0", 10), serviceErr: errors.New("cgroup unreadable")}, wantErr: "cgroup unreadable"},
		{name: "server older than safeguards aborts", srv: fakeUpdateServer{state: running("1.4.9", 10)}, wantErr: "predates the update safeguards"},
		{name: "dev server cannot vouch for safeguards", srv: fakeUpdateServer{state: running("", 10)}, wantErr: "unknown (dev build)"},
		{name: "force continues past older server", srv: fakeUpdateServer{state: running("1.4.9", 10), services: map[int]serverService{10: systemd}}, force: true, wantOut: "predates the update safeguards", wantService: systemd},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := tt.srv
			srv.install(t)
			cmd, out := testUpdateCommand()
			plan, err := prepareUpdate(cmd, tt.force)
			if plan.release != nil {
				defer plan.release()
			}
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
			if !strings.Contains(out.String(), tt.wantOut) {
				t.Fatalf("output = %q, want containing %q", out.String(), tt.wantOut)
			}
			if err == nil && plan.service != tt.wantService {
				t.Fatalf("service = %+v, want %+v", plan.service, tt.wantService)
			}
		})
	}
}

func TestRestartServerAfterUpdate(t *testing.T) {
	systemd := serverService{kind: "systemd", name: "bridge.service"}
	launchd := serverService{kind: "launchd", name: "/agent.plist"}
	stopped := serverSnapshot{}
	replaced := running("1.6.0", 12)
	replacedUnresponsive := serverSnapshot{running: true, pid: 12}
	tests := []struct {
		name        string
		srv         fakeUpdateServer
		force       bool
		wantRestart []serverService
		wantErr     string
		wantOut     string
	}{
		{name: "no server running", srv: fakeUpdateServer{installed: "1.8.0"}, wantOut: "No bridgectl server is running"},
		{name: "already on new version", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.8.0", 10)}, wantOut: "already running 1.8.0"},
		{name: "force restarts verified service when health probe fails", srv: fakeUpdateServer{installed: "1.8.0", state: serverSnapshot{running: true, pid: 10}, probeErr: errors.New("probe failed"), services: map[int]serverService{10: systemd}, comesBackAs: running("1.8.0", 11)}, force: true, wantRestart: []serverService{systemd}, wantOut: "Restarting bridgectl server"},
		{name: "restarts owning unit", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10), services: map[int]serverService{10: systemd}, comesBackAs: running("1.8.0", 11)}, wantRestart: []serverService{systemd}, wantOut: "is running 1.8.0"},
		{name: "restores server the package manager stopped", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10), services: map[int]serverService{10: launchd}, afterInstall: &stopped, comesBackAs: running("1.8.0", 11)}, wantRestart: []serverService{launchd}, wantOut: "stopped during the package update"},
		{name: "unmanaged server is not restarted", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10)}, wantErr: "pid 10) is not run by"},
		{name: "unverified replacement server is not restarted", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10), services: map[int]serverService{10: systemd}, afterInstall: &replaced}, wantErr: "pid 12) is not run by"},
		{name: "force does not restart service for unverified replacement", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10), services: map[int]serverService{10: systemd}, afterInstall: &replacedUnresponsive, probeErrAfterInstall: errors.New("probe failed")}, force: true, wantErr: "pid 12) is not run by"},
		{name: "sessions started during install block restart", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10), services: map[int]serverService{10: systemd}, sessionsAfterInstall: []*bridgev1.GetSessionResponse{session("late", bridgev1.SessionStatus_SESSION_STATUS_RUNNING)}}, wantErr: "started during the update", wantOut: "late"},
		{name: "force restarts despite late sessions", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10), services: map[int]serverService{10: systemd}, sessionsAfterInstall: []*bridgev1.GetSessionResponse{session("late", bridgev1.SessionStatus_SESSION_STATUS_RUNNING)}, comesBackAs: running("1.8.0", 11)}, force: true, wantRestart: []serverService{systemd}},
		{name: "server comes back on old version", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10), services: map[int]serverService{10: systemd}, comesBackAs: running("1.6.0", 11)}, wantRestart: []serverService{systemd}, wantErr: "running 1.6.0, not 1.8.0"},
		{name: "server never comes back", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10), services: map[int]serverService{10: systemd}}, wantRestart: []serverService{systemd}, wantErr: "did not come back"},
		{name: "restart failure", srv: fakeUpdateServer{installed: "1.8.0", state: running("1.6.0", 10), services: map[int]serverService{10: systemd}, restartErr: errors.New("unit failed")}, wantRestart: []serverService{systemd}, wantErr: "unit failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := tt.srv
			srv.install(t)
			cmd, out := testUpdateCommand()
			plan, err := prepareUpdate(cmd, true)
			if err != nil {
				t.Fatal(err)
			}
			srv.simulateInstall()
			err = restartServerAfterUpdate(cmd, plan, "/usr/bin/bridgectl", tt.force)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
			if len(srv.restarted) != len(tt.wantRestart) || (len(tt.wantRestart) > 0 && srv.restarted[0] != tt.wantRestart[0]) {
				t.Fatalf("restarted = %v, want %v", srv.restarted, tt.wantRestart)
			}
			if !strings.Contains(out.String(), tt.wantOut) {
				t.Fatalf("output = %q, want containing %q", out.String(), tt.wantOut)
			}
		})
	}
}

func TestUpdateCommandAbortsOnActiveSessionsBeforeUpgrading(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command fixture")
	}
	srv := &fakeUpdateServer{state: running("1.6.0", 10), sessions: []*bridgev1.GetSessionResponse{session("s1", bridgev1.SessionStatus_SESSION_STATUS_RUNNING)}}
	srv.install(t)
	// Make this binary look apt-owned; apt-get would record any upgrade.
	bin := t.TempDir()
	logPath := filepath.Join(bin, "apt.log")
	writeFakeCommand(t, bin, "dpkg-query", "echo 'bridgectl: /usr/bin/bridgectl'\n")
	writeFakeCommand(t, bin, "apt-get", "echo \"$*\" >> '"+logPath+"'\n")
	t.Setenv("PATH", bin)
	cmd := newUpdateCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--config", filepath.Join(t.TempDir(), "missing.yaml")})
	err := cmd.ExecuteContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), "active session") {
		t.Fatalf("error = %v, want active-session abort", err)
	}
	if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("apt-get ran despite active sessions")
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
		{}:                                           "no service",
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

func TestBinaryVersionRunsGivenBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command fixture")
	}
	bin := t.TempDir()
	writeFakeCommand(t, bin, "bridgectl", "[ \"$1\" = --version ] && echo 'bridgectl version 1.8.0'\n")
	// A different bridgectl earlier on PATH must not be consulted.
	shadow := t.TempDir()
	writeFakeCommand(t, shadow, "bridgectl", "echo 'bridgectl version 9.9.9'\n")
	t.Setenv("PATH", shadow)
	got, err := binaryVersion(context.Background(), filepath.Join(bin, "bridgectl"))
	if err != nil || got != "1.8.0" {
		t.Fatalf("binaryVersion = %q, %v", got, err)
	}
}

func TestPackageBinaryAptRequiresOwnership(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell command fixture")
	}
	for _, tt := range []struct {
		name    string
		owner   string
		wantErr bool
	}{
		{name: "owned", owner: "bridgectl"},
		{name: "not owned", owner: "something-else", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			writeFakeCommand(t, bin, "dpkg-query", "echo '"+tt.owner+": '\"$2\"\n")
			t.Setenv("PATH", bin)
			got, err := packageBinary(context.Background(), "apt")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("packageBinary = %q, want error", got)
				}
				return
			}
			exe, _ := os.Executable()
			want, _ := filepath.EvalSymlinks(exe)
			if err != nil || got != want {
				t.Fatalf("packageBinary = %q, %v; want %q", got, err, want)
			}
		})
	}
}

func TestPackageBinaryBrewResolvesCaskroom(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink and shell fixture")
	}
	root := t.TempDir()
	prefix, bin := filepath.Join(root, "homebrew"), filepath.Join(root, "bin")
	newBinary := filepath.Join(prefix, "Caskroom", "bridgectl", "1.8.0", "bridgectl")
	for _, dir := range []string{bin, filepath.Dir(newBinary), filepath.Join(prefix, "bin")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(newBinary, []byte("new"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(newBinary, filepath.Join(prefix, "bin", "bridgectl")); err != nil {
		t.Fatal(err)
	}
	writeFakeCommand(t, bin, "brew", "echo '"+prefix+"'\n")
	t.Setenv("PATH", bin)
	got, err := packageBinary(context.Background(), "brew")
	want, _ := filepath.EvalSymlinks(newBinary)
	if err != nil || got != want {
		t.Fatalf("packageBinary = %q, %v; want %q", got, err, want)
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
	if err := restartServerService(cmd, serverService{}); err == nil {
		t.Fatal("restarted an unsupervised server")
	}
}

func TestSystemdUnitForPID(t *testing.T) {
	tests := []struct {
		name   string
		cgroup string
		want   serverService
	}{
		{name: "package unit", cgroup: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/bridge.service\n", want: serverService{kind: "systemd", name: "bridge.service"}},
		{name: "ai-desktop unit", cgroup: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/bridgectl.service\n", want: serverService{kind: "systemd", name: "bridgectl.service"}},
		{name: "cgroup v1 named hierarchy", cgroup: "12:pids:/user.slice\n1:name=systemd:/user.slice/user-1000.slice/user@1000.service/bridge.service\n", want: serverService{kind: "systemd", name: "bridge.service"}},
		{name: "terminal session, not a unit", cgroup: "0::/user.slice/user-1000.slice/session-3.scope\n"},
		{name: "isolated dev server in another unit", cgroup: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/dev-bridge.service\n"},
		{name: "system unit with the same name", cgroup: "0::/system.slice/bridge.service\n"},
		{name: "another user's unit", cgroup: "0::/user.slice/user-1001.slice/user@1001.service/app.slice/bridge.service\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "4242")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(tt.cgroup), 0o600); err != nil {
				t.Fatal(err)
			}
			saved, savedUID := updateProcRoot, updateUID
			t.Cleanup(func() { updateProcRoot, updateUID = saved, savedUID })
			updateProcRoot, updateUID = root, func() int { return 1000 }
			got, err := systemdUnitForPID(4242)
			if err != nil || got != tt.want {
				t.Fatalf("systemdUnitForPID = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
	saved := updateProcRoot
	t.Cleanup(func() { updateProcRoot = saved })
	updateProcRoot = t.TempDir()
	if got, err := systemdUnitForPID(1); err != nil || got.kind != "" {
		t.Fatalf("missing process = %+v, %v", got, err)
	}
}

func TestServerHonorsUpdateSafeguards(t *testing.T) {
	for _, tt := range []struct {
		version string
		want    bool
	}{
		{updateSafeguardMinVersion, true},
		{"v" + updateSafeguardMinVersion, true},
		{"99.0.0", true},
		{"1.9.4", false},
		{updateSafeguardMinVersion + "-rc1", false},
		{"", false},
		{"garbage", false},
	} {
		if got := serverHonorsUpdateSafeguards(tt.version); got != tt.want {
			t.Errorf("serverHonorsUpdateSafeguards(%q) = %v, want %v", tt.version, got, tt.want)
		}
	}
}

func TestLaunchdJobPID(t *testing.T) {
	out := "gui/501/com.orchael.bridgectl = {\n\tactive count = 1\n\tpath = /Users/x/Library/LaunchAgents/com.orchael.bridgectl.plist\n\tstate = running\n\tpid = 4321\n\timmediate reason = speculative\n}\n"
	if got := launchdJobPID(out); got != 4321 {
		t.Fatalf("launchdJobPID = %d", got)
	}
	if got := launchdJobPID("gui/501/com.orchael.bridgectl = {\n\tstate = not running\n}\n"); got != 0 {
		t.Fatalf("not running pid = %d", got)
	}
}
