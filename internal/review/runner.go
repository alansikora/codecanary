package review

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/alansikora/codecanary/internal/credentials"
	"github.com/alansikora/codecanary/internal/telemetry"
)

// RunOptions configures a review run.
type RunOptions struct {
	Repo           string
	PRNumber       int
	ConfigPath     string
	Output         string // "markdown" or "json"
	Post           bool
	DryRun         bool
	ReplyOnly      bool           // evaluate thread replies only, skip new findings
	BodyOnly       bool           // with ReplyOnly: re-check only threads that depend on the PR description (an edit to it)
	ClaudePath     string         // override claude CLI binary path (overrides config claude_path)
	FailOnSeverity string         // non-zero exit when findings at or above this severity exist
	Version        string         // binary version (for telemetry)
	Tier           string         // tier named by the caller (local review); empty resolves it from the PR's labels
	PR             *PRData        // pre-fetched PRData (used in local mode)
	Platform       ReviewPlatform // environment adapter (GitHub or local)
	// MultiPass reads the whole change: when it does not fit one prompt
	// (max_diff_size, max_total_size) it is reviewed in several passes
	// instead of trimmed, and a review that still could not read every file
	// whole ends with a PartialReviewError. Set by the local review.
	MultiPass bool
	// AllowPartial accepts a partial MultiPass review: the note is still
	// printed, but no PartialReviewError is returned.
	AllowPartial bool
}

// FailOnSeverityError is returned when --fail-on is set and findings at or
// above the given severity threshold are found. It is a distinct type so
// callers can detect it via errors.As.
type FailOnSeverityError struct {
	Severity string
	Count    int
}

func (e *FailOnSeverityError) Error() string {
	return fmt.Sprintf("found %d finding(s) at or above severity %q (--fail-on %s)", e.Count, e.Severity, e.Severity)
}

// countAtOrAboveSeverity counts the findings that meet or exceed a severity
// threshold. It spans both new findings and the ones still open from previous
// reviews: a run that raises nothing new but leaves unresolved findings above
// the threshold is exactly the state --fail-on exists to catch.
func countAtOrAboveSeverity(result *ReviewResult, severity string) int {
	threshold := severityOrder(severity)
	var count int
	for _, f := range slices.Concat(result.Findings, result.StillOpen) {
		if severityOrder(f.Severity) <= threshold {
			count++
		}
	}
	return count
}

// allowedEnvPrefixes lists environment variable prefixes passed to the LLM subprocess.
var allowedEnvPrefixes = []string{
	"CODECANARY_",
	"CLAUDE_",
	"GITHUB_",
}

// allowedEnvKeys lists exact environment variable names passed to the Claude subprocess.
var allowedEnvKeys = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "SHELL": true,
	"LANG": true, "TERM": true, "CI": true, "TMPDIR": true,
}

// resolveEnv builds a filtered environment for the Claude subprocess,
// passing only variables needed for normal operation and CI.
// For known provider env vars not already present, it checks the OS keychain
// (set by `codecanary setup local`). Env vars always take priority.
func resolveEnv() []string {
	var filtered []string
	present := make(map[string]bool)
	for _, e := range os.Environ() {
		key, _, _ := strings.Cut(e, "=")
		if allowedEnvKeys[key] {
			filtered = append(filtered, e)
			present[key] = true
			continue
		}
		for _, prefix := range allowedEnvPrefixes {
			if strings.HasPrefix(key, prefix) {
				filtered = append(filtered, e)
				present[key] = true
				break
			}
		}
	}
	// Inject keychain credential if not already in env.
	if !present[credentials.EnvVar] {
		if val, _, err := credentials.Retrieve(); err == nil && val != "" {
			filtered = append(filtered, credentials.EnvVar+"="+val)
		}
	}
	return filtered
}

// providerResult holds the text output and usage metadata from an LLM call.
type providerResult struct {
	Text        string
	Usage       CallUsage
	ModelUsages []CallUsage // per-model breakdown from modelUsage map
	DurationMS  int
	Truncated   bool // true when the response hit the output token limit
}

// fixedThread holds the index and resolution reason for a fixed thread.
type fixedThread struct {
	Index     int
	Reason    string // "code_change", "dismissed", "acknowledged", "rebutted", or "" for unknown
	Rationale string // one-sentence narrative from the evaluator; empty for Go-driven resolutions like "file_removed"
}

// ── Shared review pipeline ──

// reviewContext holds shared resources prepared at the start of any review.
type reviewContext struct {
	Config      *ReviewConfig
	ProjectDocs map[string]string
	Env         []string
	Tracker     *UsageTracker
	Coverage    *ReviewCoverage // files the prompt does not show in full
}

