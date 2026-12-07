package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestServerCommandsUseSystemdUnit(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	t.Setenv("INVOCATION_ID", "")
	var calls []string
	serverServiceCommand = func(_ time.Duration, name string, args ...string) ([]byte, error) {
		call := name + " " + strings.Join(args, " ")
		calls = append(calls, call)
		if strings.Contains(call, "show bridge.service") {
			return []byte("LoadState=loaded\nActiveState=active\n"), nil
		}
		if strings.Contains(call, "show bridgectl.service") {
			return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
		}
		return nil, nil
	}
	for _, action := range []string{"start", "stop"} {
		calls = nil
		var out bytes.Buffer
		var cmd = newServerStartCmd()
		if action == "stop" {
			cmd = newServerStopCmd()
		}
		cmd.SetOut(&out)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("server %s: %v", action, err)
		}
		if got := calls[len(calls)-1]; got != "systemctl --user "+action+" bridge.service" {
			t.Fatalf("last manager call = %q", got)
		}
		if !strings.Contains(out.String(), "via systemd") {
			t.Fatalf("server %s output = %q", action, out.String())
		}
	}
}

func TestSystemdInvocationRunsDirectly(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	t.Setenv("INVOCATION_ID", "managed-test-invocation")
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[2] == "bridge.service" {
			return []byte("InvocationID=managed-test-invocation\n"), nil
		}
		return []byte("InvocationID=\n"), nil
	}
	if !inServerService() {
		t.Fatal("systemd invocation must bypass service delegation")
	}
	serverServiceCommand = func(_ time.Duration, _ string, _ ...string) ([]byte, error) {
		return []byte("InvocationID=another-service\n"), nil
	}
	if inServerService() {
		t.Fatal("unrelated systemd invocation must not bypass service delegation")
	}
}

func TestIsolatedStateRequiresDirectServerAction(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	t.Setenv("BRIDGECTL_STATE_DIR", t.TempDir())
	serverServiceCommand = func(_ time.Duration, _ string, _ ...string) ([]byte, error) {
		t.Fatal("isolated state must not invoke the installed service")
		return nil, nil
	}
	for _, action := range []string{"start", "stop"} {
		cmd := newServerStartCmd()
		if action == "stop" {
			cmd = newServerStopCmd()
		}
		if handled, err := runManagedServerAction(cmd, action); !handled || err == nil || !strings.Contains(err.Error(), "use --direct") {
			t.Fatalf("isolated %s: handled=%v, err=%v", action, handled, err)
		}
	}
}

func TestParseSystemdUnitState(t *testing.T) {
	tests := []struct {
		name, output, state, activeState string
		wantErr                          bool
	}{
		{name: "loaded", output: "LoadState=loaded\nActiveState=active\n", state: "loaded", activeState: "active"},
		{name: "activating", output: "LoadState=loaded\nActiveState=activating\n", state: "loaded", activeState: "activating"},
		{name: "absent", output: "LoadState=not-found\nActiveState=inactive\n", state: "not-found", activeState: "inactive"},
		{name: "masked", output: "LoadState=masked\nActiveState=inactive\n", wantErr: true},
		{name: "error", output: "LoadState=error\nActiveState=inactive\n", wantErr: true},
		{name: "bad setting", output: "LoadState=bad-setting\nActiveState=inactive\n", wantErr: true},
		{name: "missing", output: "ActiveState=inactive\n", wantErr: true},
		{name: "missing active", output: "LoadState=loaded\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, activeState, err := parseSystemdUnitState([]byte(tt.output))
			if (err != nil) != tt.wantErr || state != tt.state || activeState != tt.activeState {
				t.Fatalf("parseSystemdUnitState(%q) = %q, %q, %v", tt.output, state, activeState, err)
			}
		})
	}
}

func TestSystemdStopDelegatesActivatingUnit(t *testing.T) {
	oldOS, oldCommand, oldRunning := currentGOOS, serverServiceCommand, systemdServerRunning
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand, systemdServerRunning = oldOS, oldCommand, oldRunning })
	systemdServerRunning = func(string) bool { return true }
	var stopped bool
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] == "show" {
			if args[2] == "bridge.service" {
				return []byte("LoadState=loaded\nActiveState=activating\n"), nil
			}
			return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
		}
		if strings.Join(args, " ") != "--user stop bridge.service" {
			t.Fatalf("unexpected manager command: %v", args)
		}
		stopped = true
		return nil, nil
	}
	if handled, err := runManagedServerAction(newServerStopCmd(), "stop"); !handled || err != nil || !stopped {
		t.Fatalf("activating unit stop: handled=%v, err=%v, stopped=%v", handled, err, stopped)
	}
}

func TestSystemdStartRejectsExistingDirectServer(t *testing.T) {
	oldOS, oldCommand, oldRunning := currentGOOS, serverServiceCommand, systemdServerRunning
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand, systemdServerRunning = oldOS, oldCommand, oldRunning })
	systemdServerRunning = func(string) bool { return true }
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] != "show" {
			t.Fatal("must not start a service alongside a direct server")
		}
		if args[2] == "bridge.service" {
			return []byte("LoadState=loaded\nActiveState=inactive\n"), nil
		}
		return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
	}
	if handled, err := runManagedServerAction(newServerStartCmd(), "start"); !handled || err == nil || !strings.Contains(err.Error(), "--direct") {
		t.Fatalf("direct server conflict: handled=%v, err=%v", handled, err)
	}
}

