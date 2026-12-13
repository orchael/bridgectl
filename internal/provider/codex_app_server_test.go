package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/orchael/bridgectl/internal/bridge"
	"github.com/orchael/bridgectl/internal/codexapp"
)

func newTestCodexAppServerProvider(binary string) *CodexAppServerProvider {
	return NewCodexAppServerProvider(StdioConfig{
		ProviderID:   "codex-app-server",
		Binary:       binary,
		StartupProbe: "none",
	})
}

func TestCodexAppServer_IdentityAndCapabilities(t *testing.T) {
	p := newTestCodexAppServerProvider("codex")
	if p.ID() != "codex-app-server" {
		t.Fatalf("ID() = %q, want codex-app-server", p.ID())
	}
	if p.Binary() != "codex" {
		t.Fatalf("Binary() = %q, want codex", p.Binary())
	}
	caps := p.InteractionCapabilities()
	if caps != codexapp.Capabilities {
		t.Fatalf("InteractionCapabilities() = %+v, want exactly codexapp.Capabilities %+v", caps, codexapp.Capabilities)
	}
}

func TestCodexAppServer_WatchInteraction_UnknownSession(t *testing.T) {
	p := newTestCodexAppServerProvider("codex")
	_, err := p.WatchInteraction(context.Background(), "never-started", bridge.SessionConfig{})
	if err == nil {
		t.Fatal("expected an error watching a session BuildCommand never started")
	}
}

func TestCodexAppServer_BuildCommand_MissingBinary(t *testing.T) {
	p := newTestCodexAppServerProvider("bridgectl-definitely-not-a-real-binary")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := p.BuildCommand(ctx, bridge.SessionConfig{SessionID: "s1", RepoPath: t.TempDir()})
	if err == nil {
		t.Fatal("expected an error for a nonexistent binary")
	}
}

func TestCodexRelayForwardsExplicitQuestionFeature(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CODEX_API_KEY", "test-key-not-used")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := NewCodexAppServerProvider(StdioConfig{ProviderID: "codex", Binary: binary, StartupProbe: "none",
		DefaultArgs: []string{"--enable", "default_mode_request_user_input"}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app, _, err := p.launchCommands(ctx, bridge.SessionConfig{SessionID: "questions", RepoPath: t.TempDir()}, "unix:///tmp/test.sock")
	if err != nil {
		t.Fatal(err)
	}
	if !codexQuestionFeatureEnabled(app.Args) {
		t.Fatalf("explicitly enabled question feature was lost before relay startup: %q", app.Args)
	}
}

func TestFreeLocalPort_ReturnsUsablePort(t *testing.T) {
	port, err := freeLocalPort()
	if err != nil {
		t.Fatal(err)
	}
	if port <= 0 {
		t.Fatalf("port = %d, want > 0", port)
	}
	l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatalf("port %d was not actually free: %v", port, err)
	}
	_ = l.Close()
}

func TestWaitForPort_SucceedsOnceListening(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	port := l.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if !waitForPort(ctx, "127.0.0.1", port, 2*time.Second) {
		t.Fatal("waitForPort returned false for an already-listening port")
	}
}

func TestWaitForPort_TimesOutWhenNothingListens(t *testing.T) {
	port, err := freeLocalPort()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if waitForPort(ctx, "127.0.0.1", port, 300*time.Millisecond) {
		t.Fatal("waitForPort returned true for a port nothing is listening on")
	}
}

func TestWaitForPort_RespectsCancellation(t *testing.T) {
	port, err := freeLocalPort()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if waitForPort(ctx, "127.0.0.1", port, 10*time.Second) {
		t.Fatal("waitForPort returned true despite a cancelled context")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("waitForPort did not return promptly on cancellation")
	}
}

