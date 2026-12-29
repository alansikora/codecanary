package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alansikora/codecanary/internal/review"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestSignoffReadsStateDir proves signoff finds the review under --state-dir,
// with a throwaway HOME that holds no state at all.
func TestSignoffReadsStateDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(review.StateDirEnvVar, "")

	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "work")
	gitIn(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-q", "-m", "init")
	sha := gitIn(t, repo, "rev-parse", "HEAD")
	t.Chdir(repo)

	// A fake gh that accepts the status POST.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho '{}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	stateDir := t.TempDir()
	store, err := review.NewStateStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save("work", &review.LocalState{SHA: sha, Branch: "work"}); err != nil {
		t.Fatal(err)
	}

	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		signoffCmd.SetOut(&out)
		signoffCmd.SetErr(&out)
		_ = signoffCmd.Flags().Set("state-dir", "")
		for i := 0; i+1 < len(args); i += 2 {
			_ = signoffCmd.Flags().Set(args[i][2:], args[i+1])
		}
		err := signoffCmd.RunE(signoffCmd, nil)
		return out.String(), err
	}

	if _, err := run(); err == nil || !strings.Contains(err.Error(), `no local review found for branch "work"`) {
		t.Fatalf("without --state-dir: err = %v, want no local review found", err)
	}
	out, err := run("--state-dir", stateDir)
	if err != nil {
		t.Fatalf("with --state-dir: %v", err)
	}
	if !strings.Contains(out, "acme/widgets@") {
		t.Errorf("output = %q, want a success line for acme/widgets", out)
	}
	_ = signoffCmd.Flags().Set("state-dir", "")
}
