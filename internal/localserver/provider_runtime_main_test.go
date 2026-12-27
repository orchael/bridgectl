package localserver

import (
	"fmt"
	"os"
	"testing"

	"github.com/orchael/bridgectl/internal/testisolation"
)

// TestMain points the default provider runtime at an empty temp directory,
// so tests never probe or launch CLIs from the host's real
// ~/.local/share/bridgectl/providers. Tests that exercise the runtime set
// XDG_DATA_HOME themselves.
func TestMain(m *testing.M) {
	if err := testisolation.Require(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	dir, err := os.MkdirTemp("", "bridgectl-test-data-*")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("XDG_DATA_HOME", dir); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
