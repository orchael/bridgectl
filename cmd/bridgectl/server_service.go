package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/orchael/bridgectl/internal/localserver"
)

// serverServiceCommand is replaceable in tests so they never control an
// installed service on the development machine.
var serverServiceCommand = func(timeout time.Duration, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

var systemdServerRunning = localserver.IsServerRunning
var launchAgentServerRunning = localserver.IsServerRunning

// directServerRunning reports whether a server is running for the default
// state directory; managedServiceError uses it to point at stop --direct.
var directServerRunning = localserver.IsServerRunning

func inServerService() bool {
	if currentGOOS == "darwin" {
		return os.Getppid() == 1
	}
	if currentGOOS != "linux" {
		return false
	}
	invocationID := os.Getenv("INVOCATION_ID")
	if invocationID == "" {
		return false
	}
	for _, unit := range []string{"bridge.service", "bridgectl.service"} {
		out, err := serverServiceCommand(5*time.Second, "systemctl", "--user", "show", unit, "-p", "InvocationID")
		value, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "InvocationID=")
		if err == nil && ok && value == invocationID {
			return true
		}
	}
	return false
}

// runManagedServerAction handles an installed user service. On Linux and macOS
// it always handles the action: a missing, unreachable, or failing service
// manager is reported as an error that says how to fix it and how to use
// --direct, never silently replaced by the direct implementation. It returns
// false only on platforms without a supported service manager.
func runManagedServerAction(cmd *cobra.Command, action string) (bool, error) {
	if (currentGOOS == "linux" || currentGOOS == "darwin") && os.Getenv("BRIDGECTL_STATE_DIR") != "" {
		return true, fmt.Errorf("BRIDGECTL_STATE_DIR is set; use --direct to manage this isolated server")
	}
	switch currentGOOS {
	case "linux":
		return runSystemdServerAction(cmd, action)
	case "darwin":
		return runLaunchdServerAction(cmd, action)
	default:
		return false, nil
	}
}

type systemdUnit struct {
	name         string
	activeState  string
	fragmentPath string
	enabled      bool
}