// --- Real-binary integration test ---
//
// This exercises the genuine `codex` binary present in the environment
// (verified against the real app-server protocol during development — see
// docs/codex-app-server-observer.md). It never needs OpenAI/ChatGPT
// credentials: thread/start and an "idle" ThreadStatus are both available
// locally, before any real model call is attempted. It is skipped, not
// failed, both when `codex` isn't on PATH (e.g. most CI runners) and when
// no usable credential is resolvable (e.g. a dev machine with the binary
// installed but never logged in, or a stale/deleted auth.json) — BuildCommand
// calls applyCodexHomeAuth unconditionally, so without this second check the
// test would fail rather than skip on exactly that machine shape.
func TestCodexAppServer_RealBinary_CompanionStartsAndObserverSeesIdle(t *testing.T) {
	binPath, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex binary not on PATH; skipping real app-server integration test")
	}
	if _, err := resolveCodexAuth(os.Environ()); err != nil {
		t.Skipf("no usable Codex credential resolvable (%v); skipping real app-server integration test", err)
	}

	p := newTestCodexAppServerProvider(binPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg := bridge.SessionConfig{SessionID: "real-test-session", RepoPath: t.TempDir()}
	tuiCmd, err := p.BuildCommand(ctx, cfg)
	if err != nil {
		t.Fatalf("BuildCommand: %v", err)
	}
	if tuiCmd == nil {
		t.Fatal("BuildCommand returned a nil command")
	}
	// Deliberately never Start tuiCmd: this test verifies the companion
	// app-server + observer wiring, which needs no real TUI/terminal.
	// thread/start below stands in for what the real TUI would do.

	interactions, err := p.WatchInteraction(ctx, cfg.SessionID, cfg)
	if err != nil {
		t.Fatalf("WatchInteraction: %v", err)
	}

	p.mu.Lock()
	sess, ok := p.sessions[cfg.SessionID]
	p.mu.Unlock()
	if !ok {
		t.Fatal("companion app-server session was not recorded")
	}
	_ = sess
	endpoint := tuiCmd.Args[2]
	if !strings.HasPrefix(endpoint, "unix://") {
		t.Fatalf("companion relay is not a private Unix socket: %q", endpoint)
	}
	info, err := os.Stat(filepath.Dir(strings.TrimPrefix(endpoint, "unix://")))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("relay socket directory must be private: mode=%v", info.Mode())
	}

	simulateTUIThreadStart(t, endpoint)

	select {
	case got := <-interactions:
		if got.EffectiveState() != bridge.InteractionIdle && got.EffectiveState() != bridge.InteractionWorking {
			t.Fatalf("state = %q, want idle or working from a freshly created thread", got.EffectiveState())
		}
		if got.Evidence.Source != "codex-app-server" {
			t.Fatalf("Evidence.Source = %q, want codex-app-server", got.Evidence.Source)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("observer never reported an interaction state for the real thread")
	}
}

// simulateTUIThreadStart connects to the companion app-server exactly like
// the real `codex --remote` TUI would (a second client on the same
// endpoint) and calls thread/start, so the provider's observer connection
// has something real to see — without needing OpenAI/ChatGPT credentials,
// since thread creation and its initial "idle" status don't call the model.
func simulateTUIThreadStart(t *testing.T, wsURL string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := codexapp.DialAppServer(ctx, wsURL)
	if err != nil {
		t.Fatalf("simulated TUI dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	send := func(id int, method string, params any) {
		b, marshalErr := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatalf("simulated TUI write: %v", err)
		}
	}
	readOne := func() map[string]any {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("simulated TUI read: %v", err)
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		return m
	}

	send(1, "initialize", map[string]any{"clientInfo": map[string]any{"name": "sim-tui", "version": "1"}})
	for {
		m := readOne()
		if _, hasMethod := m["method"]; !hasMethod {
			break // response to id 1
		}
	}
	send(2, "thread/start", map[string]any{"cwd": t.TempDir()})
	for {
		m := readOne()
		if _, hasMethod := m["method"]; !hasMethod {
			break // response to id 2
		}
	}
}

func TestCodexAppServer_CompanionEndpoint_UnknownSession(t *testing.T) {
	p := newTestCodexAppServerProvider("codex")
	if _, ok := p.CompanionEndpoint("never-started"); ok {
		t.Fatal("expected ok=false for a session BuildCommand never started")
	}
}

// --- companionLogTail ---

func TestCompanionLogTail_EmptyPath(t *testing.T) {
	if got := companionLogTail(""); got != "" {
		t.Fatalf("companionLogTail(%q) = %q, want empty", "", got)
	}
}

func TestCompanionLogTail_NonexistentFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "does-not-exist.log")
	if got := companionLogTail(path); got != "" {
		t.Fatalf("companionLogTail(nonexistent) = %q, want empty", got)
	}
}

func TestCompanionLogTail_EmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.log")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := companionLogTail(path); got != "" {
		t.Fatalf("companionLogTail(empty file) = %q, want empty", got)
	}
}

func TestCompanionLogTail_ShortContentIncludesAllLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "short.log")
	content := "Error: Cannot find module 'codex.js'\nstack trace line\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got := companionLogTail(path)
	if !strings.Contains(got, "companion app-server output:") {
		t.Fatalf("companionLogTail(short) = %q, want a header line", got)
	}
	if !strings.Contains(got, "Error: Cannot find module 'codex.js'") || !strings.Contains(got, "stack trace line") {
		t.Fatalf("companionLogTail(short) = %q, want both lines present", got)
	}
}

func TestCompanionLogTail_TruncatesToLastTwentyLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "long.log")
	var b strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&b, "line-%02d\n", i)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	got := companionLogTail(path)
	for i := 1; i <= 10; i++ {
		if strings.Contains(got, fmt.Sprintf("line-%02d\n", i)) || strings.HasSuffix(got, fmt.Sprintf("line-%02d", i)) {
			t.Fatalf("companionLogTail(30 lines) unexpectedly contains dropped line-%02d: %q", i, got)
		}
	}
	for i := 11; i <= 30; i++ {
		want := fmt.Sprintf("line-%02d", i)
		if !strings.Contains(got, want) {
			t.Fatalf("companionLogTail(30 lines) missing retained %q: %q", want, got)
		}
	}
}
