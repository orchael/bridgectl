//go:build linux

package scopedseal

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCgroupEventsParsing(t *testing.T) {
	for _, tc := range []struct {
		input     string
		populated bool
		valid     bool
	}{{"populated 0\nfrozen 0\n", false, true}, {"populated 1\n", true, true}, {"", false, false}, {"populated 0\npopulated 1\n", false, false}, {"populated 2\n", false, false}, {"populated\n", false, false}} {
		got, err := parsePopulated(tc.input)
		if (err == nil) != tc.valid || (err == nil && got != tc.populated) {
			t.Fatalf("%q: %v %v", tc.input, got, err)
		}
	}
}
func TestCgroupRequiresCgroupFilesystem(t *testing.T) {
	if c, err := openCgroup(t.TempDir()); err == nil {
		_ = c.close()
		t.Fatal("accepted non-cgroup filesystem")
	}
}

// TestDelegatedCgroupIntegration exercises low-level cgroup placement and
// kill only in a freshly created child of an explicitly supplied disposable
// delegated hierarchy. It is not a protected-boundary or receipt test.
func TestDelegatedCgroupIntegration(t *testing.T) {
	root := os.Getenv("BRIDGECTL_TEST_CGROUP_ROOT")
	if root == "" {
		t.Skip("requires an explicitly supplied disposable writable delegated cgroup v2 hierarchy")
	}
	parent, err := openCgroup(root)
	if err != nil {
		t.Fatalf("invalid delegated hierarchy: %v", err)
	}
	_ = parent.close()
	dir, err := os.MkdirTemp(root, "bridgectl-fixture-")
	if err != nil {
		t.Fatalf("create disposable cgroup: %v", err)
	}
	var group *cgroupHandle
	t.Cleanup(func() {
		if group != nil {
			if err := group.kill(); err != nil {
				t.Errorf("kill disposable cgroup during cleanup: %v", err)
			}
			deadline := time.Now().Add(3 * time.Second)
			for {
				populated, err := group.populated()
				if err != nil {
					t.Errorf("inspect disposable cgroup during cleanup: %v", err)
					break
				}
				if !populated {
					break
				}
				if time.Now().After(deadline) {
					t.Error("disposable cgroup remained populated during cleanup")
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := group.close(); err != nil {
				t.Errorf("close disposable cgroup: %v", err)
			}
		}
		if err := os.Remove(dir); err != nil {
			t.Errorf("remove disposable cgroup: %v", err)
		}
	})
	group, err = openCgroup(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A new session and its child remain inside the cgroup; process groups alone
	// would not contain this descendant. No existing processes are targeted.
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Fatalf("fixture requires setsid: %v", err)
	}
	cmd := exec.Command("sh", "-c", "setsid sleep 300 & wait")
	if err := group.startAtomically(cmd); err != nil {
		t.Fatalf("atomic CLONE_INTO_CGROUP placement: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("fixture process did not exit")
		}
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		populated, err := group.populated()
		if err != nil {
			t.Fatal(err)
		}
		if populated {
			data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
			if err != nil {
				t.Fatal(err)
			}
			if len(strings.Fields(string(data))) >= 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture never appeared in cgroup")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := group.killAndConfirmEmpty(ctx); err != nil {
		t.Fatalf("kill and confirm disposable cgroup: %v", err)
	}
}

func TestWaitCgroupEmptyRequiresFreshUnambiguousObservation(t *testing.T) {
	for _, tc := range []struct {
		name           string
		observations   []bool
		observationErr error
		wantErr        bool
	}{
		{name: "empty", observations: []bool{false}},
		{name: "draining", observations: []bool{true, false}},
		{name: "missing telemetry", observationErr: errors.New("missing cgroup events"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := waitCgroupEmpty(context.Background(), func() (bool, error) {
				if tc.observationErr != nil {
					return false, tc.observationErr
				}
				value := tc.observations[calls]
				calls++
				return value, nil
			})
			if (err != nil) != tc.wantErr {
				t.Fatalf("wait: %v", err)
			}
			if !tc.wantErr && calls != len(tc.observations) {
				t.Fatalf("observations: %d", calls)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitCgroupEmpty(ctx, func() (bool, error) { t.Error("observed after cancellation"); return false, nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	if err := waitCgroupEmpty(context.Background(), nil); !errors.Is(err, ErrPending) {
		t.Fatalf("missing observer: %v", err)
	}
}

func TestKillAndConfirmRejectsMissingAndCanceledBoundary(t *testing.T) {
	missing := &cgroupHandle{fd: -1}
	if err := missing.killAndConfirmEmpty(context.Background()); !errors.Is(err, ErrPending) {
		t.Fatalf("missing boundary: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := missing.killAndConfirmEmpty(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled boundary: %v", err)
	}
}
