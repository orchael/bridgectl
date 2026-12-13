package provider

import (
	"context"
	"io"
	"os"
	"os/exec"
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
// repository trust dialog; all conversation prompts use SendAgentPrompt.
func TestIssue361RealInteractiveClaudePrompts(t *testing.T) {
	if os.Getenv("AGENT361_CLAUDE_INTERACTIVE_LIVE") != "1" {
		t.Skip("set AGENT361_CLAUDE_INTERACTIVE_LIVE=1")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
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
	p := NewClaudeHooksProvider(StdioConfig{ProviderID: "claude", Binary: binary, DefaultArgs: []string{"--model", "haiku", "--permission-mode", "default"}})
	p.hookExecutable = os.Getenv("BRIDGECTL_HOOK_TEST_BINARY")
	if p.hookExecutable == "" {
		t.Fatal("BRIDGECTL_HOOK_TEST_BINARY must point to a freshly built bridgectl")
	}
	registry := bridge.NewRegistry()
	if err := registry.Register(NewExecutionModeProvider(p, p)); err != nil {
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
	versionProbe := exec.Command(binary)
	versionProbe.Env = env
	if claudeSupportsInterrupt(ctx, versionProbe) {
		p.mu.Lock()
		observer := p.sessions[id]
		p.mu.Unlock()
		if observer == nil {
			t.Fatal("missing Claude hook observer")
		}
		settings, err := os.ReadFile(observer.SettingsPath)
		if err != nil || !strings.Contains(string(settings), `"Interrupt"`) {
			t.Fatalf("Claude Interrupt hook not configured: %v", err)
		}
	}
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
			t.Logf("bootstrap snapshot error=%v cursor=%d,%d interpretation=%+v interaction=%+v", snapshotErr, snapshot.CursorCol, snapshot.CursorRow, claudeTerminalInterpreter(snapshot), info.Interaction)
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
	renderedMismatches := 0
	var replayCursor uint64
	colors := []string{"BLUE", "GREEN", "RED", "GOLD", "WHITE", "BLACK", "SILVER", "ORANGE", "PURPLE", "CYAN"}
	longOnly := os.Getenv("AGENT361_CLAUDE_LONG_ONLY") == "1"
	if longOnly {
		colors = []string{"PURPLE"}
	}
	if os.Getenv("AGENT361_CLAUDE_SHORT_INTERRUPT") == "1" {
		colors = colors[:1]
	}
	for index, color := range colors {
		promptID := uuid.NewString()
		content := "Reply with exactly " + color + ". Do not use tools."
		switch index {
		case 2:
			content = "This is a multiline prompt.\nRead each line without using tools.\nReply with exactly RED."
		case 5:
			content = "The words café, 東京, and blå are Unicode test data. Reply with exactly BLACK. Do not use tools."
		case 8:
			content = strings.Repeat("This context line tests a paste longer than the visible composer.\n", 24) + "Reply with exactly PURPLE. Do not use tools."
		}
		if longOnly {
			content = strings.Repeat("This context line tests a paste longer than the visible composer.\n", 24) + "Reply with exactly PURPLE. Do not use tools."
		}
		request := bridge.AgentPrompt{SessionID: id, PromptID: promptID, TaskID: "task", IdempotencyKey: uuid.NewString(), Content: content}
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
		if index == 4 {
			page, err := sup.GetAgentEvents(id, 0, 100)
			if err != nil || page.Gap || page.NextSequence == 0 {
				t.Fatalf("disconnect cursor: page=%+v err=%v", page, err)
			}
			replayCursor = page.NextSequence // Simulate Bridge dropping its connection here.
		}
		turnWaitStart := time.Now()
		for {
			result, err = sup.GetAgentPrompt(id, promptID)
			if err != nil {
				t.Fatal(err)
			}
			if result.Status == "delivery_unknown" {
				page, _ := sup.GetAgentEvents(id, 0, 128)
				for _, event := range page.Events {
					if event.PromptID == promptID && event.Type == "prompt.delivery_unknown" {
						t.Fatalf("prompt %d delivery unknown: %+v", index, event.Payload)
					}
				}
			}
			if result.Status == "completed" {
				break
			}
			if time.Since(turnWaitStart) > 60*time.Second {
				info, _ := sup.Get(id)
				page, _ := sup.GetAgentEvents(id, 0, 20)
				snapshot, _ := sup.GetTerminalSnapshot(id)
				lines := strings.Split(snapshot.Text, "\n")
				if snapshot.CursorRow < len(lines) {
					t.Logf("composer after delivery: %q", lines[snapshot.CursorRow])
				}
				for row, line := range lines {
					if strings.TrimSpace(line) != "" && row != snapshot.CursorRow {
						t.Logf("terminal row %d: %q", row, strings.ReplaceAll(line, os.Getenv("HOME"), "[home]"))
					}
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
		page, err := sup.GetAgentEvents(id, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		verified := false
		for _, event := range page.Events {
			if event.PromptID != promptID {
				continue
			}
			if event.Type == "prompt.verified" && event.Source == "provider-hook" {
				verified = true
			}
			if event.Type == "prompt.delivered" && event.Payload["rendered_composer_match"] == "false" {
				renderedMismatches++
			}
		}
		if !verified {
			info, _ := sup.Get(id)
			p.mu.Lock()
			observer := p.sessions[id]
			p.mu.Unlock()
			if observer != nil {
				armed, guardedPrompt, providerSession := observer.PromptGuardDiagnostic()
				t.Logf("prompt guard diagnostic: armed=%t matching_prompt=%t provider_session_present=%t", armed, guardedPrompt == promptID, providerSession != "")
			}
			var evidence []string
			for _, event := range page.Events {
				evidence = append(evidence, event.Type+"/"+event.Source+"/"+event.Verification+"/"+event.PromptID)
			}
			t.Fatalf("prompt %d completed without exact hook content verification: interaction=%+v events=%v", index, info.Interaction, evidence)
		}
		waitIdle()
	}
	t.Logf("remote turns=%d, hook-verified=%d, rendered-composer-mismatches=%d", len(colors), len(colors), renderedMismatches)
	if replayCursor != 0 {
		page, err := sup.GetAgentEvents(id, replayCursor, 100)
		if err != nil || page.Gap || len(page.Events) == 0 || page.Events[0].Sequence <= replayCursor {
			t.Fatalf("Bridge reconnect replay: cursor=%d page=%+v err=%v", replayCursor, page, err)
		}
		t.Logf("Bridge reconnect replayed %d events after cursor %d", len(page.Events), replayCursor)
	}
	if longOnly {
		return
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
		if snapshot, snapshotErr := sup.GetTerminalSnapshot(id); snapshotErr == nil {
			t.Logf("interrupt terminal observation: %+v", claudeTerminalInterpreter(snapshot))
			for row, line := range strings.Split(snapshot.Text, "\n") {
				if strings.TrimSpace(line) != "" {
					t.Logf("interrupt row %d: %q", row, strings.ReplaceAll(line, os.Getenv("HOME"), "[home]"))
				}
			}
		}
		_, nextErr := sup.SendAgentPrompt(ctx, bridge.AgentPrompt{SessionID: id, PromptID: uuid.NewString(), TaskID: "task",
			IdempotencyKey: uuid.NewString(), Content: "Reply with exactly RED. Do not use tools."})
		if nextErr == nil {
			t.Fatal("uncertain terminal interruption allowed a follow-up prompt")
		}
		t.Logf("Claude Ctrl+C input delivered, interruption outcome unknown; fail-closed interaction state=%s; follow-up refused: %v", info.Interaction.EffectiveState(), nextErr)
		if os.Getenv("AGENT361_CLAUDE_DECISIONS") == "1" {
			t.Fatal("complete decision workflow cannot continue after an unknown interruption")
		}
		return
	}
	waitIdle()
	continued, err := sup.SendAgentPrompt(ctx, bridge.AgentPrompt{SessionID: id, PromptID: uuid.NewString(), TaskID: "task",
		IdempotencyKey: uuid.NewString(), Content: "Reply with exactly RED. Do not use tools."})
	if err != nil || continued.Status != "delivered" {
		if snapshot, snapshotErr := sup.GetTerminalSnapshot(id); snapshotErr == nil {
			t.Logf("post-interrupt terminal observation: %+v cursor=%d,%d", claudeTerminalInterpreter(snapshot), snapshot.CursorCol, snapshot.CursorRow)
			for row, line := range strings.Split(snapshot.Text, "\n") {
				if strings.TrimSpace(line) != "" && row >= snapshot.CursorRow-3 {
					t.Logf("post-interrupt row %d: %q", row, strings.ReplaceAll(line, os.Getenv("HOME"), "[home]"))
				}
			}
		}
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
	t.Log("interrupt confirmed; remote follow-up completed")
	if os.Getenv("AGENT361_CLAUDE_DECISIONS") != "1" {
		return
	}
	waitIdle()
	// Keep this nondeterministic provider behavior separate from the ten-turn
	// reliability sample. Every decision is bound to the live request metadata.
	runRequest := func(label, content string, kind bridge.PendingRequestType, decision string) {
		t.Helper()
		promptID := uuid.NewString()
		prompt, err := sup.SendAgentPrompt(ctx, bridge.AgentPrompt{SessionID: id, PromptID: promptID,
			TaskID: "bosun-evaluation", IdempotencyKey: uuid.NewString(), Content: content})
		if err != nil || prompt.Status != "delivered" {
			t.Fatalf("%s prompt = %+v, %v", label, prompt, err)
		}
		var pending *bridge.AgentPendingRequest
		for started := time.Now(); time.Since(started) < 40*time.Second; {
			pending, err = sup.GetAgentPendingRequest(id)
			if err != nil {
				t.Fatalf("%s pending: %v", label, err)
			}
			if pending != nil {
				break
			}
			state, stateErr := sup.GetAgentPrompt(id, promptID)
			if stateErr != nil || state.Status == "completed" || state.Status == "failed" {
				t.Fatalf("%s ended before provider request: %+v, %v", label, state, stateErr)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if pending == nil || pending.Type != kind || pending.Revision == 0 || len(pending.Digest) != 64 || pending.PromptID != promptID {
			t.Fatalf("%s unexpected pending request: %+v", label, pending)
		}
		if kind == bridge.PendingRequestInput {
			answer := "BLUE"
			if len(pending.Choices) > 0 {
				answer = pending.Choices[0]
			}
			response, answerErr := sup.AnswerAgentQuestion(ctx, bridge.AgentQuestionAnswer{SessionID: id,
				RequestID: pending.ID, Revision: pending.Revision, Digest: pending.Digest,
				Answers: []string{answer}, IdempotencyKey: uuid.NewString()})
			if answerErr != nil || response.Status == "delivery_unknown" {
				t.Fatalf("%s answer = %+v, %v", label, response, answerErr)
			}
		} else {
			if !strings.Contains(pending.Command, `python3 -c 'print("BLUE")'`) || pending.WorkingDirectory != dir || pending.PermissionScope == "" {
				t.Fatalf("%s unsafe approval request: %+v", label, pending)
			}
			response, decisionErr := sup.DecideAgentApproval(ctx, bridge.AgentApprovalDecision{SessionID: id,
				RequestID: pending.ID, Revision: pending.Revision, Digest: pending.Digest,
				Decision: decision, IdempotencyKey: uuid.NewString()})
			if decisionErr != nil || response.Status == "delivery_unknown" {
				t.Fatalf("%s decision = %+v, %v", label, response, decisionErr)
			}
		}
		for started := time.Now(); time.Since(started) < 50*time.Second; {
			state, stateErr := sup.GetAgentPrompt(id, promptID)
			if stateErr != nil {
				t.Fatal(stateErr)
			}
			if state.Status == "completed" || decision == "reject" && state.Status == "cancelled" {
				expected := "completed"
				if decision == "reject" {
					expected = "interrupted" // Claude reports a denied tool as an interrupted turn.
				}
				if result, resultErr := sup.GetAgentTurnResult(id, prompt.TurnID); resultErr != nil || result.Status != expected {
					t.Fatalf("%s turn = %+v, %v", label, result, resultErr)
				}
				t.Logf("%s request resolved: type=%s decision=%s", label, kind, decision)
				waitIdle()
				return
			}
			if state.Status == "failed" || state.Status == "delivery_unknown" {
				t.Fatalf("%s prompt outcome: %+v", label, state)
			}
			time.Sleep(50 * time.Millisecond)
		}
		info, _ := sup.Get(id)
		pendingAfter, _ := sup.GetAgentPendingRequest(id)
		promptAfter, _ := sup.GetAgentPrompt(id, promptID)
		page, _ := sup.GetAgentEvents(id, 0, 100)
		var relevant []string
		for _, event := range page.Events {
			if event.PromptID == promptID {
				relevant = append(relevant, event.Type+"/"+event.Source)
			}
		}
		t.Logf("%s timeout: interaction=%+v prompt=%+v pending=%+v events=%v", label, info.Interaction, promptAfter, pendingAfter, relevant)
		if snapshot, snapshotErr := sup.GetTerminalSnapshot(id); snapshotErr == nil {
			t.Logf("%s terminal view=%+v cursor=%d,%d", label, claudeTerminalInterpreter(snapshot), snapshot.CursorCol, snapshot.CursorRow)
			for row, line := range strings.Split(snapshot.Text, "\n") {
				if strings.TrimSpace(line) != "" && row >= snapshot.CursorRow-5 {
					t.Logf("terminal row %d: %q", row, line)
				}
			}
		}
		t.Fatalf("%s did not complete", label)
	}
	runRequest("question", "Use AskUserQuestion to ask which color, BLUE or GREEN, I want in a report. Wait for the answer. Reply with the choice. Do not use other tools.", bridge.PendingRequestInput, "")
	runRequest("approve", `For this disposable repository evaluation, use Bash to run exactly python3 -c 'print("BLUE")'. Ask permission if needed, then report the output. Do not use other tools.`, bridge.PendingRequestApproval, "approve_once")
	runRequest("reject", `For this disposable repository evaluation, use Bash to run exactly python3 -c 'print("BLUE")' again. Ask permission if needed, then report if it was denied. Do not use other tools.`, bridge.PendingRequestApproval, "reject")
	continuedAfterReject, err := sup.SendAgentPrompt(ctx, bridge.AgentPrompt{SessionID: id, PromptID: uuid.NewString(),
		TaskID: "bosun-evaluation", IdempotencyKey: uuid.NewString(), Content: "After the denied command, reply with exactly GREEN. Do not use tools."})
	if err != nil || continuedAfterReject.Status != "delivered" {
		t.Fatalf("follow-up after rejection = %+v, %v", continuedAfterReject, err)
	}
	for started := time.Now(); time.Since(started) < 50*time.Second; {
		result, resultErr := sup.GetAgentTurnResult(id, continuedAfterReject.TurnID)
		if resultErr == nil && result.Status == "completed" && strings.Contains(result.Text, "GREEN") {
			t.Log("follow-up after remote rejection completed")
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("follow-up after rejection did not complete")
}
