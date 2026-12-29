package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alansikora/codecanary/internal/review"
	"github.com/spf13/pflag"
)

// refuseStateDir holds a local review of branch feature with one open finding.
func refuseStateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	store, err := review.NewStateStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save("feature", &review.LocalState{SHA: "abc", Branch: "feature", Findings: []review.Finding{
		{ID: "wrong-operator", File: "app.go", Line: 3, Severity: "bug", Title: "Add subtracts", FixRef: "local-1"},
	}}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// runRefuse runs `codecanary refuse args...` with stdin and returns the error.
func runRefuse(t *testing.T, stdin string, args ...string) error {
	t.Helper()
	rootCmd.SetArgs(append([]string{"refuse"}, args...))
	rootCmd.SetIn(strings.NewReader(stdin))
	rootCmd.SetErr(&bytes.Buffer{})
	rootCmd.SilenceErrors = true
	orig := checkLatestVersion
	checkLatestVersion = func(string) (string, bool) {
		t.Error("refuse ran the update check")
		return "", false
	}
	err := rootCmd.Execute()
	checkLatestVersion = orig
	rootCmd.SetIn(nil)
	rootCmd.SetErr(nil)
	refuseCmd.Flags().VisitAll(func(f *pflag.Flag) { _ = f.Value.Set(f.DefValue); f.Changed = false })
	return err
}

func refusalOf(t *testing.T, dir string) review.Refusal {
	t.Helper()
	store, _ := review.NewStateStore(dir)
	state, err := store.Load("feature")
	if err != nil {
		t.Fatal(err)
	}
	return state.Refusals["local-1"]
}

func TestRefuseReasonSources(t *testing.T) {
	dir := refuseStateDir(t)
	if err := runRefuse(t, "", "local-1", "--reason", "from the flag", "--state-dir", dir, "--branch", "feature"); err != nil {
		t.Fatal(err)
	}
	if r := refusalOf(t, dir); r.Reason != "from the flag" {
		t.Errorf("--reason: %+v", r)
	}
	file := filepath.Join(t.TempDir(), "reason.txt")
	if err := os.WriteFile(file, []byte("from a file\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runRefuse(t, "", "wrong-operator", "--reason-file", file, "--state-dir", dir, "--branch", "feature"); err != nil {
		t.Fatal(err)
	}
	if r := refusalOf(t, dir); r.Reason != "from a file" {
		t.Errorf("--reason-file: %+v", r)
	}
	if err := runRefuse(t, "from stdin", "local-1", "--reason-file", "-", "--state-dir", dir, "--branch", "feature"); err != nil {
		t.Fatal(err)
	}
	if r := refusalOf(t, dir); r.Reason != "from stdin" {
		t.Errorf("--reason-file -: %+v", r)
	}
}

func TestRefuseFlagErrors(t *testing.T) {
	dir := refuseStateDir(t)
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"local-1", "--state-dir", dir, "--branch", "feature"}, "give the reason with exactly one of --reason or --reason-file"},
		{[]string{"local-1", "--reason", "a", "--reason-file", "-", "--state-dir", dir, "--branch", "feature"}, "give the reason with exactly one of --reason or --reason-file"},
		{[]string{"local-1", "--reason", "", "--state-dir", dir, "--branch", "feature"}, "the reason is empty: say why the finding does not apply"},
		{[]string{"local-1", "--reason-file", filepath.Join(dir, "missing"), "--state-dir", dir, "--branch", "feature"}, "--reason-file: open " + filepath.Join(dir, "missing") + ": no such file or directory"},
		{[]string{"local-7", "--reason", "a", "--state-dir", dir, "--branch", "feature"}, "\"local-7\" names no open finding; the open findings are:\n  local-1  wrong-operator  app.go:3  Add subtracts\n"},
	}
	for _, c := range cases {
		if err := runRefuse(t, "", c.args...); err == nil || err.Error() != c.want {
			t.Errorf("%v: err = %v, want %q", c.args, err, c.want)
		}
	}
	if r := refusalOf(t, dir); r.Reason != "" {
		t.Errorf("a failed refuse stored %+v", r)
	}
}
