package cli

import (
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/alansikora/codecanary/internal/review"
	"github.com/alansikora/codecanary/internal/setup"
	"github.com/spf13/cobra"
)

var reviewCmd = &cobra.Command{
	Use:              "review [pr-number]",
	Short:            "Review a pull request",
	Long:             "Review a pull request. Without --post, always runs locally against the branch diff and persists state under ~/.codecanary/repos/<owner>/<repo>/state/ (or in --state-dir / $CODECANARY_STATE_DIR, as <dir>/<branch>.json). By default the working tree is reviewed as it is: committed, staged, unstaged and untracked (non-ignored) changes are all included, even with no commit ahead of the base; --require-clean refuses instead when any of them exists. A local change too large for one prompt is reviewed in several passes; a local review that still could not read every file in full exits non-zero unless --allow-partial is given. With --post, fetches the PR from GitHub and posts findings as review comments — use a PR number or omit it to auto-detect from the current branch.",
	Args:             cobra.ArbitraryArgs,
	TraverseChildren: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		repo, _ := cmd.Flags().GetString("repo")
		output, _ := cmd.Flags().GetString("output")
		post, _ := cmd.Flags().GetBool("post")
		configPath, _ := cmd.Flags().GetString("config")
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		replyOnly, _ := cmd.Flags().GetBool("reply-only")
		claudePath, _ := cmd.Flags().GetString("claude-path")
		baseBranch, _ := cmd.Flags().GetString("base")
		failOn, _ := cmd.Flags().GetString("fail-on")
		requireClean, _ := cmd.Flags().GetBool("require-clean")
		stateDir, _ := cmd.Flags().GetString("state-dir")
		allowPartial, _ := cmd.Flags().GetBool("allow-partial")

		tier, _ := cmd.Flags().GetString("tier")
		intentFile, _ := cmd.Flags().GetString("intent-file")

		if failOn != "" {
			if err := review.ValidateSeverity(failOn); err != nil {
				return fmt.Errorf("--fail-on: %w", err)
			}
		}

		if post && requireClean {
			return fmt.Errorf("--require-clean applies to local reviews only; it cannot be combined with --post")
		}

		// GitHub mode — only when posting. Requires a PR (explicit or auto-detected).
		if post {
			if intentFile != "" {
				return fmt.Errorf("--intent-file is for local reviews; with --post the intent is the PR body's Intent section")
			}
			if tier != "" {
				return fmt.Errorf("--tier is for local reviews; with --post the tier comes from the PR's labels")
			}
			var prNumber int
			if len(args) > 0 {
				n, err := strconv.Atoi(args[0])
				if err != nil {
					return fmt.Errorf("invalid PR number %q: %w", args[0], err)
				}
				prNumber = n
			} else {
				n, err := review.DetectPRNumber(repo)
				if err != nil {
					return fmt.Errorf("--post requires a PR; could not auto-detect one for the current branch: %w", err)
				}
				review.Stderrf(review.ColorCyan, "Auto-detected PR #%d from current branch\n", n)
				prNumber = n
			}
			if baseBranch != "" {
				review.Stderrf(review.ColorYellow, "Warning: --base ignored in --post mode\n")
			}
			if stateDir != "" {
				review.Stderrf(review.ColorYellow, "Warning: --state-dir ignored in --post mode\n")
			}
			if allowPartial {
				review.Stderrf(review.ColorYellow, "Warning: --allow-partial ignored in --post mode\n")
			}
			return review.Run(review.RunOptions{
				Repo:           repo,
				PRNumber:       prNumber,
				ConfigPath:     configPath,
				Output:         output,
				Post:           true,
				DryRun:         dryRun,
				ReplyOnly:      replyOnly,
				ClaudePath:     claudePath,
				FailOnSeverity: failOn,
				Version:        Version,
				Platform: &review.GithubPlatform{
					Repo:      repo,
					PRNumber:  prNumber,
					DryRun:    dryRun,
					ReplyOnly: replyOnly,
					Updates: review.UpdateCheck{
						BinaryVersion:   Version,
						TemplateVersion: setup.TemplateVersion(),
					},
				},
			})
		}

		// Local mode — default. A PR number argument is ignored: local is local.
		// A local run's failure is a review outcome (findings, a partial
		// read, a moved tree), not a usage error: keep the flag list out
		// of a gate's log.
		cmd.SilenceUsage = true
		if replyOnly {
			review.Stderrf(review.ColorYellow, "Warning: --reply-only ignored in local mode\n")
			replyOnly = false
		}

		if requireClean {
			if err := review.RequireCleanWorkingTree(); err != nil {
				return err
			}
		}

		store, err := review.NewStateStore(stateDir)
		if err != nil {
			return err
		}

		pr, err := review.FetchLocalDiff(baseBranch)
		if err != nil {
			return fmt.Errorf("local diff failed: %w", err)
		}
		if intentFile != "" {
			text, err := readFlagFile("--intent-file", intentFile, cmd.InOrStdin())
			if err != nil {
				return err
			}
			pr.LocalIntent = &text
		}
		review.Stderrf(review.ColorCyan, "Reviewing local changes on %s\n", pr.HeadBranch)

		// Best effort, from the origin URL: a local review never runs gh and
		// works without a GitHub remote (the repo only keys telemetry).
		localRepo, _ := review.RepoSlug()

		return review.Run(review.RunOptions{
			PR:             pr,
			Repo:           localRepo,
			Tier:           tier,
			ConfigPath:     configPath,
			Output:         output,
			DryRun:         dryRun,
			ReplyOnly:      replyOnly,
			ClaudePath:     claudePath,
			FailOnSeverity: failOn,
			Version:        Version,
			MultiPass:      true,
			AllowPartial:   allowPartial,
			Platform: &review.LocalPlatform{
				Branch:       pr.HeadBranch,
				State:        store,
				OutputFormat: output,
				Version:      Version,
			},
		})
	},
}

