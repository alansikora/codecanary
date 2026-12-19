package cli

import (
	"github.com/spf13/pflag"
	"testing"
)

func TestReviewPostRejectsLocalOnlyFlags(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"review", "--post", "1", "--tier", "tier:high"}, "--tier is for local reviews; with --post the tier comes from the PR's labels"},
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
