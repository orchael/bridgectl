package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const syntheticEvent = `{"schema_version":2,"timestamp":"2026-12-01T12:00:00Z","source_id":"synthetic-source","session_id":"synthetic-session","provider":"codex","kind":"question","sequence":1,"class":"clarification","text":"Synthetic question?"}` + "\n"

func TestRunWritesRestrictedTurnsAndReport(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "events.jsonl")
	turns := filepath.Join(dir, "turns.jsonl")
	report := filepath.Join(dir, "report.json")
	if err := os.WriteFile(events, []byte(syntheticEvent), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--events", events, "--turns", turns, "--report", report,
		"--since", "2026-12-01T00:00:00Z", "--until", "2026-12-02T00:00:00Z"}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{turns, report} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 600", path, info.Mode().Perm())
		}
		if _, err := os.Stat(path + ".part"); !os.IsNotExist(err) {
			t.Fatalf("partial file remains for %s: %v", path, err)
		}
	}
	contents, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(contents, &parsed); err != nil {
		t.Fatalf("report is not JSON: %v", err)
	}
	if len(parsed) == 0 {
		t.Fatal("empty report")
	}
}

func TestRunRejectsInvalidArgumentsAndInput(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "events.jsonl")
	turns := filepath.Join(dir, "turns.jsonl")
	report := filepath.Join(dir, "report.json")
	base := []string{"--events", events, "--turns", turns, "--report", report,
		"--since", "2026-12-01T00:00:00Z", "--until", "2026-12-02T00:00:00Z"}
	for _, test := range []struct {
		name     string
		args     []string
		contains string
	}{
		{"missing", nil, "required"},
		{"unknown flag", []string{"--unknown"}, "flag provided"},
		{"invalid since", append(append([]string{}, base...), "--since", "bad"), "invalid --since"},
		{"reversed window", append(append([]string{}, base...), "--until", "2026-11-01T00:00:00Z"), "invalid --until"},
		{"missing input", base, "no such file"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := run(test.args); err == nil || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("run error = %v, want %q", err, test.contains)
			}
		})
	}
	if err := os.WriteFile(events, []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(base); err == nil {
		t.Fatal("malformed input must fail")
	}
}

func TestOutputPathErrors(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(events, []byte(syntheticEvent), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing", "output")
	if err := writeTurns(events, missing); err == nil {
		t.Fatal("writeTurns accepted an absent output directory")
	}
	if err := atomicJSON(missing, map[string]int{"count": 1}); err == nil {
		t.Fatal("atomicJSON accepted an absent output directory")
	}
}
