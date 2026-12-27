package testisolation

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAllowedFailsClosedOnSharedHostResources(t *testing.T) {
	container := Evidence{Environment: "container", Home: "/tmp/home", Marker: containerMarker, DockerContainer: true}
	hosted := Evidence{Environment: "github-hosted", GitHubActions: true, RunnerOS: "Linux", RunnerEnvironment: "github-hosted"}
	for _, tc := range []struct {
		name string
		e    Evidence
		want bool
	}{
		{"private container", container, true},
		{"disposable hosted runner", hosted, true},
		{"hosted marker with live state", func() Evidence { e := hosted; e.HostStateVisible = true; return e }(), false},
		{"disposable Windows runner", Evidence{Environment: "github-hosted", GitHubActions: true, RunnerOS: "Windows", RunnerEnvironment: "github-hosted"}, true},
		{"unknown hosted runner OS", Evidence{Environment: "github-hosted", GitHubActions: true, RunnerOS: "macOS", RunnerEnvironment: "github-hosted"}, false},
		{"unmarked host", Evidence{}, false},
		{"container without marker", Evidence{Environment: "container", Home: "/tmp/home", DockerContainer: true}, false},
		{"container with live state", func() Evidence { e := container; e.HostStateVisible = true; return e }(), false},
		{"container with Docker socket", func() Evidence { e := container; e.DockerSocket = true; return e }(), false},
		{"container with Docker endpoint", func() Evidence { e := container; e.DockerHost = true; return e }(), false},
		{"container with host home", func() Evidence { e := container; e.Home = "/home/marka"; return e }(), false},
		{"CI marker without actions", Evidence{Environment: "github-hosted", RunnerOS: "Linux"}, false},
		{"self-hosted runner", Evidence{Environment: "github-hosted", GitHubActions: true, RunnerOS: "Linux", RunnerEnvironment: "self-hosted"}, false},
		{"self-hosted label", Evidence{Environment: "self-hosted", GitHubActions: true, RunnerOS: "Linux"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := allowed(tc.e); got != tc.want {
				t.Fatalf("allowed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRequireRejectsUnmarkedEnvironment(t *testing.T) {
	t.Setenv("BRIDGECTL_TEST_ENV", "")
	if err := Require(); err == nil {
		t.Fatal("unmarked environment was allowed")
	}
}

func TestRequireRejectsLiveStateEvenWithHostedMarker(t *testing.T) {
	stateDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stateDir, "server.pid"), []byte("123"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGECTL_STATE_DIR", stateDir)
	t.Setenv("BRIDGECTL_TEST_ENV", "github-hosted")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	t.Setenv("RUNNER_OS", "Linux")
	if err := Require(); err == nil {
		t.Fatal("live server state was allowed")
	}
}
