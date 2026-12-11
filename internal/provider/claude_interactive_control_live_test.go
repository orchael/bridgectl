package provider

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/vt"
	"github.com/google/uuid"
	"github.com/orchael/bridgectl/internal/bridge"
)

// Real, subscription-authenticated Supervisor test for ordinary interactive
// Claude sessions. The only direct terminal input accepts the disposable
// repository trust dialog; both conversation prompts use SendAgentPrompt.
func TestIssue361RealInteractiveClaudePrompts(t *testing.T) {
	if os.Getenv("AGENT361_CLAUDE_INTERACTIVE_LIVE") != "1" {
		t.Skip("set AGENT361_CLAUDE_INTERACTIVE_LIVE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	dir := t.TempDir()
	store, err := bridge.NewBoltSessionStore(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	binary := os.Getenv("AGENT361_CLAUDE_BINARY")
	if binary == "" {
		binary = "claude"
	}
	p := NewClaudeHooksProvider(StdioConfig{ProviderID: "claude", Binary: binary, DefaultArgs: []string{"--model", "haiku", "--permission-mode", "plan"}})
	p.hookExecutable = os.Getenv("BRIDGECTL_HOOK_TEST_BINARY")
	if p.hookExecutable == "" {
		t.Fatal("BRIDGECTL_HOOK_TEST_BINARY must point to a freshly built bridgectl")
	}
	registry := bridge.NewRegistry()
	if err := registry.Register(p); err != nil {
		t.Fatal(err)
	}
	sup := bridge.NewSupervisor(registry, bridge.DefaultPolicy(), 65536, 0, bridge.WithStore(store))
	defer sup.Close()
	id := uuid.NewString()
	env := make([]string, 0, len(os.Environ()))
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "CLAUDECODE=") && !strings.HasPrefix(value, "CLAUDE_CODE_CHILD") && !strings.HasPrefix(value, "CLAUDE_CODE_ENTRYPOINT=") {
			env = append(env, value)
		}
	}
	_, err = sup.Start(ctx, bridge.SessionConfig{SessionID: id, ProjectID: uuid.NewString(), RepoPath: dir,
		Options: map[string]string{"provider": "claude"}, Env: env, InitialCols: 120, InitialRows: 40})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sup.Stop(id, true) }()
	if _, err := sup.Attach(id, "bootstrap", 0, bridge.AttachRoleWriter); err != nil {
		t.Fatal(err)
	}
	bootstrapStarted := time.Now()
	for {
		snapshot, snapshotErr := sup.GetTerminalSnapshot(id)
		info, infoErr := sup.Get(id)
		if infoErr == nil && info.Interaction.EffectiveState() == bridge.InteractionIdle && snapshotErr == nil &&
			(claudeTerminalInterpreter(snapshot).ReadyForPrompt || claudeTerminalInterpreter(snapshot).ComposerRecognized && snapshot.CursorCol == 2) {
			break // A previously trusted disposable directory can skip the dialog.
		}
		if snapshotErr == nil && strings.Contains(snapshot.Text, "Yes, I trust this folder") && strings.Contains(snapshot.Text, "Enter to confirm") {
			if _, err := sup.WriteInput(id, "bootstrap", []byte("\r")); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if snapshotErr == nil && strings.Contains(snapshot.Text, "Autocompact now defaults") && strings.Contains(snapshot.Text, "enter to confirm") {
			if _, err := sup.WriteInput(id, "bootstrap", []byte("\r")); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if time.Since(bootstrapStarted) > 30*time.Second {
			t.Logf("bootstrap snapshot error=%v interaction=%+v", snapshotErr, info.Interaction)
			if snapshotErr == nil {
				lines := strings.Split(snapshot.Text, "\n")
				for row := 0; row < len(lines); row++ {
					if strings.TrimSpace(lines[row]) != "" && !strings.Contains(lines[row], "@") && !strings.Contains(lines[row], "Welcome") {
						t.Logf("bootstrap row %d: %q", row, lines[row])
					}
				}
			}
			t.Fatal("Claude bootstrap did not reach a trust dialog or an idle composer")
		}
		select {
		case <-ctx.Done():
			t.Fatal("Claude trust dialog did not render")
		case <-time.After(100 * time.Millisecond):
		}
	}
	if _, err := sup.Detach(id, "bootstrap"); err != nil {
		t.Fatal(err)
	}
	waitIdle := func() {
		t.Helper()
		started := time.Now()
		for {
			info, err := sup.Get(id)
			if err != nil {
				t.Fatal(err)
			}
			if info.Interaction.EffectiveState() == bridge.InteractionIdle {
				time.Sleep(500 * time.Millisecond)
				return
			}
			if time.Since(started) > 30*time.Second {
				state, attachErr := sup.Attach(id, "diagnostic", 0, bridge.AttachRoleObserver)
				if attachErr == nil {
					emu := vt.NewEmulator(120, 40)
					_ = emu.InputPipe().(io.Closer).Close()
					_, _ = emu.Write(state.Checkpoint)
					lines := strings.Split(emu.String(), "\n")
					for row, line := range lines {
						if row >= 10 && strings.TrimSpace(line) != "" && !strings.Contains(line, "@") {
							t.Logf("screen row %d: %q", row, line)
						}
					}
					_, _ = sup.Detach(id, "diagnostic")
				}
				t.Fatalf("Claude did not become idle: interaction=%+v", info.Interaction)
			}
			select {
			case <-ctx.Done():
				t.Fatal("Claude did not become idle")
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	waitIdle()
	if caps, err := sup.GetAgentControlCapabilities(id); err != nil || !caps.StructuredPromptSupported || caps.PromptAcknowledgementSupported {
		t.Fatalf("capabilities = %+v, %v", caps, err)
	}
	for index, color := range []string{"BLUE", "GREEN"} {
		promptID := uuid.NewString()
		request := bridge.AgentPrompt{SessionID: id, PromptID: promptID, TaskID: "task", IdempotencyKey: uuid.NewString(), Content: "Reply with exactly " + color + ". Do not use tools."}
		result, err := sup.SendAgentPrompt(ctx, request)
		if err != nil || result.Status != "delivered" {
			if snapshot, snapshotErr := sup.GetTerminalSnapshot(id); snapshotErr == nil {
				lines := strings.Split(snapshot.Text, "\n")
				if snapshot.CursorRow < len(lines) {
					t.Logf("live composer: cursor=%d,%d line=%q", snapshot.CursorCol, snapshot.CursorRow, lines[snapshot.CursorRow])
				}
			}
			if state, attachErr := sup.Attach(id, "diagnostic-prompt", 0, bridge.AttachRoleObserver); attachErr == nil {
				emu := vt.NewEmulator(120, 40)
				_ = emu.InputPipe().(io.Closer).Close()
				_, _ = emu.Write(state.Checkpoint)
				cursor := emu.CursorPosition()
				t.Logf("cursor=%d,%d checkpoint=%d", cursor.X, cursor.Y, len(state.Checkpoint))
				for _, x := range []int{0, 1, 2, 3, 4, 5} {
					if cell := emu.CellAt(x, cursor.Y); cell != nil {
						t.Logf("cell %d: %q attrs=%d style=%q", x, cell.Content, cell.Style.Attrs, cell.Style.String())
					}
				}
				for row, line := range strings.Split(emu.String(), "\n") {
					if row >= 10 && strings.TrimSpace(line) != "" && !strings.Contains(line, "@") {
						t.Logf("screen row %d: %q", row, line)
					}
				}
				_, _ = sup.Detach(id, "diagnostic-prompt")
			}
			t.Fatalf("prompt %d = %+v, %v", index, result, err)
		}
		t.Logf("prompt %d delivered: turn=%s", index, result.TurnID)
		turnWaitStart := time.Now()
		for {
			result, err = sup.GetAgentPrompt(id, promptID)
			if err != nil {
				t.Fatal(err)
			}
			if result.Status == "completed" {
				break
			}
			if time.Since(turnWaitStart) > 20*time.Second {
				info, _ := sup.Get(id)
				page, _ := sup.GetAgentEvents(id, 0, 20)
				snapshot, _ := sup.GetTerminalSnapshot(id)
				lines := strings.Split(snapshot.Text, "\n")
				if snapshot.CursorRow < len(lines) {
					t.Logf("composer after delivery: %q", lines[snapshot.CursorRow])
				}
				t.Fatalf("no completion: prompt=%+v interaction=%+v events=%+v", result, info.Interaction, page.Events)
			}
			select {
			case <-ctx.Done():
				t.Fatalf("prompt %d never completed: %+v", index, result)
			case <-time.After(100 * time.Millisecond):
			}
		}
		turn, err := sup.GetAgentTurnResult(id, result.TurnID)
		if err != nil || turn.Status != "completed" || !strings.Contains(turn.Text, color) {
			t.Fatalf("turn %d = %+v, %v", index, turn, err)
		}
		waitIdle()
	}
	interruptPromptID := uuid.NewString()
	interruptPrompt, err := sup.SendAgentPrompt(ctx, bridge.AgentPrompt{SessionID: id, PromptID: interruptPromptID,
		TaskID: "task", IdempotencyKey: uuid.NewString(), Content: "Write a detailed 3000 word explanation of Go concurrency. Do not use tools."})
	if err != nil || interruptPrompt.Status != "delivered" {
		t.Fatalf("interrupt prompt = %+v, %v", interruptPrompt, err)
	}
	for {
		info, err := sup.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if info.Interaction.EffectiveState() == bridge.InteractionWorking {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("interrupt turn never started")
		case <-time.After(25 * time.Millisecond):
		}
	}
	for started := time.Now(); ; {
		snapshot, err := sup.GetTerminalSnapshot(id)
		if err == nil && claudeTerminalInterpreter(snapshot).WorkingIndicator {
			break
		}
		if time.Since(started) > 15*time.Second {
			t.Fatal("Claude did not render the active-turn interrupt hint")
		}
		time.Sleep(25 * time.Millisecond)
	}
	receipt, err := sup.InterruptTurnWithReceipt(ctx, id, interruptPrompt.TurnID)
	if err != nil || !receipt.TerminalInputDelivered || receipt.ProviderAccepted {
		t.Fatalf("interrupt receipt = %+v, %v", receipt, err)
	}
	interrupted := false
	for start := time.Now(); time.Since(start) < 20*time.Second; {
		state, err := sup.GetAgentPrompt(id, interruptPromptID)
		if err != nil {
			t.Fatal(err)
		}
		if state.Status == "cancelled" {
			interrupted = true
			break
		}
		if state.Status == "completed" {
			t.Fatal("turn completed before interruption was observed")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !interrupted {
		info, _ := sup.Get(id)
		_, nextErr := sup.SendAgentPrompt(ctx, bridge.AgentPrompt{SessionID: id, PromptID: uuid.NewString(), TaskID: "task",
			IdempotencyKey: uuid.NewString(), Content: "Reply with exactly RED. Do not use tools."})
		if nextErr == nil {
			t.Fatal("uncertain terminal interruption allowed a follow-up prompt")
		}
		t.Logf("Claude Esc input delivered, interruption outcome unknown; fail-closed interaction state=%s; follow-up refused: %v", info.Interaction.EffectiveState(), nextErr)
		return
	}
	continued, err := sup.SendAgentPrompt(ctx, bridge.AgentPrompt{SessionID: id, PromptID: uuid.NewString(), TaskID: "task",
		IdempotencyKey: uuid.NewString(), Content: "Reply with exactly RED. Do not use tools."})
	if err != nil || continued.Status != "delivered" {
		t.Fatalf("prompt after interrupt = %+v, %v", continued, err)
	}
	for {
		state, err := sup.GetAgentPrompt(id, continued.PromptID)
		if err != nil {
			t.Fatal(err)
		}
		if state.Status == "completed" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("continuation did not complete")
		case <-time.After(100 * time.Millisecond):
		}
	}
}