// readFlagFile returns the text of the file a flag names, or of stdin when
// path is "-". Errors name the flag.
func readFlagFile(flag, path string, stdin io.Reader) (string, error) {
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", flag, err)
	}
	return string(data), nil
}

func init() {
	reviewCmd.Flags().StringP("repo", "r", "", "GitHub repo (owner/name) — only used with --post")
	reviewCmd.Flags().StringP("output", "o", "markdown", "Output format: markdown, terminal, or json; auto-upgrades to terminal when stdout is a TTY")
	reviewCmd.Flags().Bool("post", false, "Fetch the PR from GitHub and post findings as review comments (requires a PR; auto-detected if no number given)")
	reviewCmd.Flags().StringP("config", "c", "", "Path to review config (auto-detected if empty)")
	reviewCmd.Flags().Bool("reply-only", false, "Evaluate thread replies only, skip new findings (--post only)")
	reviewCmd.Flags().String("claude-path", "", "Path to the Claude CLI binary (overrides config claude_path)")
	reviewCmd.Flags().StringP("base", "b", "", "Base branch for local review (auto-detected if empty)")
	reviewCmd.Flags().String("state-dir", "", stateDirUsage)
	reviewCmd.Flags().Bool("allow-partial", false, "Local review: exit 0 even when some files could not be read in full (a diff over max_diff_size on its own, contents over max_file_size, a failed review pass)")
	reviewCmd.Flags().String("fail-on", "", "Exit non-zero when findings at or above this severity exist (critical, bug, warning, suggestion, nitpick)")
	reviewCmd.Flags().Bool("require-clean", false, "Local review only: refuse to run when the working tree has uncommitted or untracked (non-ignored) changes; by default they are included")
	reviewCmd.Flags().String("tier", "", "Tier to review under (local review; a configured tier name, default: default_tier). With --post the tier comes from the PR's labels")
	reviewCmd.Flags().String("intent-file", "", "File holding the intent the diff is reviewed against, in place of the PR body (local review with intent.enabled; - reads stdin). Parsed like a PR body; a file with no intent heading is wholly the intent")
	reviewCmd.PersistentFlags().Bool("dry-run", false, "Show prompt without running Claude")
	rootCmd.AddCommand(reviewCmd)
}

// stateDirUsage is the shared help text of --state-dir on every command that
// reads the local review state.
const stateDirUsage = "Directory holding the local review state as <branch>.json (overrides $CODECANARY_STATE_DIR and the default under ~/.codecanary; local reviews only)"
