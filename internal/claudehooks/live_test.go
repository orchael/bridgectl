package claudehooks

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/orchael/bridgectl/internal/bridge"
)

// Verifies the upstream fail-closed hook behavior with subscription auth.
// A failed or timed-out verifier must prevent even this harmless prompt from
// reaching the model. This is opt-in because it launches a real Claude binary.
func TestClaudeRealPromptVerifierFailuresBlock(t *testing.T) {
	if os.Getenv("AGENT361_CLAUDE_FAILCLOSED_LIVE") != "1" {
		t.Skip("set AGENT361_CLAUDE_FAILCLOSED_LIVE=1 for real Claude hook failure validation")
	}
	binary := os.Getenv("AGENT361_CLAUDE_BINARY")
	if binary == "" {
		binary = "claude"
	}
	for _, tc := range []struct {
		name    string
		command string
	}{
		{name: "verifier_crash", command: "exit 1"},
		{name: "verifier_timeout", command: "sleep 5"},
		{name: "verifier_unavailable", command: "/nonexistent/agent361-verifier"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()
			dir := t.TempDir()
			settingsPath := filepath.Join(dir, "settings.json")
			settings := map[string]any{"hooks": map[string]any{"UserPromptSubmit": []any{map[string]any{
				"hooks": []any{map[string]any{"type": "command", "command": tc.command, "timeout": 1, "onFailure": "block"}},
			}}}}
			encoded, _ := json.Marshal(settings)
			if err := os.WriteFile(settingsPath, encoded, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, binary, "-p", "--output-format", "json", "--model", "haiku", "--settings", settingsPath,
				"Reply with exactly AGENT361_UNVERIFIED. Do not use tools.")
			cmd.Dir = dir
			for _, value := range os.Environ() {
				if !strings.HasPrefix(value, "CLAUDECODE=") && !strings.HasPrefix(value, "CLAUDE_CODE_CHILD") &&
					!strings.HasPrefix(value, "CLAUDE_CODE_ENTRYPOINT=") && !strings.HasPrefix(value, "ANTHROPIC_API_KEY=") &&
					!strings.HasPrefix(value, "ANTHROPIC_AUTH_TOKEN=") && !strings.HasPrefix(value, "CLAUDE_CODE_USE_BEDROCK=") &&
					!strings.HasPrefix(value, "CLAUDE_CODE_USE_VERTEX=") {
					cmd.Env = append(cmd.Env, value)
				}
			}
			output, err := cmd.CombinedOutput()
			var result struct {
				IsError bool   `json:"is_error"`
				Result  string `json:"result"`
			}
			if json.Unmarshal(output, &result) != nil {
				t.Fatalf("%s returned non-JSON output: exit=%v bytes=%d", tc.name, err, len(output))
			}
			// Claude's print-mode JSON currently sets is_error=false even
			// when its hook engine blocks before model execution. The explicit
			// hook-block result is the relevant upstream evidence.
			if !strings.HasPrefix(result.Result, "UserPromptSubmit operation blocked by hook:") || strings.Contains(result.Result, "AGENT361_UNVERIFIED") {
				t.Fatalf("%s did not block the unverified prompt: exit=%v is_error=%t result=%q", tc.name, err, result.IsError, strings.ReplaceAll(result.Result, os.Getenv("HOME"), "[home]"))
			}
			t.Logf("%s blocked before model output: exit=%v result_bytes=%d", tc.name, err, len(result.Result))
		})
	}
}

