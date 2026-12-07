package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/mod/semver"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/localserver"
)

// Linux user units that may own the bridgectl server. The package ships
// bridge.service; managed hosts such as ai-desktop supply bridgectl.service.
var updateSystemdUnits = []string{"bridge.service", "bridgectl.service"}

// updateSafeguardMinVersion is the first server release that both refuses new
// launches while update holds its maintenance lease and lists launches still
// in repository setup. An older server, still running after the package was
// upgraded separately, honors neither, so a launch could slip in between the
// final session check and the restart.
const updateSafeguardMinVersion = "1.9.5"

// serverService names the supervisor that owns the running server process,
// so `update` can restart it on the new binary with its own configuration.
type serverService struct {
	kind string // "systemd", "launchd", or "" when nothing supervises it
	name string // systemd unit name or launch agent plist path
}

func (s serverService) String() string {
	switch s.kind {
	case "systemd":
		return "systemctl --user restart " + s.name
	case "launchd":
		return "launch agent " + launchAgentLabel
	default:
		return "no service"
	}
}

// serverSnapshot is what `update` knows about the local server at one moment.
type serverSnapshot struct {
	running    bool   // a server process exists (responding or not)
	responding bool   // it answered a health check
	version    string // reported version when responding ("" for dev builds)
	pid        int    // from the server PID file, 0 when unknown
}

// Hooks the update flow uses to reach the local server and its supervisor.
// Tests replace them; production code uses the defaults below.
var (
	updateProbeServer       = probeLocalServer
	updateAcquireLease      = func() (func(), error) { return localserver.AcquireUpdateLease(localserver.StateDir()) }
	updateListSessions      = listLocalSessions
	updateInstalledVersion  = binaryVersion
	updateServiceForPID     = serviceForPID
	updateRestartService    = restartServerService
	updateRestartWait       = 60 * time.Second
	updateRestartPollPeriod = 500 * time.Millisecond
	updateProcRoot          = "/proc"
	updateUID               = os.Getuid
	updateSafeguardVersion  = updateSafeguardMinVersion
)

// serverHonorsUpdateSafeguards reports whether a server reporting version
// honors the maintenance lease and lists pending launches. Dev builds report
// no version and cannot be vouched for.
func serverHonorsUpdateSafeguards(version string) bool {
	v := "v" + strings.TrimPrefix(version, "v")
	if version == "" || !semver.IsValid(v) {
		return false
	}
	return semver.Compare(v, "v"+updateSafeguardVersion) >= 0
}

func isActiveSessionStatus(s bridgev1.SessionStatus) bool {
	switch s {
	case bridgev1.SessionStatus_SESSION_STATUS_STARTING,
		bridgev1.SessionStatus_SESSION_STATUS_RUNNING,
		bridgev1.SessionStatus_SESSION_STATUS_ATTACHED,
		bridgev1.SessionStatus_SESSION_STATUS_STOPPING:
		return true
	}
	return false
}

