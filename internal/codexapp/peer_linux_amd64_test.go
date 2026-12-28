package codexapp

import (
	"net"
	"os"
	"path/filepath"
	"testing"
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
	if proof := localPeer(conn, path); proof.live != nil {
		t.Fatal("unsigned test peer was trusted")
	}
}
