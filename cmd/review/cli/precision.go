package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/alansikora/codecanary/internal/review"
	"github.com/spf13/cobra"
)

var precisionCmd = &cobra.Command{
	Use:   "precision",
	Short: "Print each rule's precision from the bot's review threads",
	Long: `Count, per rule, how many of the bot's findings were right, from the
dispositions it left on their review threads on GitHub. Reads GitHub only;
no model is called.

A finding the bot replied "fixed" on is a true positive; one the author
rebutted, or the CI fix refuted, is a false positive; an acknowledged one is
counted on its own, outside precision. A thread with no disposition is
undecided and split by who resolved it (the bot, a person) or left open.

Rules come from .codecanary/review.yml on the repository's default branch;
findings whose id is not a configured rule share one row.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		sinceFlag, _ := cmd.Flags().GetString("since")
		untilFlag, _ := cmd.Flags().GetString("until")
		output, _ := cmd.Flags().GetString("output")
		repo, _ := cmd.Flags().GetString("repo")

		if output != "markdown" && output != "json" {
			return fmt.Errorf("--output: want markdown or json, got %q", output)
		}
		since, err := parsePrecisionDay("since", sinceFlag)
		if err != nil {
			return err
		}
		var until time.Time
		if untilFlag != "" {
			if until, err = parsePrecisionDay("until", untilFlag); err != nil {
				return err
			}
		}

		if repo == "" {
			detected, err := review.DetectRepo()
			if err != nil {
				return fmt.Errorf("could not detect repo (pass --repo owner/name): %w", err)
			}
			repo = detected
		}

		data, err := review.FetchPrecisionData(repo, since)
		if err != nil {
			return err
		}
		if !data.RulesFound {
			fmt.Fprintf(os.Stderr, "warning: %s has no .codecanary/review.yml on its default branch; every finding is counted under %q\n",
				repo, review.PrecisionOtherRule)
		}

		report := review.ComputePrecision(data.Comments, data.Rules, data.States, since, until)
		if output == "json" {
			out, err := report.JSON()
			if err != nil {
				return err
			}
			fmt.Print(out)
			return nil
		}
		fmt.Print(report.Markdown())
		return nil
	},
}

// parsePrecisionDay parses a YYYY-MM-DD flag as the start of that day in UTC.
func parsePrecisionDay(flag, value string) (time.Time, error) {
	t, err := time.Parse(time.DateOnly, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("--%s: want YYYY-MM-DD, got %q", flag, value)
	}
	return t, nil
}

func init() {
	precisionCmd.Flags().String("since", "", "Count findings posted on or after this day, YYYY-MM-DD in UTC (required)")
	precisionCmd.Flags().String("until", "", "Count findings posted before this day, YYYY-MM-DD in UTC")
	precisionCmd.Flags().StringP("output", "o", "markdown", "Output format: markdown or json")
	precisionCmd.Flags().String("repo", "", "Repository as owner/name (default: the current repo)")
	_ = precisionCmd.MarkFlagRequired("since")
	reviewCmd.AddCommand(precisionCmd)
}
