package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// symlinkedDir creates a real directory and a symlink to it, returning both
// with the real path symlink-resolved.
func symlinkedDir(t *testing.T) (real, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, link = filepath.Join(base, "real"), filepath.Join(base, "link")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	return real, link
}

func TestProjectForDirectoryMatchesThroughSymlink(t *testing.T) {
	real, link := symlinkedDir(t)
	cfg := &userLaunchConfig{Projects: map[string]projectEntry{"crew": {Path: real, ID: "crew"}}}
	name, _, matched, err := projectForDirectory(cfg, link, "crew")
	if err != nil || !matched || name != "crew" {
		t.Fatalf("project via symlinked dir = %q, %v, %v", name, matched, err)
	}
}

func TestBrewOwnsBinary(t *testing.T) {
	real, link := symlinkedDir(t)
	binary := filepath.Join(real, "Caskroom", "bridgectl", "2.0.0", "bridgectl")
	tests := []struct {
		name, prefix, binary string
		want                 bool
	}{
		{"canonical prefix", real, binary, true},
		{"symlinked prefix", link, binary, true},
		{"empty prefix", "", binary, false},
		{"outside Caskroom", link, filepath.Join(real, "bin", "bridgectl"), false},
		{"other cask", link, filepath.Join(real, "Caskroom", "bridgectl-other", "bridgectl"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := brewOwnsBinary(tt.prefix, tt.binary); got != tt.want {
				t.Fatalf("brewOwnsBinary(%q, %q) = %v, want %v", tt.prefix, tt.binary, got, tt.want)
			}
		})
	}
}

// A marker that records the backup through a symlinked spelling of the
// runtime's parent must still be recovered, not rejected as invalid.
func TestRecoverAgentRuntimeAcceptsSymlinkedBackupPath(t *testing.T) {
	real, link := symlinkedDir(t)
	live := filepath.Join(real, "runtime")
	backupName := ".bridgectl-agents-backup-test"
	if err := os.Mkdir(live, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(real, backupName), 0o700); err != nil {
		t.Fatal(err)
	}
	marker := agentUpdateMarker(live)
	txn := agentUpdateTransaction{Backup: filepath.Join(link, backupName), State: "rolled_back", Had: map[string]bool{}}
	data, err := json.Marshal(txn)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recoverAgentRuntime(live); err != nil {
		t.Fatalf("recoverAgentRuntime: %v", err)
	}
}

func TestRecoverAgentRuntimeRejectsNonSiblingBackup(t *testing.T) {
	real, _ := symlinkedDir(t)
	live := filepath.Join(real, "runtime")
	elsewhere := filepath.Join(t.TempDir(), ".bridgectl-agents-backup-test")
	for _, dir := range []string{live, elsewhere} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(agentUpdateTransaction{Backup: elsewhere, State: "rolled_back", Had: map[string]bool{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentUpdateMarker(live), data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := recoverAgentRuntime(live); err == nil {
		t.Fatal("backup outside the runtime parent was accepted")
	}
}
