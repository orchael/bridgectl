package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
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
		{name: "masked", output: "LoadState=masked\nActiveState=inactive\n", state: "masked", activeState: "inactive"},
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

func TestSystemdMaskedPackageUnitUsesDesktopUnit(t *testing.T) {
	oldOS, oldCommand, oldRunning := currentGOOS, serverServiceCommand, systemdServerRunning
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand, systemdServerRunning = oldOS, oldCommand, oldRunning })
	systemdServerRunning = func(string) bool { return false }
	for _, action := range []string{"start", "stop"} {
		t.Run(action, func(t *testing.T) {
			var calls []string
			serverServiceCommand = func(_ time.Duration, name string, args ...string) ([]byte, error) {
				call := name + " " + strings.Join(args, " ")
				calls = append(calls, call)
				if args[1] == "show" {
					if args[2] == "bridge.service" {
						return []byte("LoadState=masked\nActiveState=inactive\n"), nil
					}
					return []byte("LoadState=loaded\nActiveState=active\n"), nil
				}
				return nil, nil
			}
			cmd := newServerStartCmd()
			if action == "stop" {
				cmd = newServerStopCmd()
			}
			if handled, err := runSystemdServerAction(cmd, action); !handled || err != nil {
				t.Fatalf("%s desktop unit: handled=%v, err=%v", action, handled, err)
			}
			if got := calls[len(calls)-1]; got != "systemctl --user "+action+" bridgectl.service" {
				t.Fatalf("last manager call = %q", got)
			}
		})
	}
}

func TestSystemdErrorAliasUsesHealthyCanonicalUnit(t *testing.T) {
	oldOS, oldCommand, oldRunning := currentGOOS, serverServiceCommand, systemdServerRunning
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand, systemdServerRunning = oldOS, oldCommand, oldRunning })
	systemdServerRunning = func(string) bool { return false }
	started := false
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] == "show" {
			if args[2] == "bridge.service" {
				return []byte("LoadState=error\nActiveState=inactive\nFragmentPath=/home/ubuntu/.config/systemd/user/bridgectl.service\n"), nil
			}
			return []byte("LoadState=loaded\nActiveState=inactive\nFragmentPath=/home/ubuntu/.config/systemd/user/bridgectl.service\n"), nil
		}
		if strings.Join(args, " ") != "--user start bridgectl.service" {
			t.Fatalf("unexpected service command: %v", args)
		}
		started = true
		return nil, nil
	}
	if handled, err := runSystemdServerAction(newServerStartCmd(), "start"); !handled || err != nil || !started {
		t.Fatalf("alias start: handled=%v, err=%v, started=%v", handled, err, started)
	}
}

func TestSystemdOnlyMaskedUnitExplainsFix(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] != "show" {
			t.Fatalf("must not manage masked unit: %v", args)
		}
		if args[2] == "bridge.service" {
			return []byte("LoadState=masked\nActiveState=inactive\n"), nil
		}
		return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
	}
	for _, action := range []string{"start", "stop"} {
		cmd := newServerStartCmd()
		if action == "stop" {
			cmd = newServerStopCmd()
		}
		if handled, err := runSystemdServerAction(cmd, action); !handled || err == nil || !strings.Contains(err.Error(), "bridge.service is masked") || !strings.Contains(err.Error(), "bridgectl.service") {
			t.Fatalf("%s masked unit: handled=%v, err=%v", action, handled, err)
		}
	}
}

func TestSystemdPackageAliasSelectsCanonicalUnit(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	for _, action := range []string{"start", "stop"} {
		t.Run(action, func(t *testing.T) {
			var managed string
			serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
				if args[1] == "show" {
					return []byte("LoadState=loaded\nActiveState=active\nFragmentPath=/usr/lib/systemd/user/bridgectl.service\n"), nil
				}
				managed = strings.Join(args, " ")
				return nil, nil
			}
			cmd := newServerStartCmd()
			if action == "stop" {
				cmd = newServerStopCmd()
			}
			if handled, err := runSystemdServerAction(cmd, action); !handled || err != nil {
				t.Fatalf("%s package alias: handled=%v, err=%v", action, handled, err)
			}
			if want := "--user " + action + " bridgectl.service"; managed != want {
				t.Fatalf("managed command = %q, want %q", managed, want)
			}
		})
	}
}

func TestPackagedUserServiceLoadsAgentCredentials(t *testing.T) {
	unit, err := os.ReadFile("../../packaging/bridgectl.user.service")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ExecStart=/usr/bin/bridgectl server start --direct",
		"EnvironmentFile=-%h/.config/bridgectl/agents.env",
	} {
		if !strings.Contains(string(unit), want) {
			t.Fatalf("packaged service missing %q", want)
		}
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
	if handled, err := runManagedServerAction(cmd, "start"); !handled || err == nil || !strings.Contains(err.Error(), "systemd user session") || !strings.Contains(err.Error(), "bridgectl server start --direct") {
		t.Fatalf("inspection failure: handled=%v, err=%v", handled, err)
	}
}

