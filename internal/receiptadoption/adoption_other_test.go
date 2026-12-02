//go:build !linux

package receiptadoption

import (
	"errors"
	"testing"
)

func TestJournalUnavailableWithoutLinuxOwnershipChecks(t *testing.T) {
	dir := t.TempDir()
	if _, err := Create(dir); !errors.Is(err, ErrPending) {
		t.Fatalf("Create: expected pending on this platform, got %v", err)
	}
	if _, err := Open(dir); !errors.Is(err, ErrPending) {
		t.Fatalf("Open: expected pending on this platform, got %v", err)
	}
}
