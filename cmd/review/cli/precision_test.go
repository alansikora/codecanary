package cli

import (
	"io"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// precisionTree mirrors `codecanary review precision`: a parent that
// traverses its children and has its own -o and -r.
func precisionTree(got *precisionOptions) *cobra.Command {
	parent := &cobra.Command{Use: "review", TraverseChildren: true, RunE: func(*cobra.Command, []string) error { return nil }}
	parent.Flags().StringP("output", "o", "markdown", "")
	parent.Flags().StringP("repo", "r", "", "")
	parent.AddCommand(newPrecisionCmd(func(o precisionOptions) error { *got = o; return nil }))
	parent.SetOut(io.Discard)
	parent.SetErr(io.Discard)
	return parent
}

func runPrecisionArgs(args ...string) (precisionOptions, error) {
	var got precisionOptions
	tree := precisionTree(&got)
	tree.SetArgs(args)
	err := tree.Execute()
	return got, err
}

func TestPrecisionFlags(t *testing.T) {
	day := func(s string) time.Time { d, _ := time.Parse(time.DateOnly, s); return d }
	tests := []struct {
		name string
		args []string
		want precisionOptions
	}{
		{"defaults", []string{"precision", "--since", "2026-11-01"},
			precisionOptions{since: day("2026-11-01"), output: "markdown"}},
		{"own flags", []string{"precision", "--since", "2026-11-01", "--until", "2026-12-01", "-o", "json", "-r", "o/n"},
			precisionOptions{since: day("2026-11-01"), until: day("2026-12-01"), output: "json", repo: "o/n"}},
		{"flags given to the parent", []string{"-o", "json", "-r", "o/n", "precision", "--since", "2026-11-01"},
			precisionOptions{since: day("2026-11-01"), output: "json", repo: "o/n"}},
		{"same value on both", []string{"-o", "json", "precision", "--since", "2026-11-01", "--output", "json"},
			precisionOptions{since: day("2026-11-01"), output: "json"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := runPrecisionArgs(tt.args...)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("options = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPrecisionFlagErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no since", []string{"precision"}, `required flag(s) "since" not set`},
		{"bad since", []string{"precision", "--since", "2026-11"}, `--since: want YYYY-MM-DD, got "2026-11"`},
		{"bad until", []string{"precision", "--since", "2026-11-01", "--until", "12/01"}, `--until: want YYYY-MM-DD, got "12/01"`},
		{"until not after since", []string{"precision", "--since", "2026-11-01", "--until", "2026-11-01"},
			"--until 2026-11-01 must be after --since 2026-11-01"},
		{"terminal output", []string{"precision", "--since", "2026-11-01", "-o", "terminal"},
			`--output: want markdown or json, got "terminal"`},
		{"terminal output on the parent", []string{"-o", "terminal", "precision", "--since", "2026-11-01"},
			`--output: want markdown or json, got "terminal"`},
		{"conflicting outputs", []string{"-o", "json", "precision", "--since", "2026-11-01", "-o", "markdown"},
			`--output given twice, as "json" and "markdown"`},
		{"conflicting repos", []string{"-r", "a/b", "precision", "--since", "2026-11-01", "-r", "c/d"},
			`--repo given twice, as "a/b" and "c/d"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runPrecisionArgs(tt.args...)
			if err == nil || err.Error() != tt.want {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestSkippedAuthorsWarning(t *testing.T) {
	if got := skippedAuthorsWarning(nil); got != "" {
		t.Errorf("no skipped authors: %q, want empty", got)
	}
	got := skippedAuthorsWarning(map[string]int{"maintainer": 3, "alice": 1})
	want := "warning: not counted: findings posted by alice (1), maintainer (3), not by the review bot\n"
	if got != want {
		t.Errorf("warning = %q, want %q", got, want)
	}
}
