package review

// ReviewPlatform abstracts environment-specific operations in the review pipeline.
// GithubPlatform talks to the GitHub API; LocalPlatform reads/writes local state.
type ReviewPlatform interface {
	// LoadPreviousFindings returns unresolved review threads from the previous
	// review, the SHA that review was based on, and the start index for fix_ref
	// numbering. Returns (nil, "", 0) for first reviews.
	LoadPreviousFindings() (threads []ReviewThread, previousSHA string, startIndex int)

	// ExcludedAuthor returns the author login to exclude when checking for
	// new human replies during triage. On GitHub this is the review bot;
	// locally it returns "" (no author to exclude).
	ExcludedAuthor(threads []ReviewThread) string

	// HandleResolutions processes triage results. On GitHub this resolves
	// threads and posts acknowledgment replies. Locally it waives a finding
	// whose refusal triage accepted (the caller removes findings resolved
	// by code from state).
	HandleResolutions(threads []ReviewThread, fixed []fixedThread)

	// Publish outputs the review results. On GitHub this posts review
	// comments. Locally this prints to stdout.
	Publish(result *ReviewResult, pr *PRData, threads []ReviewThread, fixed []fixedThread) error

	// SaveState persists findings for future incremental reviews.
	SaveState(result *ReviewResult, stillOpen []Finding, isIncremental bool) error

	// GetIncrementalDiff returns what changed on the PR since previousSHA
	// was reviewed (see IncrementalDiff; rebase-aware, so a rebase without
	// author changes yields ""). pr supplies the base branch and file set.
	// In CI this is committed changes only. Locally it also includes
	// uncommitted working-tree changes scoped to the PR files.
	GetIncrementalDiff(previousSHA string, pr *PRData) (string, error)

	// ReportUsage handles usage data (best-effort). On GitHub this writes
	// to GITHUB_ENV. Locally this prints a usage table to stderr.
	ReportUsage(tracker *UsageTracker)

	// SkipReview decides how much of a review this run does under the
	// config, and settles what a skipped run still owes. On GitHub a push to
	// a ready PR under review_on: ready is skipped; the new HEAD still gets a
	// commit status, derived from the open threads, so a required check
	// doesn't block the PR. An edit of the PR body on a head already
	// reviewed is ScopeBody. Locally it is always ScopeFull.
	SkipReview(cfg *ReviewConfig, replyOnly bool) (ReviewScope, error)

	// AtRoundLimit reports whether the tier's max_rounds is used up for the
	// head sha: that many other heads already carry a review. When it is,
	// the run only re-checks the open threads on the triage model (no
	// review call, no new findings) and Publish gets a result with
	// RoundLimit set: on GitHub the head gets the status the re-checked
	// threads warrant, marked "review limit reached", and no review; the PR
	// gets a one-time notice. A head that is itself reviewed stays in its
	// round. Locally there are no rounds and it is never reached.
	AtRoundLimit(sha string, tier Tier) (bool, error)

	// ReportFailure tells the PR that a run failed (best-effort), so a
	// failed run never looks like a clean review or leaves a required check
	// waiting with no explanation. On GitHub it posts a PR notice; the
	// "error" commit status is set by Run through SetRunStatus. Locally it
	// does nothing: the error is already printed.
	ReportFailure(runErr error, replyOnly bool)

	// LoadRules loads the config and locates the other rule sources (project
	// docs, Claude rules, context_files). On GitHub they come from the PR's
	// base commit, so a PR cannot change the rules it is reviewed by; locally
	// from the working tree.
	LoadRules(pr *PRData, configPath string) (*RuleSources, error)

	// SetRunStatus reports the run's state for the commit it reviews:
	// "pending" while it runs, "error" when it could not finish, "success"
	// for a review the config skips. On GitHub this is the review's commit
	// status; locally a no-op. Best-effort: failures are logged.
	SetRunStatus(sha, state, desc string)

	// PublishGate reports a review that did not run because the PR is not
	// ready for one (e.g. no intent section): the blockers fail the status.
	// The head is not marked reviewed, so the next run reviews it in full.
	PublishGate(sha string, blockers []string) error

	// AnswerRejectedReplies answers, once, each author reply triage did not
	// accept (resolve_accepted_replies). On GitHub a reply on the thread;
	// locally the refusal is held with the rationale. rejected carries the
	// evaluator's rationale.
	AnswerRejectedReplies(threads []ReviewThread, rejected []fixedThread)
}

// combineFindings strips the Status field from stillOpen findings (so persisted
// state doesn't carry triage labels) and merges them with new findings.
func combineFindings(stillOpen, newFindings []Finding) []Finding {
	var surviving []Finding
	for _, f := range stillOpen {
		sf := f
		sf.Status = ""
		surviving = append(surviving, sf)
	}
	return mergeFindings(surviving, newFindings)
}

// ReviewScope is how much of a review a run does (ReviewPlatform.SkipReview).
type ReviewScope int

const (
	// ScopeFull runs as asked: a review, or a reply-only re-check.
	ScopeFull ReviewScope = iota
	// ScopeSkip does nothing more.
	ScopeSkip
	// ScopeBody re-checks only the open threads that depend on the PR
	// description (body findings, intent-* findings), on the triage model.
	ScopeBody
)
