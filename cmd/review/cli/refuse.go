package cli

import (
	"fmt"
	"os"

	"github.com/alansikora/codecanary/internal/review"
	"github.com/spf13/cobra"
)

// refuseCmd records the author's refusal of a local finding. There is no
// review thread to answer locally: the next local review judges the reason
// as it judges a reply on a pull request.
var refuseCmd = &cobra.Command{
	Use:   "refuse <finding> (--reason <text> | --reason-file <path>)",
	Short: "Refuse a finding of the last local review, with a reason the next review judges",
	Long: `Record that a finding of the last local review on this branch does not
apply, and why. <finding> is the finding's fix_ref (e.g. local-3), or its id
when exactly one open finding has it.

The next 'codecanary review' judges the reason the way it judges a reply on a
pull request review thread: accepted, the finding is closed and listed as a
refusal accepted (not blocking); held, it stays open and blocking with the
reviewer's reason, and you may fix the code or refuse again with a better
reason. A new refusal replaces the previous one.

Writes the local state only: no model, no network, no gh.`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	Annotations:  map[string]string{offlineAnnotation: "true"},
	RunE: func(cmd *cobra.Command, args []string) error {
		reason, _ := cmd.Flags().GetString("reason")
		reasonFile, _ := cmd.Flags().GetString("reason-file")
		stateDir, _ := cmd.Flags().GetString("state-dir")
		branch, _ := cmd.Flags().GetString("branch")

		switch fromText, fromFile := cmd.Flags().Changed("reason"), cmd.Flags().Changed("reason-file"); {
		case fromText == fromFile:
			return fmt.Errorf("give the reason with exactly one of --reason or --reason-file")
		case fromFile:
			text, err := readFlagFile("--reason-file", reasonFile, cmd.InOrStdin())
			if err != nil {
				return err
			}
			reason = text
		}

		if branch == "" {
			b, err := review.CurrentBranch()
			if err != nil {
				return fmt.Errorf("detecting current branch: %w", err)
			}
			branch = b
		}
		store, err := review.NewStateStore(stateDir)
		if err != nil {
			return err
		}
		f, err := review.RefuseFinding(store, branch, args[0], reason)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Refused %s (%s, %s:%d). The next 'codecanary review' judges the reason.\n", f.FixRef, f.ID, f.File, f.Line)
		return nil
	},
}

func init() {
	refuseCmd.Flags().String("reason", "", "Why the finding does not apply")
	refuseCmd.Flags().String("reason-file", "", "File holding the reason (- reads stdin)")
	refuseCmd.Flags().String("state-dir", "", stateDirUsage)
	refuseCmd.Flags().String("branch", "", "Branch whose local review holds the finding (default: the current branch)")
	rootCmd.AddCommand(refuseCmd)
}