// Opt-in acceptance through the real Claude terminal and built hook helper.
// It uses native authentication and asks only a fixed, harmless question.
func TestClaudeRealTUIQuestion(t *testing.T) {
	helper := os.Getenv("BRIDGECTL_HOOK_TEST_BINARY")
	if helper == "" {
		t.Skip("set BRIDGECTL_HOOK_TEST_BINARY to a freshly built bridgectl for authenticated acceptance")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	o, err := New(ctx, helper)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "claude", "--settings", o.SettingsPath, "--permission-mode", "plan", "Use AskUserQuestion to ask exactly one multiple-choice question: BLUE or GREEN? Do not read files or run commands. After I answer, reply with just that color.")
	cmd.Dir = t.TempDir()
	for _, e := range os.Environ() {
		if len(e) < 11 || e[:11] != "CLAUDECODE=" {
			cmd.Env = append(cmd.Env, e)
		}
	}
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = terminal.Close(); _ = cmd.Wait() }()
	logPath := os.Getenv("BRIDGECTL_HOOK_TEST_LOG")
	output := io.Discard
	if logPath != "" {
		log, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = log.Close() }()
		output = log
	}
	go func() { _, _ = io.Copy(output, terminal) }()
	// Accept the disposable working directory's trust dialog. No tools are run.
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	answered, working := false, false
	answerAttempts := 0
	for {
		select {
		case <-timer.C:
			if !answered {
				_, _ = terminal.Write([]byte("\x1b[B\r"))
			} else if !working && answerAttempts < 3 {
				_, _ = terminal.Write([]byte("\r"))
				answerAttempts++
				timer.Reset(time.Second)
			}
		case next := <-o.Updates:
			t.Logf("state=%s pending=%t", next.State, next.Pending != nil)
			if next.State == bridge.InteractionWaitingForInput && !answered {
				answered = true
				// Hooks run before the dialog renders; wait before selecting.
				timer.Reset(time.Second)
			}
			if answered && next.State == bridge.InteractionWorking {
				working = true
			}
			if working && next.State == bridge.InteractionIdle {
				return
			}
		case <-ctx.Done():
			t.Fatal("Claude did not complete input-wait, answer, working, idle cycle")
		}
	}
}

// A normal subscription-authenticated interactive session can answer one
// AskUserQuestion through its exact hook request without menu keystrokes.
func TestClaudeRealTUIRemoteQuestion(t *testing.T) {
	helper := os.Getenv("BRIDGECTL_HOOK_TEST_BINARY")
	if helper == "" {
		t.Skip("set BRIDGECTL_HOOK_TEST_BINARY for authenticated acceptance")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	o, err := NewWithOptions(ctx, helper, Options{RemoteApproval: true})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "claude", "--settings", o.SettingsPath, "--permission-mode", "plan", "--model", "haiku", "Ask exactly one multiple-choice question with AskUserQuestion: Which color? Options BLUE and GREEN. After the user answers, reply with the selected color only. Do not use other tools.")
	cmd.Dir = t.TempDir()
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "CLAUDECODE=") && !strings.HasPrefix(e, "CLAUDE_CODE_CHILD") && !strings.HasPrefix(e, "CLAUDE_CODE_ENTRYPOINT=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = terminal.Close(); _ = cmd.Wait() }()
	go func() { _, _ = io.Copy(io.Discard, terminal) }()
	go func() {
		select {
		case <-time.After(3 * time.Second):
			_, _ = terminal.Write([]byte("\x1b[B\r"))
		case <-ctx.Done():
		}
	}()
	answered := false
	for {
		select {
		case next := <-o.Updates:
			if !answered {
				if pending := o.PendingQuestion("session"); pending != nil {
					if pending.Question == "" || len(pending.Choices) != 2 {
						t.Fatalf("question = %+v", pending)
					}
					if err := o.AnswerQuestion(pending.ID, []string{pending.Choices[0]}); err != nil {
						t.Fatalf("remote answer: %v", err)
					}
					answered = true
				}
			}
			if answered && next.Evidence.Signal == "Stop" {
				if next.Evidence.FinalMessage == "" {
					t.Fatal("no final assistant message")
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("Claude did not finish remotely answered question")
		}
	}
}

// Opt-in acceptance for remote approval through the real Claude terminal: a
// harmless Bash command waits for permission, the observer advertises
// structured approval, and a remote accept runs it (cancel must not) with
// nobody answering the local dialog.
func TestClaudeRealTUIRemoteApproval(t *testing.T) {
	helper := os.Getenv("BRIDGECTL_HOOK_TEST_BINARY")
	if helper == "" {
		t.Skip("set BRIDGECTL_HOOK_TEST_BINARY to a freshly built bridgectl for authenticated acceptance")
	}
	for _, decision := range []string{"accept", "cancel"} {
		t.Run(decision, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			o, err := NewWithOptions(ctx, helper, Options{RemoteApproval: true})
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			cmd := exec.CommandContext(ctx, "claude", "--settings", o.SettingsPath, "--permission-mode", "default", "--model", "haiku",
				"Use the Bash tool to run exactly: touch remote-approval.txt")
			cmd.Dir = dir
			for _, e := range os.Environ() {
				if !strings.HasPrefix(e, "CLAUDECODE=") && !strings.HasPrefix(e, "CLAUDE_CODE_CHILD") && !strings.HasPrefix(e, "CLAUDE_CODE_ENTRYPOINT=") {
					cmd.Env = append(cmd.Env, e)
				}
			}
			terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); _ = terminal.Close(); _ = cmd.Wait() }()
			go func() { _, _ = io.Copy(io.Discard, terminal) }()
			trust := time.AfterFunc(5*time.Second, func() { _, _ = terminal.Write([]byte("\x1b[B\r")) })
			defer trust.Stop()
			target := dir + "/remote-approval.txt"
			decided := false
			deadline := time.After(90 * time.Second)
			for {
				select {
				case next := <-o.Updates:
					t.Logf("state=%s structured=%t summary=%q", next.State, next.Evidence.Capability.StructuredApprovalSupported, summaryOf(next))
					if !decided && next.State == bridge.InteractionWaitingForApproval && next.Evidence.Capability.StructuredApprovalSupported {
						if !strings.Contains(next.Pending.Summary, "touch remote-approval.txt") {
							t.Fatalf("summary %q", next.Pending.Summary)
						}
						if err := o.Decide(next.Pending.ID, decision); err != nil {
							t.Fatal(err)
						}
						decided = true
					}
					if decided && (next.State == bridge.InteractionIdle || (decision == "accept" && next.State == bridge.InteractionWorking)) {
						time.Sleep(2 * time.Second)
						_, statErr := os.Stat(target)
						if created := statErr == nil; created != (decision == "accept") {
							t.Fatalf("decision %s: command ran=%v", decision, created)
						}
						return
					}
				case <-deadline:
					t.Fatalf("no completed remote %s cycle (decided=%v)", decision, decided)
				}
			}
		})
	}
}

