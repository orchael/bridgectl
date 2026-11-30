package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/orchael/bridgectl/internal/bridgecontrol"
)

func TestRequireBridgeControlUsesExecutionHostState(t *testing.T) {
	dir := t.TempDir()
	s := &BridgeServer{diagnoseStateDir: dir}
	if err := s.requireBridgeControl(); err == nil {
		t.Fatal("missing execution-host control state was accepted")
	}
	metadata := []byte(`{"installation_id":"machine-a","control_endpoint":"wss://bridge.example/control","bridge_url":"https://bridge.example"}`)
	if err := os.WriteFile(filepath.Join(dir, "bridge-enrollment.json"), metadata, 0o600); err != nil {
		t.Fatal(err)
	}
	statusPath := filepath.Join(dir, bridgecontrol.StatusFileName)
	connected := bridgecontrol.Status{State: bridgecontrol.StateConnected, InstallationID: "machine-a", UpdatedAt: time.Now()}
	if err := bridgecontrol.WriteStatus(statusPath, connected); err != nil {
		t.Fatal(err)
	}
	if err := s.requireBridgeControl(); err != nil {
		t.Fatalf("connected execution host: %v", err)
	}
	if err := s.requireBridgeControl("https://bridge.example/"); err != nil {
		t.Fatalf("matching Bridge origin: %v", err)
	}
	if err := s.requireBridgeControl("https://other.example"); err == nil {
		t.Fatal("wrong Bridge origin was accepted")
	}
	connected.InstallationID = "other-machine"
	if err := bridgecontrol.WriteStatus(statusPath, connected); err != nil {
		t.Fatal(err)
	}
	if err := s.requireBridgeControl(); err == nil {
		t.Fatal("wrong installation was accepted")
	}
	connected.InstallationID = "machine-a"
	connected.UpdatedAt = time.Now().Add(-bridgecontrol.StatusStaleAfter - time.Second)
	if err := bridgecontrol.WriteStatus(statusPath, connected); err != nil {
		t.Fatal(err)
	}
	if err := s.requireBridgeControl(); err == nil {
		t.Fatal("stale control heartbeat was accepted")
	}
}