func TestSystemdWithoutConfiguredUnitExplainsFix(t *testing.T) {
	oldOS, oldCommand, oldDirect := currentGOOS, serverServiceCommand, directServerRunning
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand, directServerRunning = oldOS, oldCommand, oldDirect })
	directServerRunning = func(string) bool { return false }
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] != "show" {
			t.Fatalf("must not run systemctl %v without an installed unit", args)
		}
		return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
	}
	for _, action := range []string{"start", "stop"} {
		handled, err := runManagedServerAction(newServerStartCmd(), action)
		if !handled || err == nil {
			t.Fatalf("no configured unit %s: handled=%v, err=%v", action, handled, err)
		}
		for _, want := range []string{"no systemd user service is installed", "systemctl --user enable --now bridgectl.service", "mkdir -p ~/.config/systemd/user", systemdExecStart(serviceBinaryPath()), "bridgectl server start --direct", "bridgectl server stop --direct"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s error %q is missing %q", action, err, want)
			}
		}
	}
}

func TestSystemdMissingSystemctlExplainsFix(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	serverServiceCommand = func(_ time.Duration, _ string, _ ...string) ([]byte, error) {
		return nil, exec.ErrNotFound
	}
	handled, err := runManagedServerAction(newServerStartCmd(), "start")
	if !handled || err == nil || !strings.Contains(err.Error(), "systemctl was not found") || !strings.Contains(err.Error(), "--direct") {
		t.Fatalf("missing systemctl: handled=%v, err=%v", handled, err)
	}
}

func TestSystemdActionFailureExplainsFix(t *testing.T) {
	oldOS, oldCommand, oldRunning := currentGOOS, serverServiceCommand, systemdServerRunning
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand, systemdServerRunning = oldOS, oldCommand, oldRunning })
	systemdServerRunning = func(string) bool { return false }
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] == "show" {
			if args[2] == "bridge.service" {
				return []byte("LoadState=loaded\nActiveState=inactive\n"), nil
			}
			return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
		}
		return []byte("Job for bridge.service failed"), errors.New("exit status 1")
	}
	handled, err := runManagedServerAction(newServerStartCmd(), "start")
	if !handled || err == nil || !strings.Contains(err.Error(), "journalctl --user -u bridge.service") || !strings.Contains(err.Error(), "--direct") {
		t.Fatalf("failed start: handled=%v, err=%v", handled, err)
	}
}

// A failing manager may still own the healthy server, so a failed stop must
// not call that server unmanaged or tell the user to bypass its service.
func TestManagedStopFailureDoesNotClaimServerIsUnmanaged(t *testing.T) {
	oldOS, oldCommand, oldRunning, oldDirect := currentGOOS, serverServiceCommand, systemdServerRunning, directServerRunning
	currentGOOS = "linux"
	t.Cleanup(func() {
		currentGOOS, serverServiceCommand, systemdServerRunning, directServerRunning = oldOS, oldCommand, oldRunning, oldDirect
	})
	systemdServerRunning = func(string) bool { return true }
	directServerRunning = func(string) bool { return true }
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] == "show" {
			if args[2] == "bridge.service" {
				return []byte("LoadState=loaded\nActiveState=active\n"), nil
			}
			return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
		}
		return []byte("Access denied"), errors.New("exit status 1")
	}
	handled, err := runManagedServerAction(newServerStopCmd(), "stop")
	if !handled || err == nil || !strings.Contains(err.Error(), "systemctl --user status bridge.service") {
		t.Fatalf("failed stop: handled=%v, err=%v", handled, err)
	}
	if strings.Contains(err.Error(), "If you started it with") {
		t.Fatalf("failed managed stop claims the server is unmanaged: %v", err)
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

func TestSystemdStartSelectsOnlyEnabledInactiveUnit(t *testing.T) {
	oldOS, oldCommand, oldRunning := currentGOOS, serverServiceCommand, systemdServerRunning
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand, systemdServerRunning = oldOS, oldCommand, oldRunning })
	systemdServerRunning = func(string) bool { return false }
	started := ""
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] == "show" {
			if args[2] == "bridge.service" {
				return []byte("LoadState=loaded\nActiveState=inactive\nFragmentPath=/home/user/.config/systemd/user/bridge.service\nUnitFileState=enabled\n"), nil
			}
			return []byte("LoadState=loaded\nActiveState=inactive\nFragmentPath=/usr/lib/systemd/user/bridgectl.service\nUnitFileState=disabled\n"), nil
		}
		started = strings.Join(args, " ")
		return nil, nil
	}
	if handled, err := runSystemdServerAction(newServerStartCmd(), "start"); !handled || err != nil {
		t.Fatalf("start enabled legacy unit: handled=%v, err=%v", handled, err)
	}
	if started != "--user start bridge.service" {
		t.Fatalf("started %q; want enabled bridge.service", started)
	}
}