func readServerPID() int {
	data, err := os.ReadFile(localserver.PIDPath())
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// probeLocalServer reports whether a local server exists and what version it
// runs. A server process that is alive but does not answer is an error, not
// an absent server: treating it as absent would skip the session check.
func probeLocalServer(ctx context.Context) (serverSnapshot, error) {
	pid := readServerPID()
	if target, _ := localserver.DiscoverTarget(""); target == "" {
		if pid > 0 && processAlive(pid) {
			return serverSnapshot{running: true, pid: pid}, fmt.Errorf("bridgectl server (pid %d) is running but not responding", pid)
		}
		return serverSnapshot{}, nil
	}
	snap := serverSnapshot{running: true, pid: pid}
	cli, err := connectClient("", 3*time.Second)
	if err != nil {
		return snap, fmt.Errorf("connect to bridgectl server: %w", err)
	}
	defer func() { _ = cli.Close() }()
	healthCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := cli.Health(healthCtx)
	if err != nil {
		return snap, fmt.Errorf("bridgectl server health check: %w", err)
	}
	snap.responding = true
	snap.version = resp.GetServerVersion()
	return snap, nil
}

// listLocalSessions returns every session the responding local server knows
// about, across all projects.
func listLocalSessions(ctx context.Context) ([]*bridgev1.GetSessionResponse, error) {
	cli, err := connectClient("", 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cli.Close() }()
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := cli.ListSessions(listCtx, &bridgev1.ListSessionsRequest{})
	if err != nil {
		return nil, err
	}
	return resp.GetSessions(), nil
}

func activeSessions(ctx context.Context) ([]*bridgev1.GetSessionResponse, error) {
	sessions, err := updateListSessions(ctx)
	if err != nil {
		return nil, err
	}
	var active []*bridgev1.GetSessionResponse
	for _, s := range sessions {
		if isActiveSessionStatus(s.GetStatus()) {
			active = append(active, s)
		}
	}
	return active, nil
}

func printActiveSessions(out io.Writer, active []*bridgev1.GetSessionResponse) {
	_, _ = fmt.Fprintf(out, "Active sessions:\n")
	for _, s := range active {
		_, _ = fmt.Fprintf(out, "  %s  %-10s  %-10s  %s\n", s.GetSessionId(), s.GetProvider(), sessionStatusString(s.GetStatus()), s.GetProjectId())
	}
}

// updatePlan is the server state captured before the package changes, so the
// restart can restore a server the package manager stopped.
type updatePlan struct {
	before  serverSnapshot
	service serverService
	release func()
}

// prepareUpdate refuses to update while sessions are active, because the
// update restarts the server and that ends them. force overrides. It also
// records which service owns the server before the package manager runs.
func prepareUpdate(cmd *cobra.Command, force bool) (plan updatePlan, retErr error) {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	release, err := updateAcquireLease()
	if err != nil {
		return plan, fmt.Errorf("begin update maintenance: %w", err)
	}
	plan.release = release
	keepLease := false
	defer func() {
		if !keepLease {
			release()
		}
	}()
	snap, err := updateProbeServer(ctx)
	plan.before = snap
	if err != nil {
		if !force {
			return plan, fmt.Errorf("check active sessions before update: %w (rerun with --force to update and restart the server anyway)", err)
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v; continuing because of --force\n", err)
	}
	if snap.responding {
		active, err := activeSessions(ctx)
		switch {
		case err != nil && !force:
			return plan, fmt.Errorf("check active sessions before update: %w (rerun with --force to update and restart the server anyway)", err)
		case err != nil:
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not list sessions (%v); continuing because of --force\n", err)
		case len(active) > 0:
			printActiveSessions(out, active)
			if !force {
				return plan, fmt.Errorf("%d active session(s); the update restarts the server, which ends them. Finish them first or rerun with --force", len(active))
			}
			_, _ = fmt.Fprintf(out, "Continuing because of --force; restarting the server will end %d active session(s).\n", len(active))
		}
		if !serverHonorsUpdateSafeguards(snap.version) {
			if !force {
				return plan, fmt.Errorf("the running server (%s) predates the update safeguards that stop a session from starting during the restart, so update will not restart it automatically. When no sessions are active, restart it the way it was started: bridgectl server stop and bridgectl server start for a service-managed server, or bridgectl server stop --direct and its original start command, flags, and environment for one no service manages. Then rerun bridgectl update, or rerun with --force", displayVersion(snap.version))
			}
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: the running server (%s) predates the update safeguards; a session starting during the update may be ended. Continuing because of --force\n", displayVersion(snap.version))
		}
	}
	if snap.running && snap.pid > 0 {
		svc, err := updateServiceForPID(ctx, snap.pid)
		if err != nil {
			return plan, err
		}
		plan.service = svc
	}
	keepLease = true
	return plan, nil
}

// packageBinary returns the bridgectl executable the package manager owns
// after the upgrade. It is used for the version check, login, and doctor so a
// different bridgectl earlier on PATH cannot stand in for the package.
func packageBinary(ctx context.Context, manager string) (string, error) {
	switch manager {
	case "apt":
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		resolved, err := filepath.EvalSymlinks(exe)
		if err != nil {
			return "", err
		}
		out, err := updateOutput(ctx, "dpkg-query", "-S", resolved)
		if err != nil || !aptOwnsBinary(out) {
			return "", fmt.Errorf("updated bridgectl is not owned by the apt package: %s", resolved)
		}
		return resolved, nil
	case "brew":
		prefix, err := updateOutput(ctx, "brew", "--prefix")
		if err != nil {
			return "", err
		}
		resolved, err := filepath.EvalSymlinks(filepath.Join(prefix, "bin", "bridgectl"))
		if err != nil {
			return "", err
		}
		if !brewOwnsBinary(prefix, resolved) {
			return "", fmt.Errorf("updated bridgectl is not in the Homebrew Caskroom: %s", resolved)
		}
		return resolved, nil
	}
	return "", fmt.Errorf("unsupported package manager %q", manager)
}

func binaryVersion(ctx context.Context, binary string) (string, error) {
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probe, binary, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("%s --version: %w", binary, err)
	}
	return parseVersionOutput(string(out))
}

// parseVersionOutput extracts the version from cobra's "bridgectl version X".
func parseVersionOutput(out string) (string, error) {
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", errors.New("empty version output")
	}
	return strings.TrimPrefix(fields[len(fields)-1], "v"), nil
}

