package codexapp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/orchael/bridgectl/internal/config"
)

// Even a private, same-UID socket with the expected name isn't provider proof.
// This fixture never connects to the session daemon or a configured provider.
func TestPrivateSocketCannotImpersonateCodex(t *testing.T) {
	dir, err := os.MkdirTemp("", "proof-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "app.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	verify, err := preparePeer(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if proof := verify(conn); proof.live != nil {
		t.Fatal("unsigned test peer was trusted")
	}
}

// Use a private stand-in for the provider's shared root, never the live
// codex-daemon directory. Keep the path within sockaddr_un's byte limit.
func fixtureRendezvous(t *testing.T) (root, path, target string) {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	path = filepath.Join(root, "session", "app.sock")
	target = filepath.Join(root, fmt.Sprintf("codex-daemon-%d", os.Geteuid()), fmt.Sprintf("%x", sha256.Sum256([]byte(path))))
	for _, dir := range []string{filepath.Dir(path), filepath.Dir(target)} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	ln, err := net.Listen("unix", target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	if err := os.Chmod(target, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	return root, path, target
}

func TestCodex174Rendezvous(t *testing.T) {
	root, path, target := fixtureRendezvous(t)
	before, why := snapshotAt(root, path)
	if why != "" || before.address != target {
		t.Fatalf("valid alias: %s", why)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if conn.RemoteAddr().String() != target || conn.RemoteAddr().String() == path {
		t.Fatal("expected the kernel's protected address")
	}
	current := func() bool { next, why := snapshotAt(root, path); return why == "" && before.matches(next) }
	if !current() {
		t.Fatal("unchanged endpoint rejected")
	}
	// A matching rendezvous must reach the kernel peer checks. The test
	// executable must still fail the pin (or lack pidfd on older kernels).
	proof := verifyPeer(conn, before, current)
	if proof.live != nil || (proof.reason != "executor_version_unverified" && proof.reason != "executor_pidfd_unavailable") {
		t.Fatalf("unexpected peer result: %s", proof.reason)
	}
	wrong := before
	wrong.address = path
	if verifyPeer(conn, wrong, current).reason != "executor_address_mismatch" {
		t.Fatal("wrong bound address passed")
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if current() || verifyPeer(conn, before, current).reason != "executor_endpoint_changed" {
		t.Fatal("replaced alias passed")
	}
}

func TestCodexRendezvousRejectsUntrustedPaths(t *testing.T) {
	for _, name := range []string{"wrong link", "relative", "chain", "public session", "public target dir", "socket mode", "not socket", "missing", "new socket", "wrong endpoint"} {
		t.Run(name, func(t *testing.T) {
			root, path, target := fixtureRendezvous(t)
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			before, why := snapshotAt(root, path)
			if why != "" {
				t.Fatal(why)
			}
			switch name {
			case "wrong link", "relative", "chain":
				check(os.Remove(path))
				link := target + ".other"
				if name == "relative" {
					var err error
					link, err = filepath.Rel(filepath.Dir(path), target)
					check(err)
				}
				if name == "chain" {
					check(os.Symlink(target, link))
				}
				check(os.Symlink(link, path))
			case "public session":
				check(os.Chmod(filepath.Dir(path), 0755))
			case "public target dir":
				check(os.Chmod(filepath.Dir(target), 0755))
			case "socket mode":
				check(os.Chmod(target, 0660))
			case "not socket":
				check(os.Remove(target))
				check(os.WriteFile(target, nil, 0600))
			case "missing":
				check(os.Remove(target))
			case "new socket":
				check(os.Rename(target, filepath.Join(root, "prior")))
				ln, err := net.Listen("unix", target)
				check(err)
				defer func() { _ = ln.Close() }()
				check(os.Chmod(target, 0600))
			case "wrong endpoint":
				path = filepath.Join(filepath.Dir(path), "relay.sock")
			}
			after, why := snapshotAt(root, path)
			if name == "new socket" {
				if why != "" || before.matches(after) {
					t.Fatal("stale socket proof")
				}
			} else if why == "" {
				t.Fatal("accepted unsafe path")
			}
		})
	}
}

func TestIsolatedCodexConfigMatchesPeerPin(t *testing.T) {
	const path = "testdata/bridge-codex174.yaml"
	cfg, err := config.LoadWithEnv(path, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Providers["codex"]
	if len(cfg.Providers) != 1 || len(p.Args) != 0 || len(p.Fallbacks) != 0 ||
		p.Binary != "/opt/bridge-fixture/codex/0.174.0/"+codex174SHA+"/codex" {
		t.Fatal("isolated configuration must select only the pinned native executable")
	}
	if listen, err := config.HasExplicitServerListen(path); err != nil || listen {
		t.Fatal("isolated configuration must omit the TCP listener")
	}
}

func TestPeerWaitsForAliasBeforeDial(t *testing.T) {
	root, path, target := fixtureRendezvous(t)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if verify, err := preparePublishedPeer(ctx, func() (rendezvous, string) {
		return snapshotAt(root, path)
	}); err != context.Canceled || verify != nil {
		t.Fatal("missing alias ignored cancellation")
	}
	calls := 0
	verify, err := preparePublishedPeer(t.Context(), func() (rendezvous, string) {
		calls++
		r, why := snapshotAt(root, path)
		if calls == 1 {
			if why != "executor_endpoint_pending" {
				t.Fatal("expected unpublished alias")
			}
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
		}
		return r, why
	})
	if err != nil || calls != 2 {
		t.Fatalf("pre-dial snapshots %d: %v", calls, err)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	proof := verify(conn)
	if calls < 3 || proof.live != nil || (proof.reason != "executor_version_unverified" && proof.reason != "executor_pidfd_unavailable") {
		t.Fatalf("missing fresh peer check: %s", proof.reason)
	}
}