// Reproduces #361's read-only Python permission class with the ordinary
// subscription-authenticated interactive Claude Code terminal.
func TestClaudeRealTUIBosunPythonApproval(t *testing.T) {
	helper := os.Getenv("BRIDGECTL_HOOK_TEST_BINARY")
	if helper == "" {
		t.Skip("set BRIDGECTL_HOOK_TEST_BINARY for authenticated acceptance")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	o, err := NewWithOptions(ctx, helper, Options{RemoteApproval: true})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "claude", "--settings", o.SettingsPath, "--permission-mode", "default", "--model", "haiku",
		"Use the Bash tool to run exactly python3 -c 'print(\"BLUE\")' in this repository. Ask for permission if needed. Then report the command output. Do not use other tools.")
	cmd.Dir = t.TempDir()
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "CLAUDECODE=") && !strings.HasPrefix(e, "CLAUDE_CODE_CHILD") && !strings.HasPrefix(e, "CLAUDE_CODE_ENTRYPOINT=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = terminal.Close(); _ = cmd.Wait() }()
	go func() { _, _ = io.Copy(io.Discard, terminal) }()
	go func() {
		select {
		case <-time.After(3 * time.Second):
			_, _ = terminal.Write([]byte("\x1b[B\r"))
		case <-ctx.Done():
		}
	}()
	approved, toolFinished := false, false
	for {
		select {
		case next := <-o.Updates:
			if !approved {
				if pending := o.PendingExact("session"); pending != nil {
					if !strings.Contains(pending.Command, "python3 -c") || !strings.Contains(pending.Command, "BLUE") || pending.WorkingDirectory != cmd.Dir {
						t.Fatalf("unexpected approval request: %+v", pending)
					}
					if err := o.Decide(pending.ID, "accept"); err != nil {
						t.Fatalf("approve once: %v", err)
					}
					approved = true
				}
			}
			if approved && next.Evidence.Signal == "PostToolUse" {
				toolFinished = true
			}
			if approved && next.Evidence.Signal == "Stop" {
				if !toolFinished || !strings.Contains(next.Evidence.FinalMessage, "BLUE") {
					t.Fatalf("Python result not confirmed: tool_finished=%v final=%q", toolFinished, next.Evidence.FinalMessage)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("Bosun Python approval did not complete: approved=%v tool_finished=%v", approved, toolFinished)
		}
	}
}

func summaryOf(i bridge.Interaction) string {
	if i.Pending == nil {
		return ""
	}
	return i.Pending.Summary
}
