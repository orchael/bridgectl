package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/orchael/bridgectl/internal/localserver"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	bridgev1 "github.com/orchael/bridgectl/gen/bridge/v1"
)

type launchChoice struct {
	sessionID string
	role      bridgev1.AttachRole
	takeOver  bool
}

// chooseLiveSession is used only by bare bridgectl invocation. An explicit
// session start always creates a fresh session.
func chooseLiveSession(cmd *cobra.Command, launch resolvedLaunch, noTTY bool, remote, cert, key, jwtKey, serverName string) (launchChoice, error) {
	if remote == "" {
		if target, _ := localserver.DiscoverTarget(""); target == "" {
			return launchChoice{}, nil
		}
	}
	client, err := connectClientForHost(remote, 5*time.Second, cert, key, jwtKey, serverName)
	if err != nil {
		return launchChoice{}, err
	}
	defer func() { _ = client.Close() }()
	client.SetProject(launch.Project)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := client.ListSessions(ctx, &bridgev1.ListSessionsRequest{ProjectId: launch.Project})
	if err != nil {
		return launchChoice{}, fmt.Errorf("check existing sessions: %w", err)
	}
	sessions := matchingLiveSessions(resp.GetSessions(), launch.Directory)
	if len(sessions) == 0 {
		return launchChoice{}, nil
	}
	input, hasFD := cmd.InOrStdin().(interface{ Fd() uintptr })
	if noTTY || !hasFD || !term.IsTerminal(int(input.Fd())) {
		return launchChoice{}, fmt.Errorf("live session %s already runs in %s; use 'bridgectl session start' to create a new session or 'bridgectl session attach %s' to attach", sessions[0].GetSessionId(), launch.Directory, sessions[0].GetSessionId())
	}
	return promptLiveSession(cmd.InOrStdin(), cmd.ErrOrStderr(), launch.Directory, sessions)
}

func matchingLiveSessions(sessions []*bridgev1.GetSessionResponse, directory string) []*bridgev1.GetSessionResponse {
	want := canonicalLaunchPath(directory)
	var matches []*bridgev1.GetSessionResponse
	for _, session := range sessions {
		if session.GetRepoPath() == "" || canonicalLaunchPath(session.GetRepoPath()) != want {
			continue
		}
		switch session.GetStatus() {
		case bridgev1.SessionStatus_SESSION_STATUS_STARTING,
			bridgev1.SessionStatus_SESSION_STATUS_RUNNING,
			bridgev1.SessionStatus_SESSION_STATUS_ATTACHED:
			matches = append(matches, session)
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		left, right := matches[i].GetCreatedAt().AsTime(), matches[j].GetCreatedAt().AsTime()
		if left.Equal(right) {
			return matches[i].GetSessionId() > matches[j].GetSessionId()
		}
		return left.After(right)
	})
	return matches
}

func promptLiveSession(in io.Reader, out io.Writer, directory string, sessions []*bridgev1.GetSessionResponse) (launchChoice, error) {
	_, _ = fmt.Fprintf(out, "Existing sessions in %s:\n", directory)
	for i, session := range sessions {
		interaction := session.GetInteraction().GetState()
		if interaction == "" {
			interaction = "unknown"
		}
		control := "no controller"
		if session.GetActiveWriterClientId() != "" {
			control = "controlled"
		}
		_, _ = fmt.Fprintf(out, "  %d) %s  %s  %s  %s  %s\n", i+1, session.GetSessionId(), session.GetProvider(), sessionStatusString(session.GetStatus()), interaction, control)
	}
	reader := bufio.NewReader(in)
	for {
		_, _ = fmt.Fprint(out, "Choose a session number, [n]ew session, or [c]ancel: ")
		line, err := reader.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return launchChoice{}, fmt.Errorf("read session choice: %w", err)
		}
		answer := strings.ToLower(strings.TrimSpace(line))
		switch answer {
		case "n", "new":
			return launchChoice{}, nil
		case "c", "cancel", "":
			return launchChoice{}, errors.New("launch cancelled; agent not started")
		}
		index, parseErr := strconv.Atoi(answer)
		if parseErr != nil || index < 1 || index > len(sessions) {
			if errors.Is(err, io.EOF) {
				return launchChoice{}, errors.New("launch cancelled; agent not started")
			}
			_, _ = fmt.Fprintln(out, "Enter a listed session number, n, or c.")
			continue
		}
		session := sessions[index-1]
		if session.GetActiveWriterClientId() == "" {
			return launchChoice{sessionID: session.GetSessionId(), role: bridgev1.AttachRole_ATTACH_ROLE_WRITER}, nil
		}
		for {
			_, _ = fmt.Fprint(out, "This session is controlled. [o]bserve, [t]ake over, or [c]ancel: ")
			line, err := reader.ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return launchChoice{}, fmt.Errorf("read control choice: %w", err)
			}
			switch strings.ToLower(strings.TrimSpace(line)) {
			case "o", "observe":
				return launchChoice{sessionID: session.GetSessionId(), role: bridgev1.AttachRole_ATTACH_ROLE_OBSERVER}, nil
			case "t", "take over", "take-over":
				return launchChoice{sessionID: session.GetSessionId(), role: bridgev1.AttachRole_ATTACH_ROLE_WRITER, takeOver: true}, nil
			case "c", "cancel", "":
				return launchChoice{}, errors.New("launch cancelled; agent not started")
			}
			if errors.Is(err, io.EOF) {
				return launchChoice{}, errors.New("launch cancelled; agent not started")
			}
			_, _ = fmt.Fprintln(out, "Enter o, t, or c.")
		}
	}
}