// prepareReview reads project docs, Claude rules and context files (by path
// and by tier; tier may be nil) from rules.Root, loads file contents, and
// resolves the Claude environment. It also scopes pr.Diff for the prompt and
// records in Coverage which files the prompt does not show in full. Both the PR and local paths use this.
//
// With multiPass the contents of every file under max_file_size are loaded
// and pr.Diff is not trimmed: max_total_size and max_diff_size are applied
// per review pass instead (planPasses).
func prepareReview(pr *PRData, rules *RuleSources, tier *Tier, multiPass bool) (*reviewContext, error) {
	cfg := rules.Config
	projectDocs := readProjectDocsFrom(rules.Root, pr.Files, rules.FollowImports)
	ctxFiles, err := readContextFiles(rules.Root, cfg, pr.Files, tier, cfg.EffectiveMaxFileSize())
	if err != nil {
		return nil, err
	}
	for k, v := range ctxFiles {
		// A context file that is also a loaded CLAUDE.md is already there.
		if _, exists := projectDocs[k]; !exists {
			projectDocs[k] = v
		}
	}
	for k, v := range readClaudeRulesFrom(rules.Root, pr.Files, rules.FollowImports) {
		if _, exists := projectDocs[k]; exists {
			// Namespaces normally differ (.claude/rules/ vs CLAUDE.md paths);
			// guard anyway so a rule can never silently clobber a project doc.
			fmt.Fprintf(os.Stderr, "Claude rule %q collides with an existing project doc key — skipping\n", k)
			continue
		}
		projectDocs[k] = v
	}
	if len(projectDocs) > 0 {
		fmt.Fprintf(os.Stderr, "Loaded %d project doc(s) for review context\n", len(projectDocs))
	}

	maxTotal, maxDiff := cfg.EffectiveMaxTotalSize(), cfg.EffectiveMaxDiffSize()
	if multiPass {
		maxTotal, maxDiff = math.MaxInt, 0
	}
	fc := FetchFileContents(pr.Files, cfg.Ignore, cfg.EffectiveMaxFileSize(), maxTotal)
	coverage := scopePRForPrompt(pr, fc, maxDiff)

	return &reviewContext{
		Config:      cfg,
		ProjectDocs: projectDocs,
		Env:         resolveEnv(),
		Tracker:     &UsageTracker{},
		Coverage:    coverage,
	}, nil
}

// validateFindings keeps the findings that can be posted as a review thread
// (see anchorFinding) and removes non-actionable ones.
//
// prDiff is always the PR diff (base..head from GitHub or merge-base diff
// locally) — never the incremental diff. This ensures findings are scoped to
// the PR's own changes regardless of what diff the LLM prompt contained,
// filtering out rebase noise and hallucinated line numbers. PostReview anchors
// against the same diff and file list, so whatever survives here is posted.
func validateFindings(findings []Finding, prFiles []string, prDiff string) []Finding {
	files := fileSet(prFiles)
	validLines := parseDiffLines(prDiff)

	var anchored []Finding
	for _, f := range findings {
		if anchorFinding(f, files, validLines).Kind != anchorNone {
			anchored = append(anchored, f)
			continue
		}
		switch {
		case f.File == "":
			fmt.Fprintf(os.Stderr, "Dropped finding with no file: %s\n", f.ID)
		case !files[f.File]:
			fmt.Fprintf(os.Stderr, "Dropped finding on file outside PR: %s\n", f.File)
		default:
			fmt.Fprintf(os.Stderr, "Dropped finding outside PR scope: %s (%s:%d)\n", f.ID, f.File, f.Line)
		}
	}
	return FilterNonActionable(anchored)
}

// processFindings parses Claude's output, validates findings against the PR
// diff, and tags status for incremental reviews.
func processFindings(claudeText string, pr *PRData, incremental bool) ([]Finding, error) {
	findings, err := ParseFindings(claudeText)
	if err != nil {
		return nil, fmt.Errorf("parsing findings: %w", err)
	}

	prepareBodyFindings(findings, pr)
	findings = validateFindings(findings, pr.Files, pr.ValidationDiff())

	if incremental {
		for i := range findings {
			findings[i].Status = "new"
		}
	}

	if len(findings) == 0 {
		Stderrf(ansiGreen, "No new findings\n")
	} else {
		Stderrf(ansiYellow, "Found %d new findings\n", len(findings))
	}

	return findings, nil
}

// resolveOutputFormat determines the output format based on user preference and
// whether stdout is a TTY.
func resolveOutputFormat(pref string) string {
	if pref == "" {
		pref = "markdown"
	}
	if pref == "markdown" && stdoutIsTTY() {
		return "terminal"
	}
	return pref
}

// formatResult renders the ReviewResult in the given format.
func formatResult(result *ReviewResult, format string) (string, error) {
	switch format {
	case "json":
		return FormatJSON(result)
	case "terminal":
		return FormatTerminal(result), nil
	default:
		return FormatMarkdown(result), nil
	}
}

// trackUsage records the usage from a Claude call. It prefers per-model
// breakdowns from ModelUsages, falling back to the aggregate Usage.
func trackUsage(tracker *UsageTracker, result *providerResult, phase string) {
	if len(result.ModelUsages) > 0 {
		for i := range result.ModelUsages {
			result.ModelUsages[i].Phase = phase
			result.ModelUsages[i].DurationMS = result.DurationMS
			tracker.Add(result.ModelUsages[i])
		}
	} else {
		usage := result.Usage
		usage.Phase = phase
		tracker.Add(usage)
	}
}

