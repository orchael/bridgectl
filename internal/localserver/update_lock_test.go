package localserver

import "testing"

func TestUpdateLeaseExclusiveAndReleased(t *testing.T) {
	stateDir := t.TempDir()
	release, err := AcquireUpdateLease(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if active, err := UpdateLeaseActive(stateDir); err != nil || !active {
		t.Fatalf("UpdateLeaseActive while held = %v, %v; want true, nil", active, err)
	}
	if _, err := AcquireUpdateLease(stateDir); err == nil {
		t.Fatal("second update lease succeeded while first was held")
	}
	release()
	release()
	if active, err := UpdateLeaseActive(stateDir); err != nil || active {
		t.Fatalf("UpdateLeaseActive after release = %v, %v; want false, nil", active, err)
	}
}
