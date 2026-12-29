package cli

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/alansikora/codecanary/internal/review"
	"github.com/spf13/cobra"
)

// precisionOptions are the parsed flags of `codecanary review precision`.
type precisionOptions struct {
	since, until time.Time // until is zero when not given
	output       string    // markdown | json
	repo         string    // "" means the current repo
}

// newPrecisionCmd builds the command; run receives the parsed flags.
func newPrecisionCmd(run func(precisionOptions) error) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "precision",
		Short: "Print each rule's precision from the bot's review threads",
		Long: `Count, per rule, how many of the bot's findings were right, from the
dispositions it left on their review threads on GitHub. Reads GitHub only;
no model is called.

A finding the bot replied "fixed" on is a true positive; one the author
rebutted, or the CI fix refuted, is a false positive, unless the review
rejected that reply afterwards; an acknowledged one is counted on its own,
outside precision. A thread with no disposition is undecided and split by
who resolved it (the bot, a person) or left open.

--since and --until select findings by when they were posted. Dispositions
and thread states are read as they are now, not as they were at --until.

Only findings posted by the review bot (codecanary-bot) are counted; findings
posted under another login (review --post with a personal token) are
reported on stderr and skipped.

Rules come from .codecanary/review.yml on the repository's default branch,
with .codecanary/review.local.yml appended when it is committed there. A
rules: key in config.yml is not read, as in a review.
Findings whose id is not a configured rule share one row.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := parsePrecisionFlags(cmd)
			if err != nil {
				return err
			}
			return run(opts)
		},
	}
	cmd.Flags().String("since", "", "Count findings posted on or after this day, YYYY-MM-DD in UTC (required)")
	cmd.Flags().String("until", "", "Count findings posted before this day, YYYY-MM-DD in UTC")
	cmd.Flags().StringP("output", "o", "markdown", "Output format: markdown or json")
	cmd.Flags().StringP("repo", "r", "", "GitHub repo (owner/name); defaults to the current repo")
	_ = cmd.MarkFlagRequired("since")
	return cmd
}

func parsePrecisionFlags(cmd *cobra.Command) (precisionOptions, error) {
	var opts precisionOptions
	sinceFlag, _ := cmd.Flags().GetString("since")
	untilFlag, _ := cmd.Flags().GetString("until")

	var err error
	if opts.output, err = sharedReviewFlag(cmd, "output"); err != nil {
		return opts, err
	}
	if opts.output != "markdown" && opts.output != "json" {
		return opts, fmt.Errorf("--output: want markdown or json, got %q", opts.output)
	}
	if opts.repo, err = sharedReviewFlag(cmd, "repo"); err != nil {
		return opts, err
	}
	if opts.since, err = parsePrecisionDay("since", sinceFlag); err != nil {
		return opts, err
	}
	if untilFlag != "" {
		if opts.until, err = parsePrecisionDay("until", untilFlag); err != nil {
			return opts, err
		}
		if !opts.until.After(opts.since) {
			return opts, fmt.Errorf("--until %s must be after --since %s", untilFlag, sinceFlag)
		}
	}
	return opts, nil
}

// sharedReviewFlag reads a flag this command shares with `codecanary
// review`. The parent traverses its children's flags, so in `review -o json
// precision` the -o lands on the parent; take it from there unless this
// command was given its own, and reject two different values.
func sharedReviewFlag(cmd *cobra.Command, name string) (string, error) {
	own := cmd.Flags().Lookup(name)
	if cmd.HasParent() {
		if parent := cmd.Parent().Flags().Lookup(name); parent != nil && parent.Changed {
			if !own.Changed {
				return parent.Value.String(), nil
			}
			if own.Value.String() != parent.Value.String() {
				return "", fmt.Errorf("--%s given twice, as %q and %q", name, parent.Value.String(), own.Value.String())
			}
		}
	}
	return own.Value.String(), nil
}

// parsePrecisionDay parses a YYYY-MM-DD flag as the start of that day in UTC.
func parsePrecisionDay(flag, value string) (time.Time, error) {
	t, err := time.Parse(time.DateOnly, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("--%s: want YYYY-MM-DD, got %q", flag, value)
	}
	return t, nil
}

func runPrecision(opts precisionOptions) error {
	repo := opts.repo
	if repo == "" {
		detected, err := review.DetectRepo()
		if err != nil {
			return fmt.Errorf("could not detect repo (pass --repo owner/name): %w", err)
		}
		repo = detected
	}

	data, err := review.FetchPrecisionData(repo, opts.since)
	if err != nil {
		return err
	}
	if !data.RulesFound {
		fmt.Fprintf(os.Stderr, "warning: %s has no .codecanary/review.yml on its default branch; every finding is counted under %q\n",
			repo, review.PrecisionOtherRule)
	}

	report := review.ComputePrecision(data.Comments, data.Rules, data.States, opts.since, opts.until)
	if msg := skippedAuthorsWarning(report.SkippedAuthors); msg != "" {
		fmt.Fprint(os.Stderr, msg)
	}
	if opts.output == "json" {
		out, err := report.JSON()
		if err != nil {
			return err
		}
		fmt.Print(out)
		return nil
	}
	fmt.Print(report.Markdown())
	return nil
}

// skippedAuthorsWarning names the logins whose finding comments were not
// counted; "" when there are none.
func skippedAuthorsWarning(skipped map[string]int) string {
	if len(skipped) == 0 {
		return ""
	}
	logins := make([]string, 0, len(skipped))
	for login := range skipped {
		logins = append(logins, login)
	}
	sort.Strings(logins)
	parts := make([]string, len(logins))
	for i, login := range logins {
		parts[i] = fmt.Sprintf("%s (%d)", login, skipped[login])
	}
	return fmt.Sprintf("warning: not counted: findings posted by %s, not by the review bot\n", strings.Join(parts, ", "))
}

func init() {
	reviewCmd.AddCommand(newPrecisionCmd(runPrecision))
}
