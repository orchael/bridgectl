package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/orchael/bridgectl/internal/bridgecontrol"
	"github.com/orchael/bridgectl/internal/bridgeorigin"
	"github.com/orchael/bridgectl/internal/localserver"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newSessionStartCmd() *cobra.Command {
	var (
		providerName string
		mode         string
		project      string
		timeout      time.Duration
		noTTY        bool
		remote       string
		cert         string
		key          string
		jwtKey       string
		serverName   string
	)

	cmd := &cobra.Command{
		Use:   "start [directory]",
		Short: "Start an AI agent session",
		Long: `Start a new AI agent session and attach your terminal.

Without --remote, this auto-starts a local bridge server (if not already
running), creates a session, and attaches.

With --remote, this connects to a remote bridge server using mTLS + JWT
credentials auto-discovered from ~/.config/bridgectl/certs/, creates a session
via StartSession RPC, and attaches your terminal.

Press ctrl-] to detach from the session without stopping it.
Use 'bridgectl session attach <id>' to reattach later.

Use --no-tty to run without a terminal, reading from stdin and writing to
stdout. Useful for scripting, piping input, and automated tests.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return startSession(cmd, args, providerName, project, timeout, noTTY, remote, cert, key, jwtKey, serverName, false, false)
		},
	}

	cmd.Flags().StringVarP(&providerName, "provider", "p", "claude", "AI provider (claude, codex, opencode, gemini, echo)")
	cmd.Flags().StringVar(&mode, "mode", "", "execution mode (interactive or structured; default from launch config)")
	cmd.Flags().StringVar(&project, "project", "local", "project ID")
	cmd.Flags().DurationVarP(&timeout, "timeout", "t", 30*time.Minute, "session timeout")
	cmd.Flags().BoolVar(&noTTY, "no-tty", false, "run without a terminal (for scripting and tests)")
	addRemoteFlags(cmd, &remote, &cert, &key, &jwtKey, &serverName)

	return cmd
}

// newProviderShortcutCmd builds a top-level `bridgectl <providerName>`
// shorthand (issue #238), equivalent to `bridgectl session start --provider
// <providerName>` with every other session-start flag available under the
// same names. It shares startSession's dispatch logic with `session start`
// and bare invocation so all three stay behaviorally identical.
func newProviderShortcutCmd(providerName string) *cobra.Command {
	var (
		project    string
		mode       string
		timeout    time.Duration
		noTTY      bool
		remote     string
		cert       string
		key        string
		jwtKey     string
		serverName string
	)

	cmd := &cobra.Command{
		Use:   providerName + " [directory]",
		Short: "Shorthand for 'session start --provider " + providerName + "'",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return startSession(cmd, args, providerName, project, timeout, noTTY, remote, cert, key, jwtKey, serverName, true, false)
		},
	}

	cmd.Flags().StringVar(&project, "project", "local", "project ID")
	cmd.Flags().StringVar(&mode, "mode", "", "execution mode (interactive or structured; default from launch config)")
	cmd.Flags().DurationVarP(&timeout, "timeout", "t", 30*time.Minute, "session timeout")
	cmd.Flags().BoolVar(&noTTY, "no-tty", false, "run without a terminal (for scripting and tests)")
	addRemoteFlags(cmd, &remote, &cert, &key, &jwtKey, &serverName)

	return cmd
}

// startSession resolves the directory argument (default ".") and
// dispatches to the local or remote, TTY or non-TTY session-start path.
// Shared by `session start`, top-level provider shortcuts, and bare
// `bridgectl` invocation. Bare invocation offers a choice for live sessions.
func startSession(cmd *cobra.Command, args []string, providerName, project string, timeout time.Duration, noTTY bool, remote, cert, key, jwtKey, serverName string, providerShortcut, chooseExisting bool) error {
	_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Launch: resolving project configuration")
	dir := "."
	if len(args) > 0 {
		dir = args[0]
	}
	launch, err := resolveLaunch(dir, project, providerName, len(args) > 0, cmd.Flags().Changed("project"), cmd.Flags().Changed("provider"), providerShortcut)
	if err != nil {
		return fmt.Errorf("launch configuration failed: %w; agent not started", err)
	}
	absDir, providerName, project := launch.Directory, launch.Provider, launch.Project
	mode := launch.Mode
	if cmd.Flags().Changed("mode") {
		mode, _ = cmd.Flags().GetString("mode")
		if mode != "interactive" && mode != "structured" {
			return fmt.Errorf("--mode must be interactive or structured, got %q", mode)
		}
	}
	if mode == "structured" {
		if remote == "" {
			if err := preflightBridge(cmd, launch, true); err != nil {
				return err
			}
		}
		return startStructuredSession(absDir, providerName, project, launch.ProjectAlias, timeout, remote, cert, key, jwtKey, serverName, launch.BridgeRequired, launch.BridgeURL)
	}
	if chooseExisting && remote == "" {
		choice, err := chooseLiveSession(cmd, launch, noTTY)
		if err != nil {
			return err
		}
		if choice.sessionID != "" {
			return attachExistingSession(cmd, launch, choice)
		}
	}
	if remote != "" {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Launch: checking Bridge on remote execution host")
		if noTTY {
			return runRemoteSessionNoTTY(absDir, providerName, project, launch.ProjectAlias, timeout, remote, cert, key, jwtKey, serverName, false, launch.BridgeRequired, launch.BridgeURL)
		}
		return runRemoteSession(absDir, providerName, project, launch.ProjectAlias, timeout, remote, cert, key, jwtKey, serverName, false, launch.BridgeRequired, launch.BridgeURL)
	}
	_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Launch: checking Bridge enrollment")
	if err := preflightBridge(cmd, launch, noTTY); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Launch: preparing %s session on execution host (project %s)\n", providerName, project)

	if noTTY {
		return runSessionNoTTY(absDir, providerName, project, launch.ProjectAlias, timeout, false, launch.BridgeRequired, launch.BridgeURL)
	}
	return runSession(absDir, providerName, project, launch.ProjectAlias, timeout, false, launch.BridgeRequired, launch.BridgeURL)
}

func attachExistingSession(cmd *cobra.Command, launch resolvedLaunch, choice launchChoice) error {
	if err := preflightBridge(cmd, launch, false); err != nil {
		return err
	}
	return attachSession(choice.sessionID, choice.role, choice.takeOver, "", "", "", "", "")
}

func preflightBridge(cmd *cobra.Command, launch resolvedLaunch, noTTY bool) error {
	enrollment, err := readEnrollmentMetadata()
	if launch.BridgeURL != "" {
		origin, urlErr := bridgeURL(launch.BridgeURL)
		if urlErr != nil {
			return fmt.Errorf("bridge preflight failed: %w; agent not started", urlErr)
		}
		launch.BridgeURL = origin
	}
	if err == nil && launch.BridgeURL != "" {
		enrolledOrigin, originErr := bridgeorigin.Canonical(enrollment.BridgeURL)
		if originErr != nil || enrolledOrigin != launch.BridgeURL {
			return fmt.Errorf("bridge preflight failed: enrolled with %s, but launch requires %s; run bridgectl login %s --force; agent not started", enrollment.BridgeURL, launch.BridgeURL, launch.BridgeURL)
		}
	}
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("bridge preflight failed: %w; agent not started", err)
		}
		if noTTY && !launch.BridgeRequired {
			return nil
		}
		if noTTY || !term.IsTerminal(int(os.Stdin.Fd())) {
			return errors.New("bridge enrollment is missing; create an account at https://bridge.orchael.com and run bridgectl login interactively, then retry; agent not started")
		}
		choice, err := chooseBridgeAction(cmd, launch.BridgeRequired)
		if err != nil {
			return err
		}
		if choice == "local" {
			return nil
		}
		if choice == "cancel" {
			return errors.New("launch cancelled; agent not started")
		}
	} else if !launch.BridgeRequired {
		return nil
	} else if bridgeControlReady(enrollment) {
		return nil
	}
	oldOut := cmd.OutOrStdout()
	cmd.SetOut(cmd.ErrOrStderr())
	defer cmd.SetOut(oldOut)
	loginErr := runBridgeLogin(cmd, launch.BridgeURL, "", launch.MachineName, false, false)
	if loginErr != nil && err == nil && launch.BridgeRequired && !noTTY && term.IsTerminal(int(os.Stdin.Fd())) {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Bridge connection failed: %v\n", loginErr)
		choice, choiceErr := chooseBridgeAction(cmd, true)
		if choiceErr != nil {
			return choiceErr
		}
		if choice == "login" {
			loginErr = runBridgeLogin(cmd, launch.BridgeURL, "", launch.MachineName, true, false)
		} else {
			return errors.New("launch cancelled; agent not started")
		}
	}
	if loginErr != nil {
		return fmt.Errorf("bridge preflight failed: %w; run bridgectl login --force if credentials expired; agent not started", loginErr)
	}
	if launch.BridgeRequired {
		current, err := readEnrollmentMetadata()
		if err != nil {
			return fmt.Errorf("bridge preflight failed: %w; agent not started", err)
		}
		credential, err := readControlCredential()
		if err != nil || !controlProvisioned(current, credential) {
			return errors.New("bridge control is not provisioned; run bridgectl login --force to re-enroll; agent not started")
		}
	}
	return nil
}

