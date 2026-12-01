package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteRepositorySecretsPreservesOtherSettings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env-secrets.yaml")
	if err := os.WriteFile(path, []byte("provider: aws\nextra: keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := writeRepositorySecrets(repositorySecrets{Directory: dir, Names: []string{"team/repo"}, Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"extra: keep", "team/repo", "us-east-1"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing %q in %s", want, data)
		}
	}
}

func TestSetupMCPConfiguresRepository(t *testing.T) {
	dir := t.TempDir()
	request := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "configure_repository", "arguments": map[string]any{"directory": dir, "names": []string{"team/repo"}}}}
	data, _ := json.Marshal(request)
	var out bytes.Buffer
	if err := serveSetupMCP(strings.NewReader(string(data)+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Configured") {
		t.Fatalf("response: %s", out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, ".env-secrets.yaml")); err != nil {
		t.Fatal(err)
	}
}

func TestConfigureGuidedAnswers(t *testing.T) {
	dir := t.TempDir()
	cmd := newConfigureCmd()
	cmd.SetArgs([]string{dir})
	cmd.SetIn(strings.NewReader("team/repo\nus-east-1\nwork\n"))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".env-secrets.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"team/repo", "us-east-1", "work"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing %q", want)
		}
	}
}

func TestWriteRepositorySecretsRequiresDirectory(t *testing.T) {
	if _, err := writeRepositorySecrets(repositorySecrets{Names: []string{"team/repo"}}); err == nil {
		t.Fatal("missing directory should not write into the server working directory")
	}
}

func TestSetupMCPRejectsInvalidProtocol(t *testing.T) {
	var out bytes.Buffer
	if err := serveSetupMCP(strings.NewReader(`{"jsonrpc":"1.0","id":1,"method":"tools/list"}`+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"code":-32600`) {
		t.Fatalf("response: %s", out.String())
	}
}
