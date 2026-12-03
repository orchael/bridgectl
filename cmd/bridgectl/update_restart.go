package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
	"github.com/orchael/bridgectl/internal/localserver"
)

// Linux user units that may own the bridgectl server. The package ships
// bridge.service; managed hosts such as ai-desktop supply bridgectl.service.
var updateSystemdUnits = []string{"bridge.service", "bridgectl.service"}

// serverService names whatever supervises the running server, so `update`
// can restart it on the new binary.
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
		return "bridgectl server stop/start"
	}
}

// Hooks the update flow uses to reach the local server and its supervisor.
// Tests replace them; production code uses the defaults below.
var (
	updateListSessions      = listLocalSessions
	updateServerVersion     = localServerVersion
	updateInstalledVersion  = installedBridgectlVersion
	updateDetectService     = detectServerService
	updateRestartService    = restartServerService
	updateRestartWait       = 60 * time.Second
	updateRestartPollPeriod = 500 * time.Millisecond
)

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

// listLocalSessions returns every session the local server knows about, across
// all projects. A server that is not running has no sessions.
func listLocalSessions(ctx context.Context) ([]*bridgev1.GetSessionResponse, error) {
	if target, _ := localserver.DiscoverTarget(""); target == "" {
		return nil, nil
	}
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

// checkActiveSessionsBeforeUpdate refuses to update while sessions are active,
// because the update restarts the server and that ends them. force overrides.
func checkActiveSessionsBeforeUpdate(cmd *cobra.Command, force bool) error {
	out := cmd.OutOrStdout()
	sessions, err := updateListSessions(cmd.Context())
	if err != nil {
		if force {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not list sessions (%v); continuing because of --force\n", err)
			return nil
		}
		return fmt.Errorf("check active sessions before update: %w (rerun with --force to update and restart the server anyway)", err)
	}
	var active []*bridgev1.GetSessionResponse
	for _, s := range sessions {
		if isActiveSessionStatus(s.GetStatus()) {
			active = append(active, s)
		}
	}
	if len(active) == 0 {
		return nil
	}
	_, _ = fmt.Fprintf(out, "Active sessions:\n")
	for _, s := range active {
		_, _ = fmt.Fprintf(out, "  %s  %-10s  %-10s  %s\n", s.GetSessionId(), s.GetProvider(), sessionStatusString(s.GetStatus()), s.GetProjectId())
	}
	if force {
		_, _ = fmt.Fprintf(out, "Continuing because of --force; restarting the server will end %d active session(s).\n", len(active))
		return nil
	}
	return fmt.Errorf("%d active session(s); the update restarts the server, which ends them. Finish them first or rerun with --force", len(active))
}

// localServerVersion reports the version of the running local server, and
// whether one is running at all.
func localServerVersion(ctx context.Context) (string, bool) {
	if target, _ := localserver.DiscoverTarget(""); target == "" {
		return "", false
	}
	cli, err := connectClient("", 3*time.Second)
	if err != nil {
		return "", false
	}
	defer func() { _ = cli.Close() }()
	healthCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	resp, err := cli.Health(healthCtx)
	if err != nil {
		return "", false
	}
	return resp.GetServerVersion(), true
}

// installedBridgectlBinary resolves the bridgectl on PATH, which after a
// package upgrade is the new binary rather than this running process.
func installedBridgectlBinary() (string, error) {
	path, err := exec.LookPath("bridgectl")
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func installedBridgectlVersion(ctx context.Context) (string, error) {
	binary, err := installedBridgectlBinary()
	if err != nil {
		return "", err
	}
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

func detectServerService(ctx context.Context) (serverService, error) {
	switch runtime.GOOS {
	case "linux":
		if _, err := exec.LookPath("systemctl"); err != nil {
			return serverService{}, nil
		}
		var active []string
		for _, unit := range updateSystemdUnits {
			probe, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := exec.CommandContext(probe, "systemctl", "--user", "is-active", "--quiet", unit).Run()
			cancel()
			if err == nil {
				active = append(active, unit)
			}
		}
		switch len(active) {
		case 0:
			return serverService{}, nil
		case 1:
			return serverService{kind: "systemd", name: active[0]}, nil
		default:
			return serverService{}, fmt.Errorf("both %s are active; disable one before updating", strings.Join(active, " and "))
		}
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return serverService{}, err
		}
		plist := launchAgentPlistPath(home)
		if info, err := os.Stat(plist); err == nil && info.Mode().IsRegular() {
			return serverService{kind: "launchd", name: plist}, nil
		}
	}
	return serverService{}, nil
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
		_ = bootoutLaunchAgent()
		var err error
		for i := 0; i < 20; i++ {
			if err = bootstrapLaunchAgent(svc.name); err == nil {
				return nil
			}
			time.Sleep(250 * time.Millisecond)
		}
		return err
	default:
		binary, err := installedBridgectlBinary()
		if err != nil {
			return err
		}
		if localserver.IsSecureMode(localserver.DiscoverMode(localserver.StateDir())) {
			return errors.New("the running server is in secure mode and not managed by a service; restart it with the same bridgectl server start flags you used originally")
		}
		if _, err := runUpdateCommand(ctx, cmd, binary, "server", "stop"); err != nil {
			return err
		}
		return spawnLocalServer(binary)
	}
}

// restartServerAfterUpdate restarts the server onto the newly installed
// binary when the running server reports a different version, then waits for
// it to come back healthy on that version.
func restartServerAfterUpdate(cmd *cobra.Command) error {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	want, err := updateInstalledVersion(ctx)
	if err != nil {
		return fmt.Errorf("read installed bridgectl version: %w", err)
	}
	current, running := updateServerVersion(ctx)
	if !running {
		_, _ = fmt.Fprintf(out, "No bridgectl server is running; it will start on %s.\n", want)
		return nil
	}
	if current == want {
		_, _ = fmt.Fprintf(out, "bridgectl server is already running %s.\n", want)
		return nil
	}
	svc, err := updateDetectService(ctx)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Restarting bridgectl server %s -> %s (%s).\n", displayVersion(current), want, svc)
	if err := updateRestartService(cmd, svc); err != nil {
		return fmt.Errorf("restart server: %w", err)
	}
	return waitForServerVersion(ctx, out, want)
}

func waitForServerVersion(ctx context.Context, out io.Writer, want string) error {
	deadline := time.Now().Add(updateRestartWait)
	last := ""
	for {
		if v, ok := updateServerVersion(ctx); ok {
			last = v
			if v == want {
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