// serviceForPID finds the supervisor that owns pid: the systemd user unit
// whose cgroup holds it on Linux, or the launch agent whose job runs it on
// macOS. A server owned by neither yields an empty serverService.
func serviceForPID(ctx context.Context, pid int) (serverService, error) {
	switch runtime.GOOS {
	case "linux":
		return systemdUnitForPID(pid)
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return serverService{}, err
		}
		plist := launchAgentPlistPath(home)
		if info, err := os.Stat(plist); err != nil || !info.Mode().IsRegular() {
			return serverService{}, nil
		}
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(probe, "launchctl", "print", launchctlDomain()+"/"+launchAgentLabel).Output()
		if err != nil {
			return serverService{}, nil // agent not loaded
		}
		if launchdJobPID(string(out)) == pid {
			return serverService{kind: "launchd", name: plist}, nil
		}
	}
	return serverService{}, nil
}

func systemdUnitForPID(pid int) (serverService, error) {
	f, err := os.Open(filepath.Join(updateProcRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return serverService{}, nil
		}
		return serverService{}, err
	}
	defer func() { _ = f.Close() }()
	// Only a unit under this user's own systemd manager is restarted by
	// `systemctl --user`; a same-named system unit or another user's unit
	// lives in a different namespace.
	uid := strconv.Itoa(updateUID())
	userManager := "/user.slice/user-" + uid + ".slice/user@" + uid + ".service/"
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		// hierarchy-ID:controllers:path, e.g.
		// 0::/user.slice/user-1000.slice/user@1000.service/app.slice/bridge.service
		parts := strings.SplitN(scanner.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		if !strings.HasPrefix(parts[2], userManager) {
			continue
		}
		unit := path.Base(parts[2])
		for _, known := range updateSystemdUnits {
			if unit == known {
				return serverService{kind: "systemd", name: unit}, nil
			}
		}
	}
	return serverService{}, scanner.Err()
}

var launchdPIDPattern = regexp.MustCompile(`(?m)^\s*pid = (\d+)\s*$`)

func launchdJobPID(printOutput string) int {
	m := launchdPIDPattern.FindStringSubmatch(printOutput)
	if m == nil {
		return 0
	}
	pid, _ := strconv.Atoi(m[1])
	return pid
}

func restartServerService(cmd *cobra.Command, svc serverService) error {
	ctx := cmd.Context()
	switch svc.kind {
	case "systemd":
		if _, err := runUpdateCommand(ctx, cmd, "systemctl", "--user", "daemon-reload"); err != nil {
			return err
		}
		_, err := runUpdateCommand(ctx, cmd, "systemctl", "--user", "restart", svc.name)
		return err
	case "launchd":
		// bootout/bootstrap rather than kickstart: the plist's program path
		// changes on a Homebrew upgrade and only a fresh bootstrap reads it.
		// The cask's uninstall step may already have booted it out.
		_ = bootoutLaunchAgent()
		var err error
		for i := 0; i < 20; i++ {
			if err = bootstrapLaunchAgent(svc.name); err == nil {
				return nil
			}
			time.Sleep(250 * time.Millisecond)
		}
		return err
	}
	return fmt.Errorf("unsupported service kind %q", svc.kind)
}

