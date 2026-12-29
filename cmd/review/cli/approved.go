package cli

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/alansikora/codecanary/internal/review"
	"github.com/spf13/cobra"
)

// approvedCmd answers, offline, whether a local review kept on this machine
// approved a tree: the question a pre-push gate asks.
var approvedCmd = &cobra.Command{
	Use:   "approved [tree-ish]",
	Short: "Exit 0 when a local review kept here approved the tree (offline)",
	Long: `Report whether a local review kept on this machine approved the git tree of
<tree-ish> (default HEAD; a commit, a branch or a tree id). A local review
records an approval when it read every changed file whole, left no blocking
finding open, and the working tree did not change while it ran.

On approval the record is printed as JSON on stdout.

Exit status: 0 approved; 1 not approved; 2 could not tell (not a git
repository, a revision that does not resolve, an unreadable record).

Runs git only: no network, no gh, no config, no model. The record is a file
under the state directory; it shows a review ran on this machine, to anyone
who trusts this machine's user account. It is not a signature.`,
	Args:         cobra.MaximumNArgs(1),
	SilenceUsage: true,
	Annotations:  map[string]string{offlineAnnotation: "true"},
	RunE: func(cmd *cobra.Command, args []string) error {
		rev := "HEAD"
		if len(args) > 0 {
			rev = args[0]
		}
		stateDir, _ := cmd.Flags().GetString("state-dir")
		mergeBase, _ := cmd.Flags().GetString("merge-base")

		store, err := review.NewStateStore(stateDir)
		if err != nil {
			return &ExitError{Code: 2, Err: err}
		}
		rec, err := review.CheckApproval(store, rev, mergeBase)
		if errors.Is(err, review.ErrNotApproved) {
			return &ExitError{Code: 1, Err: err}
		}
		if err != nil {
			return &ExitError{Code: 2, Err: err}
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		enc.SetIndent("", "  ")
		if err := enc.Encode(rec); err != nil {
			return &ExitError{Code: 2, Err: fmt.Errorf("printing the approval: %w", err)}
		}
		return nil
	},
}

func init() {
	approvedCmd.Flags().String("state-dir", "", stateDirUsage)
	approvedCmd.Flags().String("merge-base", "", "Also require the approval to have been made against this merge-base (a revision, resolved with git rev-parse)")
	rootCmd.AddCommand(approvedCmd)
}
