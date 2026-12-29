package cli

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alansikora/codecanary/internal/review"
	"github.com/spf13/pflag"
)

// approvedRepo is a repository with two commits on main and an approval of
// HEAD's tree recorded in stateDir against HEAD~1. A fake gh on PATH records
// any call.
type approvedRepo struct {
	dir, stateDir, ghLog string
	tree, head, base     string
}

func newApprovedRepo(t *testing.T) *approvedRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	r := &approvedRepo{dir: t.TempDir(), stateDir: t.TempDir()}
	t.Setenv("HOME", t.TempDir())
	t.Setenv(review.StateDirEnvVar, "")
	bin := t.TempDir()
	r.ghLog = filepath.Join(bin, "gh.log")
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho \"$@\" >> "+r.ghLog+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(r.dir)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	for i, content := range []string{"one\n", "two\n"} {
		if err := os.WriteFile("f.txt", []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", "-A")
		git("commit", "-q", "-m", "c"+string(rune('0'+i)))
	}
	r.tree, r.head, r.base = git("rev-parse", "HEAD^{tree}"), git("rev-parse", "HEAD"), git("rev-parse", "HEAD~1")
	store, err := review.NewStateStore(r.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveApproval(&review.ApprovalRecord{Tree: r.tree, MergeBase: r.base, BaseBranch: "main", HeadBranch: "feature", Head: r.head, ReviewedAt: "2026-01-01T00:00:00Z", Version: "test", ReviewModel: "m"}); err != nil {
		t.Fatal(err)
	}
	orig := checkLatestVersion
	checkLatestVersion = func(string) (string, bool) {
		t.Error("approved ran the update check")
		return "", false
	}
	t.Cleanup(func() { checkLatestVersion = orig })
	return r
}

// runApproved runs `codecanary approved args...` and returns stdout and the
// exit status main would use.
func runApproved(t *testing.T, args ...string) (string, int) {
	t.Helper()
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&bytes.Buffer{})
	rootCmd.SetArgs(append([]string{"approved"}, args...))
	err := rootCmd.Execute()
	rootCmd.SetOut(nil)
	rootCmd.SetErr(nil)
	approvedCmd.Flags().VisitAll(func(f *pflag.Flag) { _ = f.Value.Set(f.DefValue); f.Changed = false })
	if err == nil {
		return out.String(), 0
	}
	var exit *ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("approved %v: error without an exit status: %v", args, err)
	}
	return out.String(), exit.Code
}

func TestApprovedExitStatus(t *testing.T) {
	r := newApprovedRepo(t)
	defer func() {
		if _, err := os.Stat(r.ghLog); err == nil {
			t.Error("approved ran gh")
		}
	}()
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"default HEAD", []string{"--state-dir", r.stateDir}, 0},
		{"commit", []string{r.head, "--state-dir", r.stateDir}, 0},
		{"branch", []string{"main", "--state-dir", r.stateDir}, 0},
		{"raw tree", []string{r.tree, "--state-dir", r.stateDir}, 0},
		{"merge-base matches", []string{"--state-dir", r.stateDir, "--merge-base", "HEAD~1"}, 0},
		{"merge-base differs", []string{"--state-dir", r.stateDir, "--merge-base", "HEAD"}, 1},
		{"other tree", []string{"HEAD~1", "--state-dir", r.stateDir}, 1},
		{"other state dir", []string{"--state-dir", t.TempDir()}, 1},
		{"unresolvable", []string{"no-such-ref", "--state-dir", r.stateDir}, 2},
		{"unresolvable merge-base", []string{"--state-dir", r.stateDir, "--merge-base", "no-such-ref"}, 2},
	}
	for _, c := range cases {
		out, code := runApproved(t, c.args...)
		if code != c.want {
			t.Errorf("%s: exit %d, want %d", c.name, code, c.want)
		}
		if c.want == 0 && !strings.Contains(out, `"tree": "`+r.tree+`"`) {
			t.Errorf("%s: stdout does not hold the record:\n%s", c.name, out)
		}
		if c.want != 0 && out != "" {
			t.Errorf("%s: stdout = %q, want nothing", c.name, out)
		}
	}
}

func TestApprovedReadsTheStateDirFromTheEnvironment(t *testing.T) {
	r := newApprovedRepo(t)
	t.Setenv(review.StateDirEnvVar, r.stateDir)
	if _, code := runApproved(t); code != 0 {
		t.Errorf("exit %d with %s set, want 0", code, review.StateDirEnvVar)
	}
}

func TestApprovedCannotTellOutsideARepository(t *testing.T) {
	r := newApprovedRepo(t)
	t.Chdir(t.TempDir())
	if _, code := runApproved(t, "--state-dir", r.stateDir); code != 2 {
		t.Errorf("exit %d outside a repository, want 2", code)
	}
}

func TestApprovedCannotTellFromAnUnreadableRecord(t *testing.T) {
	r := newApprovedRepo(t)
	if err := os.WriteFile(filepath.Join(r.stateDir, "approvals", r.tree+".json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, code := runApproved(t, "--state-dir", r.stateDir); code != 2 {
		t.Errorf("exit %d for a corrupt record, want 2", code)
	}
}