// currentHEAD returns the current HEAD SHA.
func currentHEAD() (string, error) {
	out, err := exec.Command("git", "rev-parse", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("resolving HEAD: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// errorStatusDescription is the one-line commit-status description for a
// run that could not finish: what kind of failure, then the message, cut to
// the 140 characters GitHub keeps.
func errorStatusDescription(err error) string {
	msg := strings.Join(strings.Fields(err.Error()), " ")
	var pe *ProviderError
	switch {
	case strings.HasPrefix(msg, "config error") || strings.HasPrefix(msg, "loading config") || strings.HasPrefix(msg, "invalid config"):
		if !strings.HasPrefix(msg, "config error") {
			msg = "config error: " + msg
		}
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "timed out"):
		msg = "timeout: " + msg
	case errors.As(err, &pe):
		msg = "provider error: " + msg
	default:
		msg = "review failed: " + msg
	}
	const limit = 140
	if len(msg) > limit {
		msg = strings.ToValidUTF8(msg[:limit-3], "") + "..."
	}
	return msg
}

// Run orchestrates the full review flow using the platform adapter. A run
// that fails is reported through the platform, so it never looks like a
// clean review. A --fail-on threshold hit is a finished review, not a
// failure.
func Run(opts RunOptions) error {
	published := false
	err := run(opts, &published)
	// A failure after publishing is not reported: the review is on the PR,
	// so "not reviewed" would be false; what failed is in the logs.
	if isRunFailure(err) && !published && !opts.DryRun && opts.Platform != nil {
		opts.Platform.ReportFailure(err, opts.ReplyOnly)
	}
	return err
}

// isRunFailure reports whether Run's error means the review did not finish.
// A --fail-on threshold hit and a partial review are finished reviews.
func isRunFailure(err error) bool {
	var failOn *FailOnSeverityError
	var partial *PartialReviewError
	return err != nil && !errors.As(err, &failOn) && !errors.As(err, &partial)
}

// run is the review pipeline behind Run.
//
// A review run owns the review's commit status on the head it reviews:
// pending while it runs, its result once published, error when it fails
// before publishing. A reply-only run only refreshes the result. published
// is set once the run has published its result.
func run(opts RunOptions, published *bool) (err error) {
	startTime := time.Now()
	platform := opts.Platform
	pr := opts.PR

	// 1. Resolve repo name — needed for GitHub API calls and telemetry. A
	// pre-fetched PR (local review) never asks gh: the caller sets opts.Repo
	// from the git remote when it can, and leaves it empty otherwise.
	var detectRepoErr error
	if opts.Repo == "" && pr == nil {
		opts.Repo, detectRepoErr = DetectRepo()
	}

	// Propagate resolved repo to the platform adapter.
	if gp, ok := platform.(*GithubPlatform); ok && gp.Repo == "" && opts.Repo != "" {
		gp.Repo = opts.Repo
	}

	// 2. Fetch PR data if not pre-fetched (GitHub mode).
	if pr == nil {
		if opts.Repo == "" {
			if detectRepoErr != nil {
				return fmt.Errorf("detecting repo: %w", detectRepoErr)
			}
			return fmt.Errorf("detecting repo: could not determine repository")
		}

		fetched, err := FetchPR(opts.Repo, opts.PRNumber)
		if err != nil {
			return fmt.Errorf("fetching PR: %w", err)
		}
		pr = fetched

		// Skip setup PRs (workflow file being added for the first time).
		if isSetupPR(pr.Diff, pr.Files) {
			fmt.Fprintf(os.Stderr, "Setup PR detected — skipping review\n")
			if opts.Post {
				if err := PostComment(opts.Repo, opts.PRNumber,
					"## \U0001F425 CodeCanary\n\nSetup PR detected \u2014 skipping automated review. Future PRs will be reviewed automatically. \U0001F389"); err != nil {
					return fmt.Errorf("posting setup PR comment: %w", err)
				}
			}
			return nil
		}
	}

	// The commit every status of this run goes on.
	headSHA, err := currentHEAD()
	if err != nil {
		return fmt.Errorf("resolving HEAD: %w", err)
	}
	ownsStatus := !opts.ReplyOnly && !opts.DryRun
	defer func() {
		if ownsStatus && !*published && isRunFailure(err) {
			platform.SetRunStatus(headSHA, "error", errorStatusDescription(err))
		}
	}()

	// 3. Load the rules: config, docs and context files (from the base
	// branch on GitHub), then the PR's tier.
	rules, err := platform.LoadRules(pr, opts.ConfigPath)
	if err != nil {
		return err
	}
	if rules.Cleanup != nil {
		defer rules.Cleanup()
	}
	cfg := rules.Config
	if pr.LocalIntent != nil && !cfg.IntentEnabled() {
		return fmt.Errorf("an intent was passed, but intent review is off in the config (set intent.enabled: true); refusing to ignore it")
	}
	var tier *Tier
	if opts.Tier != "" {
		if tier, err = cfg.NamedTier(opts.Tier); err != nil {
			return err
		}
	} else {
		tier = cfg.ResolveTier(pr.Labels)
	}
	if tier != nil {
		if !tier.Config.Reviews() {
			Stderrf(ansiGreen, "Tier %s is not reviewed — skipping\n", tier.Name)
			if ownsStatus || opts.ReplyOnly {
				platform.SetRunStatus(headSHA, "success", tier.SkippedDescription())
			}
			return nil
		}
		if tier.Config.ReviewModel != "" {
			cfg.ReviewModel = tier.Config.ReviewModel
		}
		fmt.Fprintf(os.Stderr, "Tier %s — review model %s\n", tier.Name, cfg.ReviewModel)
	}

	// 3b. Let the platform skip events that need no review (review_on:
	// ready on a push, a label edit on a reviewed head), and narrow an edit
	// of the PR body on a reviewed head to re-checking the threads that
	// depend on the body: the triage model only, no review, no new finding.
	scope, err := platform.SkipReview(cfg, opts.ReplyOnly)
	if err != nil {
		return err
	}
	switch scope {
	case ScopeSkip:
		return nil
	case ScopeBody:
		opts.ReplyOnly = true
		opts.BodyOnly = true
		ownsStatus = false
	}

	// 3c. Round limit: once the tier's max_rounds heads have been reviewed,
	// a push or a reply only re-checks the open threads, as a reply-only run
	// does: the triage model judges whether each is fixed or settled, the
	// review model is not called, and no new finding is raised. Checked
	// before the intent gate: a capped PR is not reviewed again, whatever
	// its body says.
	roundLimit := 0
	if tier != nil && tier.Config.MaxRounds > 0 && !opts.DryRun {
		atLimit, err := platform.AtRoundLimit(headSHA, *tier)
		if err != nil {
			return err
		}
		if atLimit {
			roundLimit = tier.Config.MaxRounds
			opts.ReplyOnly = true
		}
	}

	// 3d. Intent review: a PR without an intent section is not reviewed
	// against nothing; it gets one blocker, and its head stays unreviewed.
	if blockers := ExtractIntent(pr, cfg).Blockers(); len(blockers) > 0 && !opts.ReplyOnly {
		if opts.DryRun {
			fmt.Fprintf(os.Stderr, "Intent gate: %s\n", strings.Join(blockers, "; "))
			return nil
		}
		if err := platform.PublishGate(headSHA, blockers); err != nil {
			return err
		}
		*published = true
		return nil
	}

	if ownsStatus {
		pending := "review running"
		if roundLimit > 0 {
			pending = "re-checking open findings (review limit reached)"
		}
		platform.SetRunStatus(headSHA, "pending", pending)
	}

	// 3e. Prepare shared review context.
	rctx, err := prepareReview(pr, rules, tier, opts.MultiPass)
	if err != nil {
		return err
	}
	if opts.ClaudePath != "" && cfg.Provider != "claude" {
		Stderrf(ansiYellow, "Warning: --claude-path is ignored for provider %q\n", cfg.Provider)
	}
	claudePath := cfg.ClaudePath
	if cfg.Provider == "claude" {
		if opts.ClaudePath != "" {
			claudePath = ClaudeCommand{opts.ClaudePath}
		}
		// Resolve the effective command before validation so LookPath and
		// execution use the same program.
		claudePath = claudePath.orDefault()
		cfg.ClaudePath = claudePath
		if !opts.DryRun {
			if _, err := exec.LookPath(claudePath[0]); err != nil {
				return fmt.Errorf("claude binary %q not found: %w", claudePath[0], err)
			}
		}
	}
	reviewMC := &ModelConfig{Provider: cfg.Provider, Model: cfg.ReviewModel, AdvisorModel: cfg.AdvisorModel, APIBase: cfg.APIBase, APIKeyEnv: cfg.APIKeyEnv}
	triageMC := &ModelConfig{Provider: cfg.Provider, Model: cfg.TriageModel, APIBase: cfg.APIBase, APIKeyEnv: cfg.APIKeyEnv}
	if cfg.Provider == "claude" {
		reviewMC.ClaudeArgs = cfg.ClaudeArgs
		reviewMC.ClaudePath = claudePath
		// Tools are review-only — triage stays single-shot to keep cost
		// predictable. Triage operates on small per-thread prompts that don't
		// benefit from filesystem lookups.
		reviewMC.ClaudeReviewTools = NormalizeClaudeReviewTools(cfg.ClaudeReviewTools)
		// Running commands is review-only too. The platform has already
		// cleared it where it must not apply (GitHub; see dropExec).
		reviewMC.ClaudeReviewExec = cfg.ClaudeReviewExec
		triageMC.ClaudeArgs = cfg.ClaudeArgs
		triageMC.ClaudePath = claudePath
	}
	reviewMC.WorkspaceTree = pr.TreeSHA
	reviewProvider := NewProviderForRole(reviewMC, rctx.Env)
	triageProvider := NewProviderForRole(triageMC, rctx.Env)
	tracker := rctx.Tracker

	// 4. Load previous findings via the platform adapter.
	reviewThreads, previousSHA, startIndex := platform.LoadPreviousFindings()

	// Reply-only mode: bail early if there are no threads to evaluate.
	if opts.ReplyOnly && (len(reviewThreads) == 0 || previousSHA == "") {
		if roundLimit > 0 {
			return publishRoundLimitWithNothingOpen(platform, pr, opts, headSHA, previousSHA, roundLimit, published)
		}
		fmt.Fprintf(os.Stderr, "No previous review threads to evaluate\n")
		// Every thread on the reviewed head is resolved: nothing blocks it.
		if previousSHA != "" && previousSHA == headSHA && !opts.DryRun {
			platform.SetRunStatus(headSHA, "success", statusCounts(0, 0))
		}
		return nil
	}

	// 5. Triage & build prompt.
	var src *promptSource // what the review prompt is built from; nil when there is none
	var prompt string
	var fixed []fixedThread
	var stillOpenFindings []Finding
	var incrementalDiff string
	// A previous SHA alone is enough to enter the incremental path. When
	// previous findings were all resolved (reviewThreads empty), we still
	// want to scope the next review to commits since that baseline instead
	// of re-reviewing the whole PR.
	isIncremental := previousSHA != ""

	if isIncremental {
		src, fixed, stillOpenFindings, incrementalDiff = runTriage(
			pr, cfg, rctx.ProjectDocs, triageProvider, tracker, platform,
			reviewThreads, previousSHA, startIndex, opts,
		)
	} else {
		// First review — full diff.
		label := pr.HeadBranch
		if opts.PRNumber > 0 {
			label = fmt.Sprintf("PR #%d", opts.PRNumber)
		}
		Stderrf(ansiBold, "Reviewing %s...\n", label)
		src = &promptSource{
			Files:    pr.Files,
			Diff:     pr.Diff,
			Contents: pr.FileContents,
			Build: func(files []string, diff string, contents map[string]string) string {
				view := *pr
				view.Files, view.Diff, view.FileContents = files, diff, contents
				return BuildPrompt(&view, cfg, startIndex, rctx.ProjectDocs)
			},
		}
	}
	if src != nil {
		prompt = src.prompt()
	}

	// 5b. A MultiPass review splits a change that does not fit one prompt
	// into passes (nil when it fits: the one prompt above is sent). A plan
	// of one pass is the one prompt, trimmed: it is sent as a single call.
	var passes []reviewPass
	if opts.MultiPass && !opts.ReplyOnly && src != nil {
		passes = planPasses(src, cfg.EffectiveMaxDiffSize(), cfg.EffectiveMaxTotalSize())
		if len(passes) > 0 {
			fmt.Fprint(os.Stderr, planNote(passes, cfg.EffectiveMaxDiffSize(), cfg.EffectiveMaxTotalSize()))
		}
		for _, p := range passes {
			rctx.Coverage.TruncatedDiff = addUnique(rctx.Coverage.TruncatedDiff, p.Truncated...)
			rctx.Coverage.DiffOnly = addUnique(rctx.Coverage.DiffOnly, p.DiffOnly...)
		}
		if len(passes) == 1 {
			prompt = passes[0].Prompt
			passes = nil
		}
	}

	// 6. Dry run — print prompt and return. Several passes are printed in
	// order, separated by a "---" line.
	if opts.DryRun {
		if len(passes) > 0 {
			for i, p := range passes {
				if i > 0 {
					fmt.Print("\n---\n\n")
				}
				fmt.Print(p.Prompt)
			}
		} else if prompt != "" {
			fmt.Print(prompt)
		}
		return nil
	}

	if prompt != "" && len(passes) == 0 {
		fmt.Fprintf(os.Stderr, "Prompt size: %d bytes\n", len(prompt))
	}

	// 7. Budget check & LLM call. A MultiPass review records the files of
	// a call that did not complete as not read (Coverage.PassFailed), and
	// those of a call whose answer was cut short (Coverage.AnswerTruncated).
	var findings []Finding
	if !opts.ReplyOnly && prompt != "" && len(passes) == 0 {
		if err := CheckBudget(tracker, cfg.MaxBudgetUSD); err != nil {
			fmt.Fprintf(os.Stderr, "Skipping review call: %v\n", err)
			prompt = ""
			if opts.MultiPass {
				rctx.Coverage.PassFailed = addUnique(rctx.Coverage.PassFailed, src.Files...)
			}
		}
	}
	if !opts.ReplyOnly && prompt != "" {
		if len(passes) > 0 {
			res, err := runPasses(passes, reviewProvider, pr, isIncremental, cfg, tracker, opts.PRNumber, startIndex)
			if err != nil {
				return err
			}
			findings = res.Findings
			rctx.Coverage.PassFailed = addUnique(rctx.Coverage.PassFailed, res.Failed...)
			rctx.Coverage.AnswerTruncated = addUnique(rctx.Coverage.AnswerTruncated, res.Truncated...)
		} else {
			var truncated bool
			findings, truncated, err = reviewCall(reviewProvider, prompt, pr, isIncremental, cfg, tracker)
			if err != nil {
				return err
			}
			if truncated && opts.MultiPass {
				Stderrf(ansiYellow, "%s", truncatedNote("Review answer", len(src.Files)))
				rctx.Coverage.AnswerTruncated = addUnique(rctx.Coverage.AnswerTruncated, src.Files...)
			}
		}
		// Before the filters below, which treat non-blocking findings and
		// open questions differently: an intent finding is always blocking.
		if cfg.IntentEnabled() {
			enforceIntentFindings(findings, ExtractIntent(pr, cfg))
		}
		if isIncremental {
			findings = FilterLateFindings(findings, incrementalDiff)
			known := make([]Finding, len(reviewThreads))
			for i := range reviewThreads {
				known[i] = threadFinding(platform, reviewThreads, i)
			}
			findings = FilterKnownDuplicates(findings, known)
		}
	}
	findings, questions := SplitOpenQuestions(findings)
	if len(questions) > 0 {
		fmt.Fprintf(os.Stderr, "%d finding(s) need verification — listed as open questions, not threads\n", len(questions))
	}

	// 8. Build result.
	result := &ReviewResult{
		PRNumber:   opts.PRNumber,
		Repo:       opts.Repo,
		Findings:   findings,
		StillOpen:  stillOpenFindings,
		Questions:  questions,
		SHA:        headSHA,
		Tree:       pr.TreeSHA,
		MergeBase:  pr.MergeBaseSHA,
		RoundLimit: roundLimit,
	}
	if !rctx.Coverage.IsEmpty() {
		result.Coverage = rctx.Coverage
	}
	tierName := ""
	if tier != nil {
		tierName = tier.Name
	}
	result.Cost = tracker.ReviewCost(tierName, cfg.ReviewModel)
	if rules.BaseSHA != "" {
		result.RulesChanged = changedRuleFiles(pr.Files, cfg)
	}

	// 9. Publish results via the platform adapter.
	// Reply-only runs still publish so the latest top-level review's status
	// block is refreshed in place (Publish routes same-SHA runs to the edit
	// path). Skipping here would leave the PR summary stale after author
	// replies.
	if err := platform.Publish(result, pr, reviewThreads, fixed); err != nil {
		return err
	}
	*published = true

	// 10. Save state for future incremental reviews.
	// Skip in reply-only mode to avoid overwriting previous findings with an empty slice.
	if !opts.DryRun && !opts.ReplyOnly {
		if err := platform.SaveState(result, stillOpenFindings, isIncremental); err != nil {
			return err
		}
	}

	// 11. Report usage.
	prDiffForSize := pr.ValidationDiff()
	linesAdded, linesRemoved := countDiffLines(prDiffForSize)
	filesChanged := len(FilesFromDiff(prDiffForSize))
	tracker.SetPRSize(linesAdded, linesRemoved, filesChanged)
	platform.ReportUsage(tracker)

	// 11b. --fail-on: compute whether findings meet the severity threshold.
	// Deferred until after telemetry so that failing runs still emit usage data.
	var failOnErr error
	if opts.FailOnSeverity != "" {
		if count := countAtOrAboveSeverity(result, opts.FailOnSeverity); count > 0 {
			failOnErr = &FailOnSeverityError{Severity: opts.FailOnSeverity, Count: count}
		}
	}

	// 11c. A MultiPass review that did not read every file whole says so,
	// and fails unless the caller accepts a partial review.
	var partialErr error
	if opts.MultiPass {
		partialErr = checkPartial(rctx.Coverage, opts.AllowPartial)
	}

	// 12. Anonymous telemetry (fire-and-forget).
	if !opts.DryRun && telemetry.Enabled() {
		calls := tracker.Calls()
		var totalIn, totalOut, totalCache int
		var totalCost float64
		for _, c := range calls {
			totalIn += c.InputTokens
			totalOut += c.OutputTokens
			totalCache += c.CacheReadTokens
			totalCost += c.CostUSD
		}
		bySeverity := make(map[string]int)
		for _, f := range result.Findings {
			bySeverity[f.Severity]++
		}
		platformName := "github"
		if _, ok := opts.Platform.(*LocalPlatform); ok {
			platformName = "local"
		}
		telemetry.SendReview(telemetry.ReviewEvent{
			Repo:              opts.Repo,
			Version:           opts.Version,
			Provider:          cfg.Provider,
			ReviewModel:       cfg.ReviewModel,
			TriageModel:       cfg.TriageModel,
			Platform:          platformName,
			IsIncremental:     isIncremental,
			LinesAdded:        linesAdded,
			LinesRemoved:      linesRemoved,
			FilesChanged:      filesChanged,
			NewFindings:       len(result.Findings),
			StillOpenFindings: len(result.StillOpen),
			BySeverity:        bySeverity,
			InputTokens:       totalIn,
			OutputTokens:      totalOut,
			CacheReadTokens:   totalCache,
			CostUSD:           totalCost,
			DurationMS:        time.Since(startTime).Milliseconds(),
		})
	}

	return joinFinished(failOnErr, partialErr)
}

// reviewCall sends one review prompt and returns its validated findings: the
// call, one retry when the answer has no ```json fence, and salvage of a
// truncated answer. truncated is true when the answer hit the output limit
// and could not be parsed whole: the findings are the ones salvaged (maybe
// none), and the model may have raised more. A PR review ignores it.
func reviewCall(reviewProvider ModelProvider, prompt string, pr *PRData, isIncremental bool, cfg *ReviewConfig, tracker *UsageTracker) (findings []Finding, truncated bool, err error) {
	callReview := func(p string) (*providerResult, error) {
		out, err := reviewProvider.Run(context.Background(), p, RunOpts{
			MaxBudgetUSD: cfg.MaxBudgetUSD,
			Timeout:      cfg.EffectiveTimeout(),
		})
		if err != nil {
			return nil, err
		}
		trackUsage(tracker, out, "review")
		if out.Truncated {
			Stderrf(ansiYellow, "Warning: review response was truncated — findings may be incomplete\n")
		}
		return out, nil
	}
	claudeOut, err := callReview(prompt)
	if err != nil {
		return nil, false, err
	}

	findings, err = processFindings(claudeOut.Text, pr, isIncremental)
	// An answer with no ```json fence at all (the model said "no
	// findings" in prose) gets one retry that asks for the fenced
	// array. Prose is never read as zero findings: it may describe
	// real ones. A second answer without a fence fails as before.
	if err != nil && !claudeOut.Truncated && errors.Is(err, ErrNoJSONFence) {
		if bErr := CheckBudget(tracker, cfg.MaxBudgetUSD); bErr != nil {
			return nil, false, fmt.Errorf("%w (not retried: %v)", err, bErr)
		}
		Stderrf(ansiYellow, "Review answer had no ```json code fence — asking once more for the JSON array\n")
		claudeOut, err = callReview(WithFenceRetry(prompt))
		if err != nil {
			return nil, false, err
		}
		findings, err = processFindings(claudeOut.Text, pr, isIncremental)
	}
	if err != nil {
		if !claudeOut.Truncated {
			return nil, false, err
		}
		// Truncation broke the JSON — salvage any complete findings
		// and run them through the same validation pipeline.
		if salvaged, sErr := ParseFindingsSalvage(claudeOut.Text); sErr == nil && len(salvaged) > 0 {
			prepareBodyFindings(salvaged, pr)
			findings = validateFindings(salvaged, pr.Files, pr.ValidationDiff())
			if isIncremental {
				for i := range findings {
					findings[i].Status = "new"
				}
			}
			Stderrf(ansiYellow, "Salvaged %d finding(s) from truncated response\n", len(findings))
			return findings, true, nil
		}
		Stderrf(ansiYellow, "Could not parse truncated response — proceeding with no findings\n")
		return nil, true, nil
	}
	return findings, false, nil
}

// publishRoundLimitWithNothingOpen settles a run past the round limit that
// has no open thread to re-check: the head passes. The previous review's SHA
// must be known: LoadPreviousFindings returns no threads and no SHA when it
// cannot read them, and that must not pass a head whose threads are open.
func publishRoundLimitWithNothingOpen(platform ReviewPlatform, pr *PRData, opts RunOptions, headSHA, previousSHA string, roundLimit int, published *bool) error {
	if previousSHA == "" {
		return fmt.Errorf("review limit reached: could not load the previous review and its threads")
	}
	fmt.Fprintf(os.Stderr, "No open review threads to re-check\n")
	result := &ReviewResult{PRNumber: opts.PRNumber, Repo: opts.Repo, SHA: headSHA, RoundLimit: roundLimit}
	if err := platform.Publish(result, pr, nil, nil); err != nil {
		return err
	}
	*published = true
	return nil
}

// runTriage handles the incremental review: classify previous threads, evaluate
// via LLM, handle resolutions, and gather what the incremental prompt is built
// from. Returns the prompt's source (nil when there is no prompt), fixed
// threads, still-open findings, and the incremental diff the prompt reviewed
// ("" when it fell back to the full PR diff).
func runTriage(
	pr *PRData, cfg *ReviewConfig, projectDocs map[string]string,
	triageProvider ModelProvider, tracker *UsageTracker, platform ReviewPlatform,
	reviewThreads []ReviewThread, previousSHA string, startIndex int,
	opts RunOptions,
) (*promptSource, []fixedThread, []Finding, string) {
	if len(reviewThreads) > 0 {
		Stderrf(ansiBold, "Re-evaluating %d unresolved thread(s) (base %s)...\n", len(reviewThreads), shortSHA(previousSHA))
	} else {
		Stderrf(ansiBold, "Reviewing new commits since %s...\n", shortSHA(previousSHA))
	}

	// Try to compute an incremental diff (only changes since last review).
	// This produces a smaller prompt when available. If it fails (e.g. the
	// previous SHA or a merge-base cannot be fetched), we fall back to the
	// full PR diff.
	incrementalDiff, diffErr := platform.GetIncrementalDiff(previousSHA, pr)
	if diffErr != nil {
		fmt.Fprintf(os.Stderr, "Could not compute incremental diff (%v), will use full PR diff for reevaluation\n", diffErr)
	} else {
		allowed := make(map[string]bool, len(pr.Files))
		for _, f := range pr.Files {
			allowed[f] = true
		}
		incrementalDiff = ScopeDiffToFiles(incrementalDiff, allowed)
	}

	// Phase 1: Go-driven triage — classify threads.
	// Two diffs serve different purposes:
	//   activityDiff (incremental): decides whether to skip — when empty, threads
	//     with no new activity are TriageSkip (no LLM cost).
	//   contextDiff (pr.Diff): determines classification (code-changed vs cross-file)
	//     and provides FileDiff/FileSnippet for evaluation. Using the full PR diff
	//     ensures fixes from earlier pushes are visible to the evaluator.
	activityDiff := incrementalDiff
	if diffErr != nil {
		activityDiff = pr.ValidationDiff()
	}
	botLogin := platform.ExcludedAuthor(reviewThreads)
	triaged := ClassifyThreads(reviewThreads, activityDiff, pr.ValidationDiff(), botLogin, pr.Files, pr.FileContents)
	intent := ExtractIntent(pr, cfg)
	applyIntent(triaged, intent, pr.ValidationDiff(), pr.FileContents, func(t TriagedThread) Finding {
		return threadFinding(platform, reviewThreads, t.Index)
	})
	applyBody(triaged, pr)
	if opts.BodyOnly {
		keepBodyThreadsOnly(triaged)
	}

	var fixed []fixedThread

	if opts.DryRun {
		LogTriage(triaged)
		for _, t := range triaged {
			if t.Class == TriageSkip || t.Class == TriageFileRemovedFromPR || t.Class == TriagePreviouslyFixed {
				continue
			}
			fmt.Print("\n---\n\n")
			fmt.Print(BuildPerThreadPrompt(t, cfg))
		}
		fmt.Print("\n---\n\n")
	} else {
		LogTriage(triaged)

		// Pre-evaluation: auto-resolve file-removed threads, and threads an
		// earlier run judged fixed (Go-only, no LLM).
		for _, t := range triaged {
			switch t.Class {
			case TriageFileRemovedFromPR:
				fixed = append(fixed, fixedThread{Index: t.Index, Reason: "file_removed"})
			case TriagePreviouslyFixed:
				fixed = append(fixed, fixedThread{Index: t.Index, Reason: "code_change"})
			}
		}
		if len(fixed) > 0 {
			platform.HandleResolutions(reviewThreads, fixed)
		}

		// LLM evaluation for remaining threads.
		needsEval := countNonSkipped(triaged)
		if needsEval > 0 {
			resolutions := EvaluateThreadsParallel(triaged, triageProvider, cfg, 3, tracker, cfg.MaxBudgetUSD)
			LogResolutions(triaged, resolutions)
			llmFixed := toFixedThreads(resolutions)
			if len(llmFixed) > 0 {
				platform.HandleResolutions(reviewThreads, llmFixed)
				fixed = append(fixed, llmFixed...)
			}
			if cfg.ResolveAcceptedReplies {
				if rejected := rejectedReplies(triaged, resolutions); len(rejected) > 0 {
					platform.AnswerRejectedReplies(reviewThreads, rejected)
				}
			}
		} else if len(fixed) == 0 {
			fmt.Fprintf(os.Stderr, "No threads need re-evaluation — skipping Claude\n")
		}
	}

	if opts.ReplyOnly {
		return nil, fixed, nil, ""
	}

	// Phase 2: Build review prompt for new findings.
	// code_change and file_removed threads are truly resolved. Other reasons
	// (dismissed, acknowledged, rebutted) stay in unresolved so they
	// get re-triaged on future pushes.
	fixedSet := make(map[int]bool, len(fixed))
	for _, f := range fixed {
		if f.Index >= 0 && f.Index < len(reviewThreads) && isTrueResolution(f.Reason) {
			fixedSet[f.Index] = true
		}
	}
	var unresolved []ReviewThread
	var stillOpenFindings []Finding
	for i, t := range reviewThreads {
		if fixedSet[i] {
			continue
		}
		unresolved = append(unresolved, t)
		stillOpenFindings = append(stillOpenFindings, threadFinding(platform, reviewThreads, i))
	}

	// Build resolved context for the incremental review prompt (anti-ping-pong).
	// Only include code_change resolutions here. Other resolution kinds are
	// deliberately omitted:
	//   - file_removed: the finding's file is no longer in pr.Files, so the
	//     incremental prompt's file allowlist already prevents the reviewer
	//     from anchoring a finding back to that path. There is no surface
	//     left to ping-pong against.
	//   - dismissed / acknowledged / rebutted: not considered truly resolved
	//     (see fixedSet construction above) — those threads stay in
	//     `unresolved` and are surfaced via "Known Issues" instead.
	//
	// Full description + suggestion are surfaced so the incremental reviewer
	// recognizes cascading implementations (e.g. test updates reflecting a
	// removal the previous cycle requested). For local mode the saved Finding
	// preserves those fields losslessly; for GitHub mode FindingFromThread
	// recovers them from the embedded JSON marker.
	var resolvedCtx []ResolvedContext
	for _, f := range fixed {
		if f.Index < 0 || f.Index >= len(reviewThreads) || f.Reason != "code_change" {
			continue
		}
		t := reviewThreads[f.Index]
		finding := threadFinding(platform, reviewThreads, f.Index)
		title := finding.Title
		if title == "" {
			title = t.Body
			if nl := strings.Index(title, "\n"); nl >= 0 {
				title = title[:nl]
			}
		}
		resolvedCtx = append(resolvedCtx, ResolvedContext{
			Path:        t.Path,
			Line:        t.Line,
			Title:       title,
			Description: finding.Description,
			Suggestion:  finding.Suggestion,
			Reason:      f.Reason,
			Rationale:   f.Rationale,
		})
	}

	resolved := len(fixedSet)
	if resolved > 0 {
		fmt.Fprintf(os.Stderr, "%d finding(s) resolved by code changes\n", resolved)
	}

	build := func(files []string, diff string, contents map[string]string) string {
		return BuildIncrementalPrompt(diff, cfg, unresolved, opts.PRNumber, startIndex, contents, files, resolvedCtx, projectDocs, intent)
	}
	var src *promptSource
	if diffErr != nil {
		// No incremental diff available — fall back to full PR diff but pass
		// known issues so the LLM avoids duplicating them.
		fbPlural := "s"
		if len(unresolved) == 1 {
			fbPlural = ""
		}
		Stderrf(ansiBold, "Falling back to full review (%d known issue%s excluded)...\n", len(unresolved), fbPlural)
		src = &promptSource{Files: pr.Files, Diff: pr.Diff, Contents: pr.FileContents, Build: build}
	} else if strings.TrimSpace(incrementalDiff) == "" {
		// No new changes — return previous findings as still-open.
		Stderrf(ansiGreen, "No new changes since last review\n")
		return nil, fixed, stillOpenFindings, ""
	} else {
		incFiles := FilesFromDiff(incrementalDiff)
		incContents := make(map[string]string, len(incFiles))
		for _, f := range incFiles {
			if content, ok := pr.FileContents[f]; ok {
				incContents[f] = content
			}
		}
		plural := "s"
		if len(unresolved) == 1 {
			plural = ""
		}
		Stderrf(ansiBold, "Reviewing incremental changes (%d known issue%s excluded)...\n", len(unresolved), plural)
		src = &promptSource{Files: incFiles, Diff: incrementalDiff, Contents: incContents, Build: build}
	}

	if diffErr != nil {
		return src, fixed, stillOpenFindings, ""
	}
	return src, fixed, stillOpenFindings, incrementalDiff
}

// threadFinding returns the finding behind threads[i], marked "still open".
// Local state keeps the original finding losslessly; GitHub threads carry it
// in their embedded JSON marker, which FindingFromThread reads.
func threadFinding(platform ReviewPlatform, threads []ReviewThread, i int) Finding {
	if lp, ok := platform.(*LocalPlatform); ok {
		if f, ok := lp.SavedFinding(i); ok && (f.Title != "" || f.Description != "") {
			f.Status = "still open"
			return f
		}
	}
	return FindingFromThread(threads[i])
}

// LoadReviewConfig loads the review config from the given path, or
// auto-detects via findConfigSource() when configPath is empty. A config
// auto-discovered in the repository is untrusted (see dropUntrustedKeys); one
// passed with -c, the personal per-repo config, the legacy global config and
// the GitHub Actions config are loaded as written, except that
// claude_review_exec is honoured only from the first two (dropUntrustedExec).
func LoadReviewConfig(configPath string) (*ReviewConfig, error) {
	source := sourcePersonal // a path given by the caller is trusted
	if configPath == "" {
		found, src, err := findConfigSource()
		if err != nil {
			return nil, fmt.Errorf("loading config: %w", err)
		}
		configPath, source = found, src
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	switch source {
	case sourceRepo:
		cfg.dropUntrustedKeys(configPath)
	case sourceRepoCI:
		// In CI the repository's config is the change's own.
		cfg.dropUntrustedExec("the repository config", configPath)
	case sourceLegacyGlobal:
		// One file for every repository: it cannot say which repositories'
		// authors are trusted to have their code run.
		cfg.dropUntrustedExec("the legacy global config", configPath)
	}
	return cfg, nil
}

// isTrueResolution returns true for resolution reasons that fully close a thread.
// code_change and file_removed are true resolutions. Other reasons (dismissed,
// acknowledged, rebutted) keep the thread open for re-triage.
func isTrueResolution(reason string) bool {
	return reason == "code_change" || reason == "file_removed"
}

// shortSHA returns the first 8 characters of a SHA, or the full string if shorter.
func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
