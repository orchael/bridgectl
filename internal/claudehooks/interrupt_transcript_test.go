package claudehooks

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCapturedInterruptTranscript(t *testing.T) {
	hooks, err := os.ReadFile("testdata/interrupt-replay/hook-inputs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(hooks), []byte("\n"))
	for _, tc := range []struct {
		name, title, after string
		start              int
		want               bool
	}{
		{"interrupt", "Silver sunrise garden passages", "2026-12-16T20:56:26.861Z", 0, true},
		{"control", "Normal synthetic completion test", "2026-12-16T04:34:13.110Z", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			project := t.TempDir()
			o, err := NewWithOptions(ctx, "/test/bridgectl", Options{TranscriptProject: project})
			if err != nil {
				t.Fatal(err)
			}
			var submit struct {
				Prompt  string
				Session string `json:"session_id"`
			}
			if err := json.Unmarshal(lines[tc.start+1], &submit); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(project, submit.Session+".jsonl")
			for n := tc.start; n <= tc.start+1; n++ {
				var input map[string]any
				if err := json.Unmarshal(lines[n], &input); err != nil {
					t.Fatal(err)
				}
				input["transcript_path"] = path
				raw, _ := json.Marshal(input)
				if n == tc.start+1 {
					if err := o.ArmPrompt("bridge-prompt", submit.Prompt); err != nil {
						t.Fatal(err)
					}
				}
				if err := ReportTo(ctx, o.ConfigPath, bytes.NewReader(raw), io.Discard); err != nil {
					t.Fatal(err)
				}
			}
			data, err := os.ReadFile("testdata/interrupt-replay/" + tc.name + ".jsonl")
			if err != nil {
				t.Fatal(err)
			}
			write := func(raw string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(string(data))
			after, err := time.Parse(time.RFC3339Nano, tc.after)
			if err != nil {
				t.Fatal(err)
			}
			if got := o.InterruptConfirmed("bridge-prompt", after, tc.title); got != tc.want {
				t.Fatalf("confirmed=%v want %v", got, tc.want)
			}
			if !tc.want {
				return
			}
			if o.InterruptConfirmed("wrong-prompt", after, tc.title) ||
				o.InterruptConfirmed("bridge-prompt", after.Add(time.Second), tc.title) ||
				o.InterruptConfirmed("bridge-prompt", after, tc.title+" draft") {
				t.Fatal("accepted wrong or stale evidence")
			}
			for _, change := range [][2]string{
				{`"interruptedMessageId":"msg_111111111111111111111111"`, `"interruptedMessageId":"wrong"`},
				{`"parentUuid":"10000000-0000-4000-8000-000000000012"`, `"parentUuid":"wrong"`},
				{`"isAbortedMidStream":true`, `"isAbortedMidStream":false`},
				{`"content":[{"type":"text","text":"[Request interrupted by user]"}]`, `"content":"[Request interrupted by user]"`},
				{`"type":"last-prompt"`, `"type":"other"`},
			} {
				mutated := strings.Replace(string(data), change[0], change[1], 1)
				if mutated == string(data) {
					t.Fatalf("fixture missing %s", change[0])
				}
				write(mutated)
				if o.InterruptConfirmed("bridge-prompt", after, tc.title) {
					t.Fatalf("accepted mutated evidence: %s", change[1])
				}
			}
		})
	}
}

func TestSameMessageThinkingBeforeAbort(t *testing.T) {
	raw, err := os.ReadFile("testdata/interrupt-replay/interrupt.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var prompt, session, providerPrompt string
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var record transcriptRecord
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record.Type == "user" && prompt == "" {
			_ = json.Unmarshal(record.Message.Content, &prompt)
			session = record.SessionID
			providerPrompt = record.PromptID
		}
		if record.Type == "assistant" {
			var thinking map[string]any
			_ = json.Unmarshal([]byte(line), &thinking)
			thinking["uuid"] = "10000000-0000-4000-8000-000000000099"
			thinking["timestamp"] = "2026-12-16T20:56:25.000Z"
			delete(thinking, "isAbortedMidStream")
			thinking["message"].(map[string]any)["content"] = []map[string]string{{"type": "thinking", "thinking": "synthetic"}}
			encoded, _ := json.Marshal(thinking)
			lines = append(lines, string(encoded))
			line = strings.Replace(line, record.ParentUUID, thinking["uuid"].(string), 1)
		}
		lines = append(lines, line)
	}
	key := []byte("fixture")
	binding := transcriptBinding{session: session, providerPrompt: providerPrompt, mac: promptMAC(key, prompt)}
	after, _ := time.Parse(time.RFC3339Nano, "2026-12-16T20:56:26.861Z")
	fixture := strings.Join(lines, "\n") + "\n"
	if !transcriptInterrupted(strings.NewReader(fixture), binding, key, after, "Silver sunrise garden passages") {
		t.Fatal("valid same-message thinking/abort chain rejected")
	}
	for _, tc := range []struct{ name, old, replacement string }{
		{"foreign message", `"id":"msg_111111111111111111111111"`, `"id":"msg_different"`},
		{"normal stop", `"stop_reason":null`, `"stop_reason":"end_turn"`},
		{"unrelated text block", `"type":"thinking"`, `"type":"text"`},
		{"stale abort", "2026-12-16T20:56:26.870Z", "2026-12-16T20:56:26.860Z"},
		{"branch", `"parentUuid":"10000000-0000-4000-8000-000000000099"`, `"parentUuid":"wrong"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := strings.Replace(fixture, tc.old, tc.replacement, 1)
			if changed == fixture || transcriptInterrupted(strings.NewReader(changed), binding, key, after, "Silver sunrise garden passages") {
				t.Fatal("invalid chain accepted or fixture missing")
			}
		})
	}
}