func TestSystemdStopRejectsTwoActiveUnitsDespiteEnablement(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "linux"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[1] != "show" {
			t.Fatalf("must not stop an ambiguous unit: %v", args)
		}
		if args[2] == "bridge.service" {
			return []byte("LoadState=loaded\nActiveState=active\nFragmentPath=/home/user/.config/systemd/user/bridge.service\nUnitFileState=enabled\n"), nil
		}
		return []byte("LoadState=loaded\nActiveState=active\nFragmentPath=/usr/lib/systemd/user/bridgectl.service\nUnitFileState=disabled\n"), nil
	}
	if handled, err := runSystemdServerAction(newServerStopCmd(), "stop"); !handled || err == nil || !strings.Contains(err.Error(), "both bridge.service and bridgectl.service") {
		t.Fatalf("ambiguous stop: handled=%v, err=%v", handled, err)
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

func TestLaunchAgentAbsentExplainsFix(t *testing.T) {
	oldOS, oldCommand, oldDirect := currentGOOS, serverServiceCommand, directServerRunning
	currentGOOS = "darwin"
	t.Cleanup(func() { currentGOOS, serverServiceCommand, directServerRunning = oldOS, oldCommand, oldDirect })
	t.Setenv("HOME", t.TempDir())
	serverServiceCommand = func(_ time.Duration, _ string, args ...string) ([]byte, error) {
		if args[0] != "print" {
			t.Fatalf("launchctl %v must not run without an installed agent", args)
		}
		return []byte("Could not find service"), errors.New("exit status 113")
	}
	tests := []struct {
		action  string
		running bool
		want    []string
	}{
		{action: "start", want: []string{"no macOS launch agent is installed", "bridgectl server install-agent --start", "bridgectl server start --direct"}},
		{action: "stop", want: []string{"no macOS launch agent is installed", "bridgectl server install-agent --start", "bridgectl server stop --direct"}},
		{action: "stop", running: true, want: []string{"If you started it with", "bridgectl server stop --direct", "bridgectl server install-agent --start"}},
	}
	for _, tt := range tests {
		directServerRunning = func(string) bool { return tt.running }
		handled, err := runManagedServerAction(newServerStartCmd(), tt.action)
		if !handled || err == nil {
			t.Fatalf("no launch agent %s: handled=%v, err=%v", tt.action, handled, err)
		}
		for _, want := range tt.want {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%s (running=%v) error %q is missing %q", tt.action, tt.running, err, want)
			}
		}
	}
}

func TestUnsupportedOSUsesDirectImplementation(t *testing.T) {
	oldOS, oldCommand := currentGOOS, serverServiceCommand
	currentGOOS = "windows"
	t.Cleanup(func() { currentGOOS, serverServiceCommand = oldOS, oldCommand })
	serverServiceCommand = func(_ time.Duration, _ string, _ ...string) ([]byte, error) {
		t.Fatal("no service manager on windows")
		return nil, nil
	}
	if handled, err := runManagedServerAction(newServerStartCmd(), "start"); handled || err != nil {
		t.Fatalf("windows: handled=%v, err=%v", handled, err)
	}
}

func TestLaunchAgentLoadedWithoutPlistIsManaged(t *testing.T) {
	oldOS, oldCommand, oldRunning := currentGOOS, serverServiceCommand, launchAgentServerRunning
	currentGOOS = "darwin"
	t.Cleanup(func() { currentGOOS, serverServiceCommand, launchAgentServerRunning = oldOS, oldCommand, oldRunning })
	home, stateDir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	if err := os.WriteFile(filepath.Join(stateDir, "server.pid"), []byte("1234"), 0o644); err != nil {
		t.Fatal(err)
	}
	launchAgentServerRunning = func(string) bool { return true }
	var last string
	serverServiceCommand = func(_ time.Duration, name string, args ...string) ([]byte, error) {
		last = name + " " + strings.Join(args, " ")
		if args[0] == "print" {
			return []byte("pid = 1234\n"), nil
		}
		return nil, nil
	}
	if handled, err := runLaunchdServerAction(newServerStopCmd(), "stop"); !handled || err != nil {
		t.Fatalf("loaded agent without plist: handled=%v, err=%v", handled, err)
	}
	if last != "launchctl bootout "+launchctlDomain()+"/"+launchAgentLabel {
		t.Fatalf("last launchctl call = %q", last)
	}
}

func TestSystemdExecStartQuotesPath(t *testing.T) {
	tests := map[string]string{
		"/usr/bin/bridgectl":        `ExecStart="/usr/bin/bridgectl" server start --direct`,
		"/opt/my apps/bridgectl":    `ExecStart="/opt/my apps/bridgectl" server start --direct`,
		`/opt/a&b|c'd"e/bridgectl`:  `ExecStart="/opt/a&b|c'd\"e/bridgectl" server start --direct`,
		"/opt/100%/bridgectl":       `ExecStart="/opt/100%%/bridgectl" server start --direct`,
		`/opt/back\slash/bridgectl`: `ExecStart="/opt/back\\slash/bridgectl" server start --direct`,
	}
	for in, want := range tests {
		if got := systemdExecStart(in); got != want {
			t.Errorf("systemdExecStart(%q) = %s, want %s", in, got, want)
		}
	}
}
