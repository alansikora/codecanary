package review

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// LocalPlatform implements ReviewPlatform for local-only reviews (no PR).
type LocalPlatform struct {
	Branch        string
	State         StateStore // where the state file lives; zero value = default layout
	OutputFormat  string     // user-requested output format (may be empty)
	Version       string     // binary version, written into an approval record
	savedFindings []Finding  // original findings from state, indexed parallel to threads
	previousTree  string     // working-tree snapshot of the previous review, "" for older state
	previousBase  string     // merge-base the previous review diffed against
	carried       []UnreadFile
	lastRef       int           // highest fix_ref number handed out on the branch
	pr            *PRData       // the change under review (LoadRules)
	cfg           *ReviewConfig // its config (LoadRules)
	approve       bool          // Publish found the review approves pr.TreeSHA
	moved         *TreeMovedError
	// openCount is how many of savedFindings are open findings; the rest
	// are the waived ones, loaded as threads so they stay known issues.
	openCount int
	refusals  map[string]Refusal // by fix_ref: refusals of open findings, verdicts of this round included
	waived    []Waiver           // waived findings, those this round accepted included
}

func (l *LocalPlatform) LoadPreviousFindings() ([]ReviewThread, string, int) {
	l.savedFindings = nil
	l.previousTree, l.previousBase = "", ""
	l.carried, l.lastRef = nil, 0
	l.openCount, l.refusals, l.waived = 0, map[string]Refusal{}, nil
	state, err := l.State.Load(l.Branch)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not load local state: %v\n", err)
	}
	if state == nil || state.SHA == "" {
		return nil, "", 0
	}

	fmt.Fprintf(os.Stderr, "Found previous local review at %s (%d findings)\n", shortSHA(state.SHA), len(state.Findings))
	l.previousTree, l.previousBase = state.Tree, state.MergeBase
	l.carried = state.Unread
	l.waived = state.Waived

	// Open findings first, then the waived ones: a refusal is the author's
	// reply on its finding's thread (refusalReplies), so triage judges it,
	// and carries a waiver forward, as it does on a pull request.
	l.openCount = len(state.Findings)
	l.savedFindings = slices.Clone(state.Findings)
	for _, w := range state.Waived {
		l.savedFindings = append(l.savedFindings, w.Finding)
	}
	threads := findingsToKnownIssues(l.savedFindings)
	for i, f := range state.Findings {
		if r, ok := state.Refusals[f.FixRef]; ok {
			l.refusals[f.FixRef] = r
			threads[i].Replies = refusalReplies(r)
		}
	}
	for i, w := range state.Waived {
		threads[l.openCount+i].Replies = refusalReplies(w.Refusal)
	}
	l.lastRef = max(state.LastRef, len(state.Findings), highestFixRef(l.savedFindings))
	return threads, state.SHA, l.lastRef
}