func bridgeControlReady(enrollment *bridgeEnrollment) bool {
	if enrollment == nil {
		return false
	}
	credential, err := readControlCredential()
	if err != nil || !controlProvisioned(enrollment, credential) {
		return false
	}
	statusPath := filepath.Join(localserver.StateDir(), bridgecontrol.StatusFileName)
	state, err := bridgecontrol.ReadStatus(statusPath)
	return err == nil && state.State == bridgecontrol.StateConnected && state.InstallationID == enrollment.InstallationID && time.Since(state.UpdatedAt) < bridgecontrol.StatusStaleAfter
}

func chooseBridgeAction(cmd *cobra.Command, required bool) (string, error) {
	out := cmd.ErrOrStderr()
	_, _ = fmt.Fprintln(out, "Bridge is not connected. Create an account at https://bridge.orchael.com if you want Bridge features.")
	if required {
		_, _ = fmt.Fprint(out, "Log in now [l] or cancel [c]? ")
	} else {
		_, _ = fmt.Fprint(out, "Log in now [l], continue locally [s], or cancel [c]? ")
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("read Bridge choice: %w; agent not started", err)
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "l", "login":
		return "login", nil
	case "s", "standalone":
		if !required {
			return "local", nil
		}
	case "c", "cancel":
		return "cancel", nil
	}
	return "", errors.New("invalid Bridge choice; agent not started")
}
