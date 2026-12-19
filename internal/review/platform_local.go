package review

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// LocalPlatform implements ReviewPlatform for local-only reviews (no PR).
type LocalPlatform struct {
	Branch        string
	State         StateStore // where the state file lives; zero value = default layout
	OutputFormat  string     // user-requested output format (may be empty)
	savedFindings []Finding  // original findings from state, indexed parallel to threads
	previousTree  string     // working-tree snapshot of the previous review, "" for older state
	previousBase  string     // merge-base the previous review diffed against
}

func (l *LocalPlatform) LoadPreviousFindings() ([]ReviewThread, string, int) {
	l.savedFindings = nil
	l.previousTree, l.previousBase = "", ""
	state, err := l.State.Load(l.Branch)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not load local state: %v\n", err)
	}
	if state == nil || state.SHA == "" {
		return nil, "", 0
	}

	fmt.Fprintf(os.Stderr, "Found previous local review at %s (%d findings)\n", shortSHA(state.SHA), len(state.Findings))
	l.savedFindings = state.Findings
	l.previousTree, l.previousBase = state.Tree, state.MergeBase
	threads := findingsToKnownIssues(state.Findings)
	return threads, state.SHA, len(state.Findings)
}

// SavedFinding returns the persisted Finding from the loaded state at the
// given thread index. This avoids the lossy FindingFromThread reconstruction
// that drops id, title, description, and suggestion fields.
func (l *LocalPlatform) SavedFinding(index int) (Finding, bool) {
	if index < 0 || index >= len(l.savedFindings) {
		return Finding{}, false
	}
	return l.savedFindings[index], true
}

func (l *LocalPlatform) ExcludedAuthor(_ []ReviewThread) string {
	return "" // no author to exclude in local mode
}

func (l *LocalPlatform) HandleResolutions(_ []ReviewThread, _ []fixedThread) {
	// No-op: resolved findings are removed from state by the caller.
}

func (l *LocalPlatform) Publish(result *ReviewResult, _ *PRData, _ []ReviewThread, _ []fixedThread) error {
	outputFormat := resolveOutputFormat(l.OutputFormat)
	formatted, err := formatResult(result, outputFormat)
	if err != nil {
		return err
	}
	fmt.Print(formatted)
	return nil
}

func (l *LocalPlatform) SaveState(result *ReviewResult, stillOpen []Finding, _ bool) error {
	allFindings := combineFindings(stillOpen, result.Findings)

	if err := l.State.Save(l.Branch, &LocalState{
		SHA:       result.SHA,
		Tree:      result.Tree,
		MergeBase: result.MergeBase,
		Branch:    l.Branch,
		Findings:  allFindings,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not save local state: %v\n", err)
	}
	return nil
}

func (l *LocalPlatform) GetIncrementalDiff(previousSHA string, pr *PRData) (string, error) {
	// The previous round saved the working-tree snapshot it read: the exact
	// increment is the diff between the two snapshots, uncommitted changes
	// included. That holds only while the branch sits on the same
	// merge-base: after a rebase the snapshots also differ by the base's own
	// changes, which the commit-based path below filters out. Older state
	// files and a pruned tree object take that path too.
	if l.previousTree != "" && pr.TreeSHA != "" && l.previousBase == pr.MergeBaseSHA && treeExists(l.previousTree) {
		return gitOutput("diff", l.previousTree, pr.TreeSHA)
	}

	// Local clones have full history; the base branch is the local ref the
	// branch diff was computed against.
	diff, err := IncrementalDiff(previousSHA, pr.BaseBranch)
	if err != nil {
		return "", err
	}

	// Always include uncommitted changes in local mode.
	return appendWorkingTreeDiff(diff, pr.Files)
}

func (l *LocalPlatform) ReportUsage(tracker *UsageTracker) {
	outputFormat := resolveOutputFormat(l.OutputFormat)
	if outputFormat == "terminal" {
		fmt.Fprint(os.Stderr, FormatUsageTable(tracker, colorsEnabled()))
	}
}

// SkipReview never skips: review_on governs GitHub pull request events.
func (l *LocalPlatform) SkipReview(_ *ReviewConfig, _ bool) (ReviewScope, error) {
	return ScopeFull, nil
}

// AtRoundLimit is never reached: rounds count reviews posted to a PR.
func (l *LocalPlatform) AtRoundLimit(_ string, _ Tier) (bool, error) {
	return false, nil
}

func (l *LocalPlatform) ReportFailure(_ error, _ bool) {}

// LoadRules reads the config and the rule sources from the working tree:
// locally, the rules are whatever is checked out.
func (l *LocalPlatform) LoadRules(_ *PRData, configPath string) (*RuleSources, error) {
	cfg, err := LoadReviewConfig(configPath)
	if err != nil {
		return nil, err
	}
	root, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return &RuleSources{Config: cfg, Root: root, FollowImports: true}, nil
}

// SetRunStatus is a no-op: there is no commit status locally.
func (l *LocalPlatform) SetRunStatus(_, _, _ string) {}

// PublishGate prints the blockers that stopped the review and fails: a local
// run that did not review must not exit 0, or a caller gating on it would
// read the missing review as a clean one.
func (l *LocalPlatform) PublishGate(_ string, blockers []string) error {
	Stderrf(ansiYellow, "Not reviewed — blocking:\n")
	for _, b := range blockers {
		fmt.Fprintf(os.Stderr, "  - %s\n", b)
	}
	return errors.New("not reviewed: " + strings.Join(blockers, "; "))
}

// AnswerRejectedReplies is a no-op: local findings have no threads.
func (l *LocalPlatform) AnswerRejectedReplies(_ []ReviewThread, _ []fixedThread) {}