func runSystemdServerAction(cmd *cobra.Command, action string) (bool, error) {
	var loaded []systemdUnit
	var masked []string
	var unusable []systemdUnit
	for _, unit := range []string{"bridge.service", "bridgectl.service"} {
		out, err := serverServiceCommand(5*time.Second, "systemctl", "--user", "show", unit, "-p", "LoadState", "-p", "ActiveState", "-p", "FragmentPath", "-p", "UnitFileState")
		if errors.Is(err, exec.ErrNotFound) {
			return true, missingServiceError(action,
				fmt.Sprintf("cannot %s the bridge server with systemd: systemctl was not found on PATH.", action),
				"Run bridgectl on a host with a systemd user session, or manage the server directly as shown below.")
		}
		if err != nil {
			return true, managedServiceError(
				fmt.Sprintf("cannot %s the bridge server with systemd: inspecting user unit %s failed: %v: %s", action, unit, err, strings.TrimSpace(string(out))),
				"Make sure a systemd user session is running for this user. Shells opened with sudo or su have none; log in as the user directly, and run 'loginctl enable-linger $USER' so the user manager keeps running without a login session.")
		}
		state, activeState, err := parseSystemdUnitState(out)
		if err != nil {
			unusable = append(unusable, systemdUnit{name: unit, fragmentPath: systemdFragmentPath(out)})
			continue
		}
		switch state {
		case "loaded":
			loaded = append(loaded, systemdUnit{name: unit, activeState: activeState, fragmentPath: systemdFragmentPath(out), enabled: systemdUnitEnabled(out)})
		case "masked":
			masked = append(masked, unit)
		}
	}
	for _, unit := range unusable {
		aliasOfLoaded := false
		for _, valid := range loaded {
			if unit.fragmentPath != "" && valid.fragmentPath == unit.fragmentPath {
				aliasOfLoaded = true
				break
			}
		}
		if !aliasOfLoaded {
			return true, managedServiceError(
				fmt.Sprintf("cannot %s the bridge server with systemd: user unit %s is unusable", action, unit.name),
				fmt.Sprintf("Check it with 'systemctl --user status %s' and run 'systemctl --user daemon-reload' after repairing the unit.", unit.name))
		}
	}
	if len(loaded) == 0 {
		if len(masked) > 0 {
			return true, managedServiceError(
				fmt.Sprintf("cannot %s the bridge server with systemd: %s is masked and no usable bridge user service is installed.", action, strings.Join(masked, " and ")),
				"Check the intended unit with 'systemctl --user status bridge.service bridgectl.service'. Restore the packaged bridgectl.service or its desktop override; an older bridge.service mask can remain in place. After changing unit files run 'systemctl --user daemon-reload'.")
		}
		return true, missingServiceError(action,
			fmt.Sprintf("cannot %s the bridge server: no systemd user service is installed (looked for bridge.service and bridgectl.service).", action),
			"Install the bridgectl .deb package, which provides /usr/lib/systemd/user/bridgectl.service, then run:\n  systemctl --user daemon-reload\n  systemctl --user enable --now bridgectl.service\n"+
				"For a binary installed another way, copy packaging/bridgectl.user.service from the bridgectl repository to ~/.config/systemd/user/bridgectl.service (run 'mkdir -p ~/.config/systemd/user' first) and replace its ExecStart line with:\n"+
				"  "+systemdExecStart(serviceBinaryPath())+"\n"+
				"Then run:\n  systemctl --user daemon-reload\n  systemctl --user enable --now bridgectl.service")
	}
	selected := loaded[0]
	if len(loaded) > 1 {
		switch {
		case loaded[0].fragmentPath != "" && loaded[0].fragmentPath == loaded[1].fragmentPath:
			// The old bridge.service name can be a symlink alias of the
			// packaged bridgectl.service, not a second server.
			selected = loaded[1]
		case systemdUnitOperating(loaded[0].activeState) && !systemdUnitOperating(loaded[1].activeState):
			selected = loaded[0]
		case systemdUnitOperating(loaded[1].activeState) && !systemdUnitOperating(loaded[0].activeState):
			selected = loaded[1]
		case !systemdUnitOperating(loaded[0].activeState) && !systemdUnitOperating(loaded[1].activeState) && loaded[0].enabled && !loaded[1].enabled:
			selected = loaded[0]
		case !systemdUnitOperating(loaded[0].activeState) && !systemdUnitOperating(loaded[1].activeState) && loaded[1].enabled && !loaded[0].enabled:
			selected = loaded[1]
		default:
			return true, fmt.Errorf("both bridge.service and bridgectl.service are configured; choose one with systemctl --user or use --direct")
		}
	}
	if err := checkManagedStartFlags(cmd, action); err != nil {
		return true, err
	}
	if action == "stop" && selected.activeState == "inactive" && systemdServerRunning("") {
		return true, fmt.Errorf("%s is inactive while a bridge server is running; use --direct to stop the direct server", selected.name)
	}
	if action == "start" && (selected.activeState == "inactive" || selected.activeState == "failed") && systemdServerRunning("") {
		return true, fmt.Errorf("%s is stopped while a direct bridge server is running; stop it with --direct before starting the service", selected.name)
	}
	out, err := serverServiceCommand(2*time.Minute, "systemctl", "--user", action, selected.name)
	if err != nil {
		return true, managedServiceError(
			fmt.Sprintf("systemctl --user %s %s failed: %v: %s", action, selected.name, err, strings.TrimSpace(string(out))),
			fmt.Sprintf("See why with 'systemctl --user status %s' and 'journalctl --user -u %s'.", selected.name, selected.name))
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s via systemd.\n", serverActionVerb(action), selected.name)
	return true, err
}

func systemdUnitEnabled(out []byte) bool {
	for _, line := range strings.Split(string(out), "\n") {
		if state, ok := strings.CutPrefix(line, "UnitFileState="); ok {
			return state == "enabled" || state == "enabled-runtime"
		}
	}
	return false
}

func systemdFragmentPath(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		if path, ok := strings.CutPrefix(line, "FragmentPath="); ok {
			return strings.TrimSpace(path)
		}
	}
	return ""
}

func systemdUnitOperating(state string) bool {
	switch state {
	case "active", "activating", "reloading", "deactivating":
		return true
	default:
		return false
	}
}

func parseSystemdUnitState(out []byte) (state, activeState string, err error) {
	for _, line := range strings.Split(string(out), "\n") {
		if value, ok := strings.CutPrefix(line, "LoadState="); ok {
			state = strings.TrimSpace(value)
		}
		if value, ok := strings.CutPrefix(line, "ActiveState="); ok {
			activeState = strings.TrimSpace(value)
		}
	}
	switch state {
	case "loaded", "not-found", "masked":
		if activeState == "" {
			return "", "", fmt.Errorf("systemctl show did not report ActiveState")
		}
		return state, activeState, nil
	case "":
		return "", "", fmt.Errorf("systemctl show did not report LoadState")
	default:
		return "", "", fmt.Errorf("systemd unit has LoadState=%s", state)
	}
}

