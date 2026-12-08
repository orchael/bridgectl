package bridge

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// symlinkedDir creates a real directory and a symlink to it, returning both.
// The real path is symlink-resolved so expectations are stable on macOS too.
func symlinkedDir(t *testing.T) (real, link string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture")
	}
	base := evalSymlinks(t, t.TempDir())
	real = filepath.Join(base, "real")
	link = filepath.Join(base, "link")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	return real, link
}

func TestCanonicalSessionDirectory(t *testing.T) {
	real, link := symlinkedDir(t)
	tests := []struct {
		name, in, want string
	}{
		{"existing path through symlink", link, real},
		{"missing child under symlinked root", filepath.Join(link, "new", "repo"), filepath.Join(real, "new", "repo")},
		{"already canonical", real, real},
		{"cleans dot segments", filepath.Join(link, "a", "..", "b"), filepath.Join(real, "b")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := canonicalSessionDirectory(tt.in); got != tt.want {
				t.Fatalf("canonicalSessionDirectory(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// A repository reached through a symlink must not be able to supply its own
// credential-bearing env-secrets wrapper.
func TestResolveSecretWrapperRejectsRepositoryExecutableViaSymlinkedWorkDir(t *testing.T) {
	repo, link := symlinkedDir(t)
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "env-secrets"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSecretWrapper([]string{"env-secrets"}, []string{"PATH=" + repo}, link); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("repository wrapper reached via symlinked work dir: err = %v", err)
	}
	if got := SecretProcessEnv(nil, []string{"PATH=" + repo}, link); len(got) != 1 || got[0] != "PATH=" {
		t.Fatalf("repository dir kept on wrapper PATH: %v", got)
	}
}

func TestValidateRepoPathAllowsMissingChildUnderSymlinkedRoot(t *testing.T) {
	_, link := symlinkedDir(t)
	policy := Policy{AllowedPaths: []string{link}}
	if err := policy.ValidateRepoPath(filepath.Join(link, "not-yet-cloned")); err != nil {
		t.Fatalf("ValidateRepoPath(missing child): %v", err)
	}
}
