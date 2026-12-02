package review

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The report behind these tests: a blocking finding about the PR body (its
// Testing section held a placeholder) was posted on a code line the PR
// touched. The body was fixed twice; the body edit was skipped as "this head
// was already reviewed", the reply was judged without the body, and pushes
// with no file change judged the unchanged code. Nothing could resolve it.

const (
	bodyBefore = "## Testing\nRan the e2e suite: CI_TIMINGS\n"
	bodyAfter  = "## Testing\nRan the e2e suite locally (3 runs, all green).\n"
)

// bodyThread is the open body finding, raised against bodyBefore, as GitHub
// returns it.
func bodyThread(replies ...ThreadReply) ReviewThread {
	return ReviewThread{
		ID:   "TB",
		Path: limitFile,
		Body: FormatFindingComment(&Finding{
			ID:          "unverified-claim",
			File:        limitFile,
			Severity:    "warning",
			Title:       "Testing section holds a placeholder",
			Description: "The Testing section says `CI_TIMINGS` instead of the runs that were made.",
			Target:      findingTargetBody,
			BodyHash:    prBodyHash(bodyBefore),
		}),
		Author:  BotLogin,
		Replies: replies,
	}
}

// codeThread is an open code finding with an author reply.
func codeThread(replies ...ThreadReply) ReviewThread {
	th := limitThread(false, replies...)
	th.ID = "TC"
	return th
}

var authorReply = ThreadReply{Author: "pr-author", Body: "Replaced the placeholder with the runs I made."}

// runBodyReview runs the review pipeline on PR 105, whose body is now body,
// with platform p (no tiers, no round limit), and returns the fake models.
func runBodyReview(t *testing.T, p *limitPlatform, body string, replyOnly bool, triageAnswer string) *limitModels {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo := gitRepo{t: t, dir: dir}
	repo.git("init", "-q")
	repo.git("config", "user.email", "test@example.com")
	repo.git("config", "user.name", "test")
	repo.write(limitFile, "line one\nline two\nconst held = await read()\nline four\n")
	head := repo.commitAll("init")
	t.Chdir(dir)
	t.Setenv("CODECANARY_NO_TELEMETRY", "1")
	t.Setenv("CODECANARY_PROVIDER_SECRET", "test")
	t.Setenv("GITHUB_OUTPUT", "")

	models := useLimitModels(t, triageAnswer)
	p.cfg = &ReviewConfig{Provider: limitFakeProvider, ReviewModel: "review-model", TriageModel: "triage-model"}
	p.root = dir
	if p.previousSHA == "" {
		p.previousSHA = head
	}
	pr := &PRData{Number: 105, Body: body, Files: []string{limitFile}, Diff: limitFixDiff, HeadSHA: head}
	if err := Run(RunOptions{Repo: "owner/repo", PRNumber: 105, Post: true, ReplyOnly: replyOnly, PR: pr, Platform: p}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return models
}

const resolvedByEdit = "```json\n{\"resolved\": true, \"reason\": \"code_change\", \"rationale\": \"The placeholder is replaced by the runs made.\"}\n```"

// Body fixed, then the `edited` event on the reviewed head: the body finding
// is re-checked against the body as it reads now and resolved. The code
// thread is left alone and the review model never runs.
func TestBodyEditResolvesBodyFinding(t *testing.T) {
	p := &limitPlatform{threads: []ReviewThread{bodyThread(), codeThread(authorReply)}, scope: ScopeBody}
	models := runBodyReview(t, p, bodyAfter, false, resolvedByEdit)

	if n := len(models.callsTo("review-model")); n != 0 {
		t.Errorf("review model ran %d time(s) on a body edit", n)
	}
	calls := models.callsTo("triage-model")
	if len(calls) != 1 {
		t.Fatalf("triage calls = %d, want 1 (the body finding only)", len(calls))
	}
	if !strings.Contains(calls[0].prompt, "3 runs, all green") || strings.Contains(calls[0].prompt, "CI_TIMINGS\n</pr-body>") {
		t.Errorf("the evaluation did not see the body as it reads now:\n%s", calls[0].prompt)
	}
	if strings.Contains(calls[0].prompt, "## Code Changes") {
		t.Errorf("a body finding was judged on code:\n%s", calls[0].prompt)
	}
	if len(p.resolved) != 1 || p.resolved[0].Index != 0 || p.resolved[0].Reason != "code_change" {
		t.Errorf("resolutions = %+v, want the body thread resolved", p.resolved)
	}
	s := computeReviewSummary(p.publishThreads, p.publishFixed, p.published.Findings)
	if s.StillOpen != 1 || s.Blocking != 1 {
		t.Errorf("summary = %+v, want the code thread still open and blocking", s)
	}
}

// Body fixed, then a reply on the thread (reply-only run): the edit is seen
// even though the code did not change, and resolves the finding.
func TestBodyFixedThenReplyResolves(t *testing.T) {
	p := &limitPlatform{threads: []ReviewThread{bodyThread(authorReply)}}
	models := runBodyReview(t, p, bodyAfter, true, resolvedByEdit)

	calls := models.callsTo("triage-model")
	if len(calls) != 1 || !strings.Contains(calls[0].prompt, "edited the description since, and replied") {
		t.Fatalf("triage calls = %+v, want one evaluation of the edit and the reply", calls)
	}
	if len(p.resolved) != 1 || p.resolved[0].Reason != "code_change" {
		t.Errorf("resolutions = %+v, want resolved by the edit", p.resolved)
	}
}

// A push with no file change after the body was fixed resolves it too.
func TestBodyFixedThenEmptyPushResolves(t *testing.T) {
	p := &limitPlatform{threads: []ReviewThread{bodyThread()}, previousSHA: "reviewed-before"}
	models := runBodyReview(t, p, bodyAfter, false, resolvedByEdit)

	if len(models.callsTo("triage-model")) != 1 {
		t.Fatal("the body finding was not re-checked on the push")
	}
	if len(p.resolved) != 1 || p.resolved[0].Reason != "code_change" {
		t.Errorf("resolutions = %+v, want resolved by the edit", p.resolved)
	}
}

// Body edited but still wrong: the evaluator says so and the thread stays
// open and blocking.
func TestBodyEditThatKeepsTheProblemStaysOpen(t *testing.T) {
	still := "## Testing\nRan the e2e suite: CI_TIMINGS (will fill in)\n"
	p := &limitPlatform{threads: []ReviewThread{bodyThread()}, scope: ScopeBody}
	runBodyReview(t, p, still, false, "```json\n{\"resolved\": false}\n```")

	if len(p.resolved) != 0 {
		t.Errorf("resolutions = %+v, want none", p.resolved)
	}
	if s := computeReviewSummary(p.publishThreads, p.publishFixed, nil); s.Blocking != 1 {
		t.Errorf("summary = %+v, want the body finding blocking", s)
	}
}

// Body unchanged and a reply claiming it was fixed: judged on the reply, and
// a "fixed" verdict is refused, since the description shows no edit.
func TestBodyUnchangedReplyCannotClaimAFix(t *testing.T) {
	p := &limitPlatform{threads: []ReviewThread{bodyThread(authorReply)}}
	models := runBodyReview(t, p, bodyBefore, true, resolvedByEdit)

	calls := models.callsTo("triage-model")
	if len(calls) != 1 || !strings.Contains(calls[0].prompt, "has not changed since") {
		t.Fatalf("triage calls = %+v, want one reply evaluation that says the body is unchanged", calls)
	}
	if len(p.resolved) != 0 {
		t.Errorf("resolutions = %+v, want none: the body was not edited", p.resolved)
	}
}

// Body unchanged and no reply: nothing to re-check, whatever was pushed.
func TestBodyUnchangedNoReplyIsSkipped(t *testing.T) {
	p := &limitPlatform{threads: []ReviewThread{bodyThread()}, previousSHA: "reviewed-before", incDiff: limitFixDiff}
	models := runBodyReview(t, p, bodyBefore, false, resolvedByEdit)
	if n := len(models.callsTo("triage-model")); n != 0 {
		t.Errorf("triage calls = %d, want 0: a code push says nothing about the body", n)
	}
	if len(p.resolved) != 0 {
		t.Errorf("resolutions = %+v, want none", p.resolved)
	}
}

// Code findings keep their behaviour: a reply with no code change is judged
// on the reply and the file, with no PR body in the prompt.
func TestCodeFindingReplyUnchanged(t *testing.T) {
	p := &limitPlatform{threads: []ReviewThread{codeThread(authorReply)}}
	models := runBodyReview(t, p, bodyAfter, true, resolvedByEdit)

	calls := models.callsTo("triage-model")
	if len(calls) != 1 {
		t.Fatalf("triage calls = %d, want 1", len(calls))
	}
	if strings.Contains(calls[0].prompt, "<pr-body>") || !strings.Contains(calls[0].prompt, "The author replied.") {
		t.Errorf("code finding prompt changed:\n%s", calls[0].prompt)
	}
	if len(p.resolved) != 0 {
		t.Errorf("resolutions = %+v: a reply alone still cannot resolve a code finding as code_change", p.resolved)
	}
}

func TestPrepareBodyFindings(t *testing.T) {
	pr := &PRData{Number: 7, Body: bodyBefore, Files: []string{"a.go", "b.go"}}
	in := []Finding{
		{ID: "unverified-claim", File: "b.go", Line: 12, Target: "body"},
		{ID: "unverified-claim", File: "docs/elsewhere.md", Line: 3, Target: "body"},
		{ID: "nil-deref", File: "a.go", Line: 4, Target: "code", BodyHash: "forged"},
	}
	prepareBodyFindings(in, pr)
	if in[0].Line != 0 || in[0].File != "b.go" || in[0].BodyHash != prBodyHash(bodyBefore) {
		t.Errorf("body finding = %+v, want file-level on b.go with the body's hash", in[0])
	}
	if in[1].File != "a.go" {
		t.Errorf("body finding on a file outside the PR = %+v, want moved to a PR file", in[1])
	}
	if in[2].Target != "" || in[2].BodyHash != "" || in[2].Line != 4 {
		t.Errorf("code finding = %+v, want untouched apart from the cleared target and hash", in[2])
	}
	if kept := validateFindings(in, pr.Files, ""); len(kept) != 3 {
		t.Errorf("validateFindings kept %d of 3: body findings must survive with no diff line", len(kept))
	}

	local := []Finding{{ID: "x", File: "a.go", Line: 4, Target: "body"}}
	prepareBodyFindings(local, &PRData{Files: []string{"a.go"}})
	if local[0].Target != "" || local[0].Line != 4 {
		t.Errorf("local review finding = %+v: a branch has no description to be about", local[0])
	}
}

func TestBodyFindingCommentRoundTrips(t *testing.T) {
	th := bodyThread()
	if !strings.Contains(th.Body, bodyFindingNote) {
		t.Errorf("comment does not say it is about the description:\n%s", th.Body)
	}
	f := FindingFromThread(th)
	if !isBodyFinding(f) || f.BodyHash != prBodyHash(bodyBefore) {
		t.Errorf("finding read back = %+v", f)
	}
	if prBodyHash(bodyBefore) != prBodyHash(strings.ReplaceAll(bodyBefore, "\n", "\r\n")+"\n") {
		t.Error("line endings and trailing blank space must not count as an edit")
	}
}

func TestKnownBodyFindingIsADuplicateOnAnyFile(t *testing.T) {
	known := []Finding{{ID: "unverified-claim", File: "a.go", Target: "body", Title: "Testing section holds a placeholder"}}
	again := []Finding{{ID: "unverified-claim", File: "b.go", Target: "body", Title: "Placeholder in Testing"}}
	if kept := FilterKnownDuplicates(again, known); len(kept) != 0 {
		t.Errorf("a re-raised body finding on another file was kept: %+v", kept)
	}
}

// A body edit must not drop a verdict Go carries forward: an acknowledged
// code finding stays acknowledged, so the edit cannot turn the status red.
func TestBodyEditKeepsAcknowledgedCodeFinding(t *testing.T) {
	acked := codeThread(authorReply, ThreadReply{Author: BotLogin, Body: "Acknowledged. <!-- codecanary:ack:acknowledged -->"})
	p := &limitPlatform{threads: []ReviewThread{acked}, scope: ScopeBody}
	models := runBodyReview(t, p, bodyAfter, false, resolvedByEdit)

	if n := len(models.callsTo("triage-model")); n != 0 {
		t.Errorf("triage calls = %d, want 0: no body thread, and the ack is carried forward without the model", n)
	}
	s := computeReviewSummary(p.publishThreads, p.publishFixed, nil)
	if s.Acknowledged != 1 || s.Blocking != 0 {
		t.Errorf("summary = %+v, want the code finding still acknowledged and nothing blocking", s)
	}
}

// GithubPlatform runs a body re-check as a reply-only run, so Publish never
// posts a review (and its baseline marker) for a head no review ran on.
func TestGithubBodyEditIsReplyOnly(t *testing.T) {
	path := t.TempDir() + "/event.json"
	if err := os.WriteFile(path, []byte(`{"action":"edited","changes":{"body":{"from":"x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_EVENT_PATH", path)
	t.Setenv("PATH", "") // any gh call fails the decision loudly

	g := &GithubPlatform{Repo: "owner/repo", PRNumber: 105}
	scope, err := g.SkipReview(&ReviewConfig{}, false)
	if err != nil || scope != ScopeBody {
		t.Fatalf("SkipReview = %v, %v; want ScopeBody", scope, err)
	}
	if !g.ReplyOnly || !g.bodyOnly {
		t.Error("a body re-check left GithubPlatform.ReplyOnly or bodyOnly false: Publish could mark an unreviewed head reviewed")
	}
}

// A reply-only run (a reply, or the body re-check after a body edit)
// reviewed no code, so it writes no fix outputs: a body edit is a
// pull_request_target event the workflow's fix job would otherwise run on.
func TestGithubReplyOnlyPublishStartsNoFix(t *testing.T) {
	out := t.TempDir() + "/output"
	if err := os.WriteFile(out, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_OUTPUT", out)
	t.Setenv("PATH", "") // no gh: the latest review can't be read, nothing is posted

	g := &GithubPlatform{Repo: "owner/repo", PRNumber: 105, ReplyOnly: true, FixOnCI: true}
	threads := []ReviewThread{bodyThread(), codeThread()}
	if err := g.Publish(&ReviewResult{SHA: "head"}, &PRData{}, threads, nil); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "findings=") || strings.Contains(string(data), "fix=") {
		t.Errorf("a reply-only run wrote the fix job's outputs:\n%s", data)
	}
}

// A body thread whose file left the PR is still about the body: it is judged
// by the body, with the bot's own replies told apart from the author's, and
// a verdict an earlier run recorded still stands.
func TestBodyThreadOnRemovedFile(t *testing.T) {
	ack := ThreadReply{Author: BotLogin, Body: "Acknowledged. <!-- codecanary:ack:acknowledged -->"}
	fixedByBot := ThreadReply{Author: BotLogin, Body: "Fixed. " + fixedMarker}
	pr := &PRData{Number: 105, Body: bodyAfter, Files: []string{"other.go"}}

	classify := func(th ReviewThread) TriagedThread {
		triaged := ClassifyThreads([]ReviewThread{th}, "", "", BotLogin, pr.Files, nil)
		applyBody(triaged, pr)
		return triaged[0]
	}

	got := classify(bodyThread(ack))
	if got.Class != TriagePreviouslyAcked || got.PriorAckReason != "acknowledged" {
		t.Errorf("acked body thread on a removed file: class %v, reason %q; want the ack carried forward", got.Class, got.PriorAckReason)
	}
	if got := classify(bodyThread(fixedByBot)); got.Class != TriagePreviouslyFixed {
		t.Errorf("body thread judged fixed on a removed file: class %v, want TriagePreviouslyFixed", got.Class)
	}
	// Only the bot replied (not an ack): the edit is re-checked as an edit,
	// not as an author reply.
	got = classify(bodyThread(ThreadReply{Author: BotLogin, Body: "Still open."}))
	if got.Class != TriageCodeChanged || got.BotLogin != BotLogin {
		t.Errorf("body thread with only a bot reply: class %v, bot %q; want an edit re-check that knows the bot", got.Class, got.BotLogin)
	}
	if p := buildBodyPrompt(got, nil); strings.Contains(p, "Still open.") {
		t.Errorf("the bot's own reply reached the evaluator as an author reply:\n%s", p)
	}
}

// Under review_on: ready a reply on an unreviewed head may post a review (no
// push review will), but a body re-check must not: that review would carry
// the head's baseline marker and later reviews would skip its code. It
// refreshes only the head's status. PATH is emptied so posting a review
// would fail the run.
func TestGithubBodyRecheckUnderReadyPostsOnlyTheStatus(t *testing.T) {
	t.Setenv("GITHUB_OUTPUT", "")
	t.Setenv("PATH", "")

	var posted []string
	g := &GithubPlatform{Repo: "owner/repo", PRNumber: 105, ReplyOnly: true, bodyOnly: true, reviewOn: ReviewOnReady}
	g.postStatus = func(sha, state, desc string) error {
		posted = append(posted, sha+" "+state+" "+desc)
		return nil
	}
	threads := []ReviewThread{bodyThread()}
	fixed := []fixedThread{{Index: 0, Reason: "code_change"}}
	if err := g.Publish(&ReviewResult{SHA: "head"}, &PRData{}, threads, fixed); err != nil {
		t.Fatalf("Publish tried to post a review for an unreviewed head: %v", err)
	}
	if want := "head success blocking: 0, non-blocking: 0"; len(posted) != 1 || posted[0] != want {
		t.Errorf("statuses = %q, want [%q]", posted, want)
	}
}
