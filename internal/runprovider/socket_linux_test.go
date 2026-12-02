//go:build linux

package runprovider

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOwnedRelaySocketContract(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("fixture requires an unprivileged UID")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "relay")
	if err := os.Mkdir(dir, 0711); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "relay.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Geteuid())
	makeRelay := func(p string, owner uint32) error {
		r, err := newOwnedRelay(context.Background(), p, owner, uid)
		if r != nil {
			r.Close()
		}
		return err
	}
	if err := makeRelay(path, uid); err != nil {
		t.Fatalf("valid socket: %v", err)
	}
	if err := makeRelay(path, uid+1); err == nil {
		t.Fatal("accepted wrong run owner")
	}
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	if err := makeRelay(path, uid); err == nil {
		t.Fatal("accepted socket mode")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0771); err != nil {
		t.Fatal(err)
	}
	if err := makeRelay(path, uid); err == nil {
		t.Fatal("accepted writable parent")
	}
	if err := os.Chmod(dir, 0711); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := makeRelay(filepath.Join(link, "relay.sock"), uid); err == nil {
		t.Fatal("accepted symlink parent")
	}
	if err := makeRelay(path, 0); err == nil {
		t.Fatal("accepted root run UID")
	}
}

func TestOwnedRelayPinsVerifiedDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("fixture requires an unprivileged UID")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "relay")
	if err := os.Mkdir(dir, 0711); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "relay.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: verified\n\n"))
	})}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()
	uid := uint32(os.Geteuid())
	r, err := newOwnedRelay(context.Background(), path, uid, uid)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := os.Rename(dir, filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0711); err != nil {
		t.Fatal(err)
	}
	out := httptest.NewRecorder()
	r.ServeHTTP(out, httptest.NewRequest("POST", "http://run/v1/responses", strings.NewReader("{}")))
	if out.Code != http.StatusOK || out.Body.String() != "data: verified\n\n" {
		t.Fatalf("verified relay after rename: %d %q", out.Code, out.Body.String())
	}
}
