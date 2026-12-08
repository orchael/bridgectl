package localserver

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
)

func TestDiscoverProviderIDs(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	for _, name := range []string{"claude", "codex", "opencode", "agy"} {
		fakeProviderBinary(t, binDir, name)
	}

	ids, err := DiscoverProviderIDs("")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(ids)
	want := []string{"claude", "claude-edit", "claude-review", "codex", "codex-app-server", "codex-edit", "codex-review", "echo", "gemini", "opencode"}
	if len(ids) != len(want) {
		t.Fatalf("detected IDs = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("detected IDs = %v, want %v", ids, want)
		}
	}

	configPath := filepath.Join(t.TempDir(), "bridge.yaml")
	configYAML := "providers:\n  claude:\n    binary: /opt/claude\n    stream_json: true\n  custom:\n    binary: /opt/custom\n"
	if err := os.WriteFile(configPath, []byte(configYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	ids, err = DiscoverProviderIDs(configPath)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(ids)
	want = []string{"claude", "codex", "codex-app-server", "codex-edit", "codex-review", "custom", "echo", "gemini", "opencode"}
	if len(ids) != len(want) {
		t.Fatalf("configured IDs = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("configured IDs = %v, want %v", ids, want)
		}
	}

	if _, err := DiscoverProviderIDs(filepath.Join(t.TempDir(), "missing.yaml")); err == nil {
		t.Fatal("expected a missing config error")
	}
}

func TestIsServerListening(t *testing.T) {
	dir := t.TempDir()
	if IsServerListening(dir) {
		t.Fatal("empty state directory has a listening server")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if err := os.WriteFile(filepath.Join(dir, "server.addr"), []byte(addr), 0o600); err != nil {
		t.Fatal(err)
	}
	if !IsServerListening(dir) {
		t.Fatal("recorded TCP listener was not detected")
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if IsServerListening(dir) {
		t.Fatal("stale address was considered listening")
	}
}

func fakeProviderBinary(t *testing.T, dir, name string) {
	t.Helper()
	content := []byte("#!/bin/sh\n")
	if runtime.GOOS == "windows" {
		name += ".cmd"
		content = []byte("@echo off\r\n")
	}
	if err := os.WriteFile(filepath.Join(dir, name), content, 0o755); err != nil {
		t.Fatal(err)
	}
}
