package provider

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/orchael/bridgectl/internal/bridge"
)

// Opt-in real-provider smoke. The one terminal Enter dismisses Codex startup;
// every prompt and interruption under test uses the app-server protocol.
func TestIssue361RealCodexPromptAndInterrupt(t *testing.T) {
	if os.Getenv("AGENT361_LIVE") != "1" {
		t.Skip("set AGENT361_LIVE=1 for authenticated Codex control smoke")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	// The ordinary Codex home may contain a large thread history. Copy only
	// the credential into a private temporary home so the TUI cannot load
	// unrelated historical threads or exceed the bounded relay frame limit.
	auth, err := resolveCodexAuth(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	isolatedHome := t.TempDir()
	seed := auth.seed
	if len(seed) == 0 {
		seed, err = os.ReadFile(filepath.Join(auth.home, "auth.json"))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(isolatedHome, "auth.json"), seed, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", isolatedHome)
	p := newTestCodexAppServerProvider("codex")
	cfg := bridge.SessionConfig{SessionID: "issue361-live", RepoPath: t.TempDir()}
	cmd, err := p.BuildCommand(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Args = append(cmd.Args, "-c", "check_for_update_on_startup=false")
	updates, err := p.WatchInteraction(ctx, cfg.SessionID, cfg)
	if err != nil {
		t.Fatal(err)
	}
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = terminal.Close() }()
	defer func() { cancel(); _ = cmd.Wait() }()
	log, err := os.CreateTemp(t.TempDir(), "codex-tui-*.log")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = log.Close() }()
	go func() { _, _ = io.Copy(log, terminal) }()
	time.Sleep(8 * time.Second)
	_, _ = terminal.Write([]byte("\r"))
	waitState := func(want bridge.InteractionStateValue) {
		t.Helper()
		for {
			select {
			case update, ok := <-updates:
				if !ok {
					t.Fatalf("observer closed waiting for %s", want)
				}
				if update.State == want {
					return
				}
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s; inspect %s", want, log.Name())
			}
		}
	}
	waitState(bridge.InteractionIdle)
	if caps := p.AgentControlCapabilities(cfg.SessionID); !caps.StructuredPromptSupported || !caps.TurnInterruptionSupported || caps.EventReplaySupported {
		t.Fatalf("unexpected real Codex capabilities: %+v", caps)
	}
	if err := p.SendInstruction(ctx, cfg.SessionID, "Use the shell to run sleep 30, then reply with exactly BLUE. Do not edit any files."); err != nil {
		t.Fatalf("structured prompt: %v", err)
	}
	waitState(bridge.InteractionWorking)
	turnID := p.ActiveTurnID(cfg.SessionID)
	if turnID == "" {
		t.Fatal("provider did not report an active turn ID")
	}
	if err := p.InterruptTurn(ctx, cfg.SessionID, turnID); err != nil {
		t.Fatalf("structured interrupt: %v", err)
	}
	waitState(bridge.InteractionIdle)
	waitOutcome := func(kind, summary string) {
		t.Helper()
		deadline := time.NewTimer(10 * time.Second)
		defer deadline.Stop()
		for {
			window, err := p.ObserveActivity(cfg.SessionID, 0, 100, 30000)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range window.Events {
				if event.Kind == kind && event.Summary == summary {
					return
				}
			}
			select {
			case <-deadline.C:
				t.Fatalf("provider did not confirm %s/%s: %+v", kind, summary, window.Events)
			case <-ctx.Done():
				t.Fatalf("session ended before %s/%s: %v", kind, summary, ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	waitOutcome("outcome", "interrupted")
	if err := p.SendInstruction(ctx, cfg.SessionID, "Reply with exactly GREEN. Do not run tools."); err != nil {
		t.Fatalf("follow-up structured prompt: %v", err)
	}
	waitState(bridge.InteractionWorking)
	waitState(bridge.InteractionIdle)
	waitOutcome("result", "GREEN")
}