// restartServerAfterUpdate restarts the server onto the newly installed
// binary when it runs a different version, or brings back a supervised server
// the package manager stopped, then waits for it to report the new version.
func restartServerAfterUpdate(cmd *cobra.Command, plan updatePlan, binary string, force bool) error {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	want, err := updateInstalledVersion(ctx, binary)
	if err != nil {
		return fmt.Errorf("read installed bridgectl version: %w", err)
	}
	after, err := updateProbeServer(ctx)
	if err != nil {
		if !force || !plan.before.running || plan.service.kind == "" {
			return fmt.Errorf("after updating to %s: %w", want, err)
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: server is still unresponsive after update (%v); restarting verified service %s because --force was used\n", err, plan.service)
		// Keep the PID the failed probe found: a process that replaced the
		// server during the install must be verified, not assumed.
		pid := after.pid
		if pid == 0 {
			pid = plan.before.pid
		}
		after = serverSnapshot{running: true, pid: pid}
	}
	if !plan.before.running && !after.running {
		_, _ = fmt.Fprintf(out, "No bridgectl server is running; it will start on %s.\n", want)
		return nil
	}
	if after.responding && after.version == want {
		_, _ = fmt.Fprintf(out, "bridgectl server is already running %s.\n", want)
		return nil
	}
	// The service recorded before the install is used only to bring back a
	// server the package manager stopped. A running server must be owned by
	// a verified service now: it may be a different process than before.
	var svc serverService
	switch {
	case !after.running:
		svc = plan.service
	case after.pid > 0:
		current, err := updateServiceForPID(ctx, after.pid)
		if err != nil {
			return err
		}
		svc = current
	}
	if svc.kind == "" {
		pid := after.pid
		if pid == 0 {
			pid = plan.before.pid
		}
		return fmt.Errorf("bridgectl was updated to %s, but the running server (pid %d) is not run by %s or the launch agent, so update cannot restart it with its original settings. After active sessions finish, stop it with bridgectl server stop --direct and start it the way you started it before", want, pid, strings.Join(updateSystemdUnits, ", "))
	}
	if after.responding {
		// Sessions may have started while the package manager ran.
		active, err := activeSessions(ctx)
		switch {
		case err != nil && !force:
			return fmt.Errorf("bridgectl was updated to %s, but checking sessions before the restart failed: %w. Rerun bridgectl update to restart the server", want, err)
		case len(active) > 0 && !force:
			printActiveSessions(out, active)
			return fmt.Errorf("bridgectl was updated to %s, but %d session(s) started during the update, so the server still runs %s. Rerun bridgectl update after they finish, or with --force", want, len(active), displayVersion(after.version))
		}
	}
	from := displayVersion(after.version)
	if !after.running {
		from = "stopped during the package update"
	}
	_, _ = fmt.Fprintf(out, "Restarting bridgectl server (%s) on %s via %s.\n", from, want, svc)
	if err := updateRestartService(cmd, svc); err != nil {
		return fmt.Errorf("restart server: %w", err)
	}
	return waitForServerVersion(ctx, out, want)
}

func waitForServerVersion(ctx context.Context, out io.Writer, want string) error {
	deadline := time.Now().Add(updateRestartWait)
	last := ""
	for {
		if snap, err := updateProbeServer(ctx); err == nil && snap.responding {
			last = snap.version
			if snap.version == want {
				_, _ = fmt.Fprintf(out, "bridgectl server is running %s.\n", want)
				return nil
			}
		}
		if time.Now().After(deadline) {
			if last == "" {
				return fmt.Errorf("server did not come back within %s after restart", updateRestartWait)
			}
			return fmt.Errorf("server is running %s, not %s, %s after restart", displayVersion(last), want, updateRestartWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(updateRestartPollPeriod):
		}
	}
}

func displayVersion(v string) string {
	if v == "" {
		return "unknown (dev build)"
	}
	return v
}