func TestLaunchAgentRejectsUnownedDirectServer(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "darwin"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	home, stateDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	if err := os.MkdirAll(filepath.Dir(launchAgentPlistPath(home)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launchAgentPlistPath(home), []byte("plist"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "server.pid"), []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[0] != "print" {
			t.Fatal("must not manage an agent alongside a direct server")
		}
		return []byte("pid = 5678\n"), nil
	}
	oldRunning := launchAgentServerRunning
	launchAgentServerRunning = func(string) bool { return true }
	t.Cleanup(func() { launchAgentServerRunning = oldRunning })
	for _, action := range []string{"start", "stop"} {
		cmd := newServerStartCmd()
		if action == "stop" {
			cmd = newServerStopCmd()
		}
		if handled, err := runLaunchdServerAction(cmd, action); !handled || err == nil || !strings.Contains(err.Error(), "--direct") {
			t.Fatalf("unowned %s: handled=%v, err=%v", action, handled, err)
		}
	}
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[0] != "print" {
			t.Fatal("must not bootstrap an agent alongside a direct server")
		}
		return []byte("Could not find service"), errors.New("exit status 113")
	}
	if handled, err := runLaunchdServerAction(newServerStartCmd(), "start"); !handled || err == nil || !strings.Contains(err.Error(), "--direct") {
		t.Fatalf("unloaded agent conflict: handled=%v, err=%v", handled, err)
	}
	if !launchAgentOwnsServer([]byte("pid = 1234\n")) {
		t.Fatal("matching agent PID should own the running server")
	}
}

func TestManagedStartRejectsDirectConfigurationFlags(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	t.Setenv("INVOCATION_ID", "")
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if len(args) > 1 && args[1] == "show" {
			if args[2] == "bridgectl.service" {
				return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
			}
			return []byte("LoadState=loaded\nActiveState=inactive\n"), nil
		}
		t.Fatal("manager start must not run with --config")
		return nil, nil
	}
	cmd := newServerStartCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs([]string{"--config", "/tmp/bridge.yaml"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "use --direct") {
		t.Fatalf("managed start with --config: %v", err)
	}
}

func TestSystemdInspectionErrorDoesNotStartDirectServer(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	serverServiceCommand = func(_ time.Duration, _ string, _ ...string) ([]byte, error) {
		return []byte("Failed to connect to bus"), errors.New("exit status 1")
	}
	cmd := newServerStartCmd()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	if handled, err := runManagedServerAction(cmd, "start"); !handled || err == nil || !strings.Contains(err.Error(), "use --direct") {
		t.Fatalf("inspection failure: handled=%v, err=%v", handled, err)
	}
}

func TestSystemdWithoutConfiguredUnitUsesDirectFallback(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	serverServiceCommand = func(_ time.Duration, _ string, _ ...string) ([]byte, error) {
		return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
	}
	if handled, err := runManagedServerAction(newServerStartCmd(), "start"); handled || err != nil {
		t.Fatalf("no configured unit: handled=%v, err=%v", handled, err)
	}
}

func TestSystemdAmbiguousUnitsFailWithoutStarting(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] != "show" {
			t.Fatal("ambiguous units must not start a service")
		}
		return []byte("LoadState=loaded\nActiveState=inactive\n"), nil
	}
	if handled, err := runManagedServerAction(newServerStartCmd(), "start"); !handled || err == nil || !strings.Contains(err.Error(), "both bridge.service and bridgectl.service") {
		t.Fatalf("ambiguous units: handled=%v, err=%v", handled, err)
	}
}

func TestServerCommandsUseLaunchAgent(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "darwin"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BRIDGECTL_STATE_DIR", t.TempDir())
	plist := launchAgentPlistPath(home)
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte("plist"), 0o644); err != nil {
		t.Fatal(err)
	}
	var calls []string
	serverServiceCommand = func(_ time.Duration, name string, args ...string) ([]byte, error) {
		call := name + " " + strings.Join(args, " ")
		calls = append(calls, call)
		if args[0] == "print" {
			return []byte("Could not find service"), errors.New("exit status 113")
		}
		return nil, nil
	}
	cmd := newServerStartCmd()
	if handled, err := runLaunchdServerAction(cmd, "start"); !handled || err != nil {
		t.Fatal(err)
	}
	if got := calls[len(calls)-1]; got != "launchctl bootstrap "+launchctlDomain()+" "+plist {
		t.Fatalf("launchd start = %q", got)
	}

	serverServiceCommand = func(_ time.Duration, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return nil, nil
	}
	cmd = newServerStopCmd()
	if handled, err := runLaunchdServerAction(cmd, "stop"); !handled || err != nil {
		t.Fatal(err)
	}
	if got := calls[len(calls)-1]; got != "launchctl bootout "+launchctlDomain()+"/"+launchAgentLabel {
		t.Fatalf("launchd stop = %q", got)
	}
	cmd = newServerStartCmd()
	if handled, err := runLaunchdServerAction(cmd, "start"); !handled || err != nil {
		t.Fatal(err)
	}
	if got := calls[len(calls)-1]; got != "launchctl kickstart "+launchctlDomain()+"/"+launchAgentLabel {
		t.Fatalf("launchd loaded start = %q", got)
	}
}

func TestLaunchAgentAbsentUsesDirectFallback(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "darwin"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	t.Setenv("HOME", t.TempDir())
	serverServiceCommand = func(_ time.Duration, _ string, _ ...string) ([]byte, error) {
		t.Fatal("launchctl must not run without an installed agent")
		return nil, nil
	}
	if handled, err := runManagedServerAction(newServerStartCmd(), "start"); handled || err != nil {
		t.Fatalf("no launch agent: handled=%v, err=%v", handled, err)
	}
}
