package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

// runManagedServerAction handles an installed user service. It returns false
// only when no supported service is configured, so callers can use the direct
// implementation. Manager errors never silently fall back to PID signalling.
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
	name        string
	activeState string
}

func runSystemdServerAction(cmd *cobra.Command, action string) (bool, error) {
	var loaded []systemdUnit
	for _, unit := range []string{"bridge.service", "bridgectl.service"} {
		out, err := serverServiceCommand(5*time.Second, "systemctl", "--user", "show", unit, "-p", "LoadState", "-p", "ActiveState")
		if errors.Is(err, exec.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return true, fmt.Errorf("inspect systemd user unit %s: %w: %s (use --direct to bypass systemd)", unit, err, strings.TrimSpace(string(out)))
		}
		state, activeState, err := parseSystemdUnitState(out)
		if err != nil {
			return true, fmt.Errorf("inspect systemd user unit %s: %w (use --direct to bypass systemd)", unit, err)
		}
		if state == "loaded" {
			loaded = append(loaded, systemdUnit{name: unit, activeState: activeState})
		}
	}
	if len(loaded) == 0 {
		return false, nil
	}
	selected := loaded[0]
	if len(loaded) > 1 {
		switch {
		case systemdUnitOperating(loaded[0].activeState) && !systemdUnitOperating(loaded[1].activeState):
			selected = loaded[0]
		case systemdUnitOperating(loaded[1].activeState) && !systemdUnitOperating(loaded[0].activeState):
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
		return true, fmt.Errorf("systemctl --user %s %s: %w: %s", action, selected.name, err, strings.TrimSpace(string(out)))
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s via systemd.\n", serverActionVerb(action), selected.name)
	return true, err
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
	case "loaded", "not-found":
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
	if _, err := os.Stat(plist); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return true, fmt.Errorf("inspect launch agent %s: %w", plist, err)
	}
	if err := checkManagedStartFlags(cmd, action); err != nil {
		return true, err
	}
	target := launchctlDomain() + "/" + launchAgentLabel
	out, err := serverServiceCommand(5*time.Second, "launchctl", "print", target)
	loaded := err == nil
	if err != nil {
		message := strings.ToLower(string(out))
		if !strings.Contains(message, "could not find service") && !strings.Contains(message, "service not found") {
			return true, fmt.Errorf("inspect launch agent %s: %w: %s", target, err, strings.TrimSpace(string(out)))
		}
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
		return true, fmt.Errorf("launchctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s via launchd.\n", serverActionVerb(action), launchAgentLabel)
	return true, err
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
