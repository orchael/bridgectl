package testisolation

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const containerMarker = "bridgectl-isolated-go-tests-v1"

// Evidence is deliberately narrow: a test suite may run only in the image
// created by scripts/run-go-tests-isolated.sh or a pinned hosted CI job.
type Evidence struct {
	Environment, Home, Marker, RunnerOS, RunnerEnvironment string
	GitHubActions, DockerContainer                         bool
	DockerSocket, DockerHost, HostStateVisible             bool
}

func allowed(e Evidence) bool {
	if e.Environment == "github-hosted" {
		return e.GitHubActions && (e.RunnerOS == "Linux" || e.RunnerOS == "Windows") && e.RunnerEnvironment == "github-hosted" && !e.HostStateVisible
	}
	return e.Environment == "container" && e.DockerContainer &&
		e.Marker == containerMarker && e.Home == "/tmp/home" &&
		!e.DockerSocket && !e.DockerHost && !e.HostStateVisible
}

// Require must be called before process, server, or cleanup fixtures start.
func Require() error {
	marker, _ := os.ReadFile("/etc/bridgectl-test-runner")
	e := Evidence{
		Environment:       os.Getenv("BRIDGECTL_TEST_ENV"),
		Home:              os.Getenv("HOME"),
		Marker:            strings.TrimSpace(string(marker)),
		RunnerOS:          os.Getenv("RUNNER_OS"),
		RunnerEnvironment: os.Getenv("RUNNER_ENVIRONMENT"),
		GitHubActions:     os.Getenv("GITHUB_ACTIONS") == "true",
		DockerContainer:   exists("/.dockerenv"),
		DockerSocket:      exists("/var/run/docker.sock"),
		DockerHost:        os.Getenv("DOCKER_HOST") != "",
		HostStateVisible:  hostStateVisible(),
	}
	if allowed(e) {
		return nil
	}
	return errors.New("refusing process and server tests: isolation is not demonstrable; use make test or hosted CI")
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func hostStateVisible() bool {
	if stateDir := os.Getenv("BRIDGECTL_STATE_DIR"); stateDir != "" && exists(filepath.Join(stateDir, "server.pid")) {
		return true
	}
	if home := os.Getenv("HOME"); home != "" && exists(filepath.Join(home, ".config/bridgectl/server.pid")) {
		return true
	}
	if exists("/root/.config/bridgectl/server.pid") {
		return true
	}
	homes, err := os.ReadDir("/home")
	if err != nil {
		return false
	}
	for _, home := range homes {
		if exists(filepath.Join("/home", home.Name(), ".config/bridgectl/server.pid")) {
			return true
		}
	}
	return false
}