func runLaunchdServerAction(cmd *cobra.Command, action string) (bool, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return true, fmt.Errorf("locate home directory: %w", err)
	}
	plist := launchAgentPlistPath(home)
	// A job can stay loaded after its plist is deleted (for example by
	// `brew uninstall --zap` without a bootout), so launchd, not the file,
	// decides whether the agent exists. bootout and kickstart need no plist.
	plistMissing := false
	if _, err := os.Stat(plist); errors.Is(err, os.ErrNotExist) {
		plistMissing = true
	} else if err != nil {
		return true, managedServiceError(
			fmt.Sprintf("cannot %s the bridge server: inspecting launch agent %s failed: %v", action, plist, err),
			"Check the file's permissions, or "+reinstallLaunchAgentFix)
	}
	target := launchctlDomain() + "/" + launchAgentLabel
	out, err := serverServiceCommand(5*time.Second, "launchctl", "print", target)
	loaded := err == nil
	if err != nil {
		message := strings.ToLower(string(out))
		if !strings.Contains(message, "could not find service") && !strings.Contains(message, "service not found") {
			return true, managedServiceError(
				fmt.Sprintf("cannot %s the bridge server with launchd: launchctl print %s failed: %v: %s", action, target, err, strings.TrimSpace(string(out))),
				"Inspect the agent with 'launchctl print "+target+"', or "+reinstallLaunchAgentFix)
		}
	}
	if plistMissing && !loaded {
		return true, missingServiceError(action,
			fmt.Sprintf("cannot %s the bridge server: no macOS launch agent is installed (%s not found).", action, plist),
			"Install the launch agent, which also starts the server at login:\n  bridgectl server install-agent --start")
	}
	if err := checkManagedStartFlags(cmd, action); err != nil {
		return true, err
	}
	serverRunning := launchAgentServerRunning("")
	if serverRunning && (!loaded || !launchAgentOwnsServer(out)) {
		return true, fmt.Errorf("a direct bridge server is running; stop it with --direct before managing the launch agent")
	}
	if action == "stop" && !loaded {
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "Launch agent is already stopped.")
		return true, err
	}
	if action == "start" && loaded && serverRunning {
		return true, fmt.Errorf("server already running under launchd")
	}
	var args []string
	if action == "stop" {
		args = []string{"bootout", target}
	} else if loaded {
		args = []string{"kickstart", target}
	} else {
		args = []string{"bootstrap", launchctlDomain(), plist}
	}
	out, err = serverServiceCommand(2*time.Minute, "launchctl", args...)
	if err != nil {
		return true, managedServiceError(
			fmt.Sprintf("launchctl %s failed: %v: %s", args[0], err, strings.TrimSpace(string(out))),
			fmt.Sprintf("Check the server log in %s. If the agent is stale or broken, %s", launchAgentLogDir(home), reinstallLaunchAgentFix))
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s via launchd.\n", serverActionVerb(action), launchAgentLabel)
	return true, err
}

const reinstallLaunchAgentFix = "reinstall the launch agent:\n  bridgectl server uninstall-agent\n  bridgectl server install-agent --start"

// serviceBinaryPath is the absolute path of this bridgectl binary, for the
// ExecStart of a hand-made systemd unit.
func serviceBinaryPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "/path/to/bridgectl"
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe
}

// systemdExecStart renders an ExecStart line for binary. systemd accepts
// C-style escapes inside double quotes and expands % specifiers, so the path
// is quoted and every % doubled; spaces, quotes, and other characters then
// reach the executable path intact.
func systemdExecStart(binary string) string {
	return "ExecStart=" + strconv.Quote(strings.ReplaceAll(binary, "%", "%%")) + " server start --direct"
}

const directUsage = "To run the server without the service manager instead:\n" +
	"  bridgectl server start --direct   # runs in the foreground; Ctrl-C stops it\n" +
	"  bridgectl server stop --direct    # stops a server started with --direct"

// managedServiceError explains why an installed service manager could not run
// a server action, how to repair it, and how to bypass it with --direct. A
// running server may still belong to the service, so this never claims it is
// unmanaged. A non-direct start or stop never falls back to the direct
// implementation, so this message is the user's only route to either fix.
func managedServiceError(problem, fix string) error {
	return errors.New(problem + "\n\nTo fix: " + fix + "\n\n" + directUsage)
}

// missingServiceError is managedServiceError for a host with no usable service
// manager or no installed bridge service. bridgectl cannot prove who owns a
// running server, so a stop names stop --direct only for a server the user
// started with --direct.
func missingServiceError(action, problem, fix string) error {
	if action == "stop" && directServerRunning("") {
		return errors.New(problem + "\n\nTo fix: " + fix + "\n\n" +
			"A bridge server is running. If you started it with 'bridgectl server start --direct' (or 'bridgectl .' started it for you), stop it with:\n" +
			"  bridgectl server stop --direct")
	}
	return managedServiceError(problem, fix)
}

func launchAgentOwnsServer(output []byte) bool {
	pidData, err := os.ReadFile(localserver.PIDPath())
	if err != nil {
		return false
	}
	serverPID := strings.TrimSpace(string(pidData))
	for _, line := range strings.Split(string(output), "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), "pid = "); ok && strings.TrimSpace(value) == serverPID {
			return true
		}
	}
	return false
}

func checkManagedStartFlags(cmd *cobra.Command, action string) error {
	if action != "start" {
		return nil
	}
	var option string
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if flag.Name != "direct" && option == "" {
			option = flag.Name
		}
	})
	if option != "" {
		return fmt.Errorf("--%s applies only to a direct server; use --direct or configure the OS service", option)
	}
	return nil
}

func serverActionVerb(action string) string {
	if action == "stop" {
		return "Stopped"
	}
	return "Started"
}
