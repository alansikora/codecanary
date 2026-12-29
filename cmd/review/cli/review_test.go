package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"
)

func TestReviewPostRejectsLocalOnlyFlags(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"review", "--post", "1", "--tier", "tier:high"}, "--tier is for local reviews; with --post the tier comes from the PR's labels"},
		{[]string{"review", "--post", "1", "--intent-file", "intent.md"}, "--intent-file is for local reviews; with --post the intent is the PR body's Intent section"},
	}
	for _, c := range cases {
		rootCmd.SetArgs(c.args)
		rootCmd.SilenceErrors, rootCmd.SilenceUsage = true, true
		err := rootCmd.Execute()
		if err == nil || err.Error() != c.want {
			t.Errorf("%v: err = %v, want %q", c.args, err, c.want)
		}
		// Flags persist across Execute calls on the shared command.
		reviewCmd.Flags().VisitAll(func(f *pflag.Flag) { _ = f.Value.Set(f.DefValue); f.Changed = false })
	}
}

func TestReadFlagFile(t *testing.T) {
	got, err := readFlagFile("--intent-file", "-", strings.NewReader("## Intent\nFrom stdin.\n"))
	if err != nil || got != "## Intent\nFrom stdin.\n" {
		t.Errorf("stdin: %q, %v", got, err)
	}
	path := filepath.Join(t.TempDir(), "intent.md")
	if err := os.WriteFile(path, []byte("From a file."), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readFlagFile("--intent-file", path, nil); err != nil || got != "From a file." {
		t.Errorf("file: %q, %v", got, err)
	}
	if _, err := readFlagFile("--intent-file", filepath.Join(t.TempDir(), "missing.md"), nil); err == nil || !strings.HasPrefix(err.Error(), "--intent-file: ") {
		t.Errorf("missing file error = %v", err)
	}
}