// highestFixRef returns the highest number among the findings' local-N
// fix_refs, 0 when there is none.
func highestFixRef(findings []Finding) int {
	highest := 0
	prefix := fixRefPrefix(0) + "-"
	for _, f := range findings {
		if n, err := strconv.Atoi(strings.TrimPrefix(f.FixRef, prefix)); err == nil && strings.HasPrefix(f.FixRef, prefix) {
			highest = max(highest, n)
		}
	}
	return highest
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

// HandleResolutions records the verdict on pending refusals: a refusal
// triage accepted as acknowledged or rebutted waives its finding; one it
// read as a bare dismissal is held.
// Findings resolved by a code change are removed from state by the caller.
func (l *LocalPlatform) HandleResolutions(_ []ReviewThread, fixed []fixedThread) {
	for _, f := range fixed {
		r, ok := l.pendingRefusal(f.Index)
		if !ok || isTrueResolution(f.Reason) {
			continue
		}
		finding := l.savedFindings[f.Index]
		if f.Reason == "dismissed" {
			// A bare "won't fix" gives the reviewer nothing to judge.
			// On a pull request a human owns that call; before a push
			// nobody else reads the change, so the finding stays open.
			r.Verdict, r.Rationale = RefusalHeld, "the refusal dismisses the finding without a reason that shows it does not apply"
			l.refusals[finding.FixRef] = r
			continue
		}
		r.Verdict, r.Kind, r.Rationale = RefusalAccepted, f.Reason, f.Rationale
		delete(l.refusals, finding.FixRef)
		finding.Status = ""
		l.waived = append(l.waived, Waiver{Finding: finding, Refusal: r})
	}
}

// pendingRefusal returns the refusal no review has judged yet on the open
// finding at thread index i.
func (l *LocalPlatform) pendingRefusal(i int) (Refusal, bool) {
	if i < 0 || i >= l.openCount {
		return Refusal{}, false
	}
	r, ok := l.refusals[l.savedFindings[i].FixRef]
	return r, ok && r.Verdict == ""
}

// isWaived reports whether f is a waived finding.
func (l *LocalPlatform) isWaived(f Finding) bool {
	return slices.ContainsFunc(l.waived, func(w Waiver) bool { return w.Finding.FixRef == f.FixRef })
}

// stillOpen drops the waived findings from the engine's still-open list:
// triage keeps a finding whose reply it accepted open, as it does on a pull
// request, and locally an accepted refusal closes it.
func (l *LocalPlatform) stillOpen(findings []Finding) []Finding {
	return slices.DeleteFunc(slices.Clone(findings), l.isWaived)
}

func (l *LocalPlatform) Publish(result *ReviewResult, pr *PRData, _ []ReviewThread, _ []fixedThread) error {
	l.settle(result, pr)
	outputFormat := resolveOutputFormat(l.OutputFormat)
	formatted, err := formatResult(result, outputFormat)
	if err != nil {
		return err
	}
	fmt.Print(formatted)
	return nil
}

// settle completes a local result before it is shown: unique fix_refs on
// the new findings, the base branch, what was not read, and whether the
// review approves the tree it read. Approval needs every file read whole, no
// open blocking finding (the commit-status rule, CommitStatusForFindings),
// and the working tree unchanged since the review took its snapshot.
func (l *LocalPlatform) settle(result *ReviewResult, pr *PRData) {
	result.StillOpen = l.stillOpen(result.StillOpen)
	result.RefusalsAccepted = l.waived
	result.Refusals = l.openRefusals(result.StillOpen)
	prefix := fixRefPrefix(0)
	for i := range result.Findings {
		l.lastRef++
		result.Findings[i].FixRef = fmt.Sprintf("%s-%d", prefix, l.lastRef)
	}
	result.BaseBranch = pr.BaseBranch
	result.Unread = result.Coverage.Unread()
	complete := !result.Coverage.Partial()
	result.Complete = &complete

	status, _ := CommitStatusForFindings(slices.Concat(result.Findings, result.StillOpen))
	l.approve = complete && status == "success" && pr.TreeSHA != ""
	l.moved = nil
	result.treeNote = ""
	if pr.TreeSHA == "" {
		result.treeNote = "no snapshot of the working tree was taken"
	} else {
		now, err := WorkingTreeSnapshot()
		if err != nil || now != pr.TreeSHA {
			l.moved = &TreeMovedError{Reviewed: pr.TreeSHA, Now: now, Err: err}
			l.approve = false
			result.treeNote = "the working tree changed while the review ran"
			if err != nil {
				result.treeNote = "the working tree could not be re-checked after the review"
			}
			Stderrf(ansiYellow, "%s\n", l.moved.Error())
		}
	}
	approved := l.approve
	result.Approved = &approved
}

// openRefusals returns the refusals of the given open findings, nil when
// there are none.
func (l *LocalPlatform) openRefusals(open []Finding) map[string]Refusal {
	var out map[string]Refusal
	for _, f := range open {
		if r, ok := l.refusals[f.FixRef]; ok {
			if out == nil {
				out = make(map[string]Refusal)
			}
			out[f.FixRef] = r
		}
	}
	return out
}

func (l *LocalPlatform) SaveState(result *ReviewResult, stillOpen []Finding, _ bool) error {
	allFindings := combineFindings(l.stillOpen(stillOpen), result.Findings)

	if err := l.State.Save(l.Branch, &LocalState{
		SHA:       result.SHA,
		Tree:      result.Tree,
		MergeBase: result.MergeBase,
		Branch:    l.Branch,
		Findings:  allFindings,
		Unread:    partialUnread(result.Coverage),
		LastRef:   l.lastRef,
		Refusals:  l.openRefusals(allFindings),
		Waived:    l.waived,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not save local state: %v\n", err)
	}

	if l.approve {
		rec := newApprovalRecord(result, l.pr, ExtractIntent(l.pr, l.cfg), l.Version, l.waived)
		if err := l.State.SaveApproval(rec); err != nil {
			return fmt.Errorf("recording the approval of tree %s: %w", rec.Tree, err)
		}
		Stderrf(ansiGreen, "Approved tree %s\n", rec.Tree)
	} else {
		l.revoke()
	}
	if l.moved != nil {
		return l.moved
	}
	return nil
}

// revoke removes any approval of the tree under review: a later run on the
// same tree that does not approve it (findings, a partial read, a failure, a
// gate) must not leave an older approval standing.
func (l *LocalPlatform) revoke() {
	if l.pr == nil || l.pr.TreeSHA == "" {
		return
	}
	if err := l.State.RemoveApproval(l.pr.TreeSHA); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not remove the approval of tree %s: %v\n", l.pr.TreeSHA, err)
	}
}

func (l *LocalPlatform) GetIncrementalDiff(previousSHA string, pr *PRData) (string, error) {
	// The previous round saved the working-tree snapshot it read: the exact
	// increment is the diff between the two snapshots, uncommitted changes
	// included. That holds only while the branch sits on the same
	// merge-base: after a rebase the snapshots also differ by the base's own
	// changes, which the commit-based path below filters out. Older state
	// files and a pruned tree object take that path too.
	var diff string
	var err error
	if l.previousTree != "" && pr.TreeSHA != "" && l.previousBase == pr.MergeBaseSHA && treeExists(l.previousTree) {
		diff, err = gitOutput("diff", l.previousTree, pr.TreeSHA)
	} else {
		// Local clones have full history; the base branch is the local
		// ref the branch diff was computed against. Always include
		// uncommitted changes in local mode.
		diff, err = IncrementalDiff(previousSHA, pr.BaseBranch)
		if err == nil {
			diff, err = appendWorkingTreeDiff(diff, pr.Files)
		}
	}
	if err != nil {
		return "", err
	}
	return requeueUnread(diff, pr, l.carried), nil
}

// requeueUnread adds to an incremental diff the whole change (merge-base to
// working tree) of every file the previous round left unread because its
// pass failed or its diff was trimmed, so this round reads it again in full
// instead of only what changed since. A file that is read whole this time
// leaves the unread list; one that is not stays on it. Files whose contents
// were too large need nothing: every round reports them from the full file
// list.
func requeueUnread(incremental string, pr *PRData, carried []UnreadFile) string {
	inChange := fileSet(pr.Files)
	requeue := make(map[string]bool)
	for _, u := range carried {
		if (u.Reason == UnreadPassFailed || u.Reason == UnreadAnswerTruncated || u.Reason == UnreadDiffTruncated) && inChange[u.Path] {
			requeue[u.Path] = true
		}
	}
	if len(requeue) == 0 {
		return incremental
	}
	// A path can have two blocks (the branch's diff and the working tree's
	// appended to it): its whole change is both, and it goes in once.
	_, full := splitDiffBlocks(pr.Diff)
	whole := make(map[string]string, len(full))
	for _, b := range full {
		whole[diffBlockPath(b)] += b
	}

	var b strings.Builder
	prefix, blocks := splitDiffBlocks(incremental)
	b.WriteString(prefix)
	done := make(map[string]bool)
	add := func(block string) {
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteString("\n")
		}
		b.WriteString(block)
	}
	for _, block := range blocks {
		path := diffBlockPath(block)
		if w, ok := whole[path]; ok && requeue[path] {
			if done[path] {
				continue
			}
			block, done[path] = w, true
		}
		add(block)
	}
	paths := make([]string, 0, len(requeue))
	for p := range requeue {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		if w, ok := whole[p]; ok && !done[p] {
			fmt.Fprintf(os.Stderr, "Reviewing %s again in full: the previous round did not read it whole\n", p)
			add(w)
		}
	}
	return b.String()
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

// ReportFailure prints nothing (the error is already printed), but a failed
// run withdraws any approval of the tree it was reviewing.
func (l *LocalPlatform) ReportFailure(_ error, _ bool) { l.revoke() }

// LoadRules reads the config and the rule sources from the working tree:
// locally, the rules are whatever is checked out.
func (l *LocalPlatform) LoadRules(pr *PRData, configPath string) (*RuleSources, error) {
	l.pr = pr
	cfg, err := LoadReviewConfig(configPath)
	if err != nil {
		return nil, err
	}
	// Locally an accepted reply closes its finding, as resolve_accepted_replies
	// does on GitHub, and a rejected one keeps the reviewer's reason: the
	// reply prompts ask for it in that mode. Only refusals are replies here.
	cfg.ResolveAcceptedReplies = true
	l.cfg = cfg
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
	l.revoke()
	Stderrf(ansiYellow, "Not reviewed — blocking:\n")
	for _, b := range blockers {
		fmt.Fprintf(os.Stderr, "  - %s\n", b)
	}
	return errors.New("not reviewed: " + strings.Join(blockers, "; "))
}

// AnswerRejectedReplies holds each pending refusal triage did not accept:
// the finding stays open and blocking, with the reviewer's reason, and the
// refusal is not judged again until the author refuses anew.
func (l *LocalPlatform) AnswerRejectedReplies(_ []ReviewThread, rejected []fixedThread) {
	for _, f := range rejected {
		r, ok := l.pendingRefusal(f.Index)
		if !ok {
			continue
		}
		r.Verdict, r.Rationale = RefusalHeld, f.Rationale
		l.refusals[l.savedFindings[f.Index].FixRef] = r
	}
}
