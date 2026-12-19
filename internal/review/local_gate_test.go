package review

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// ── Harness: a local review through LocalPlatform, with a fake model ──

const gateProvider = "gate-fake"

// gateModel answers review prompts with review(prompt) and triage prompts
// with triage(prompt), and records both.
type gateModel struct {
	mu      sync.Mutex
	reviews []string
	triages []string
	review  func(prompt string) (*providerResult, error)
	triage  func(prompt string) (*providerResult, error)
}

type gateRole struct {
	m      *gateModel
	review bool
}

func (r gateRole) Run(_ context.Context, prompt string, _ RunOpts) (*providerResult, error) {
	r.m.mu.Lock()
	if r.review {
		r.m.reviews = append(r.m.reviews, prompt)
	} else {
		r.m.triages = append(r.m.triages, prompt)
	}
	r.m.mu.Unlock()
	if r.review {
		return r.m.review(prompt)
	}
	if r.m.triage == nil {
		return &providerResult{Text: "```json\n{\"resolved\": false}\n```"}, nil
	}
	return r.m.triage(prompt)
}

// answer is a model answer holding text.
func answer(text string) (*providerResult, error) { return &providerResult{Text: text}, nil }

// noFindings is a review answer raising nothing.
func noFindings(string) (*providerResult, error) { return answer("```json\n[]\n```") }

// subtractBug raises one bug on the subtraction while the code has one.
func subtractBug(prompt string) (*providerResult, error) {
	if !strings.Contains(prompt, "a - b") {
		return noFindings(prompt)
	}
	return answer("```json\n[" + `{"id":"wrong-operator","file":"app.go","line":3,"severity":"bug","title":"Add subtracts","description":"Add returns a - b.","fix_ref":"local-9","actionable":true}` + "]\n```")
}

// gateConfig is the config of the gate repository.
const gateConfig = "provider: " + gateProvider + "\nreview_model: review-model\ntriage_model: triage-model\n"

// gateRepo is a repository with a main branch holding a correct Add and a
// feature branch, checked out, whose working tree changes it.
type gateRepo struct {
	t        *testing.T
	dir      string
	stateDir string
	model    *gateModel
}

func newGateRepo(t *testing.T, config string) *gateRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	r := &gateRepo{t: t, dir: t.TempDir(), stateDir: t.TempDir(), model: &gateModel{review: noFindings}}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODECANARY_NO_TELEMETRY", "1")
	t.Setenv("CODECANARY_PROVIDER_SECRET", "test")
	t.Setenv("GITHUB_OUTPUT", "")
	t.Setenv(StateDirEnvVar, "")
	t.Chdir(r.dir)
	r.git("init", "-q", "-b", "main")
	r.write("app.go", "package app\n\nfunc Add(a, b int) int { return a + b }\n")
	r.write(".codecanary/config.yml", config)
	r.git("add", "-A")
	r.git("commit", "-q", "-m", "base")
	r.git("checkout", "-q", "-b", "feature")

	providers[gateProvider] = ProviderFactory{
		New: func(mc *ModelConfig, _ []string) ModelProvider {
			return gateRole{m: r.model, review: mc.Model != "triage-model"}
		},
	}
	t.Cleanup(func() { delete(providers, gateProvider) })
	return r
}

func (r *gateRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *gateRepo) write(name, content string) {
	r.t.Helper()
	path := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// gateRun is one local review: what it printed and returned.
type gateRun struct {
	pr     *PRData
	stdout string
	stderr string
	err    error
	result ReviewResult   // stdout parsed
	keys   map[string]any // stdout parsed, untyped
}

// review runs a local review of the working tree against main, as
// `codecanary review -o json --state-dir <dir>` does.
func (r *gateRepo) review(mod func(*RunOptions)) gateRun {
	r.t.Helper()
	pr, err := FetchLocalDiff("main")
	if err != nil {
		r.t.Fatalf("FetchLocalDiff: %v", err)
	}
	store, err := NewStateStore(r.stateDir)
	if err != nil {
		r.t.Fatal(err)
	}
	opts := RunOptions{
		PR:         pr,
		ConfigPath: ".codecanary/config.yml",
		Version:    "test",
		MultiPass:  true,
		Platform:   &LocalPlatform{Branch: pr.HeadBranch, State: store, OutputFormat: "json", Version: "test"},
	}
	if mod != nil {
		mod(&opts)
	}
	run := gateRun{pr: pr}
	run.stdout, run.stderr, run.err = captureOutput(r.t, func() error { return Run(opts) })
	if !opts.DryRun {
		if err := json.Unmarshal([]byte(run.stdout), &run.result); err != nil {
			r.t.Fatalf("stdout is not one JSON document: %v\n%s\nstderr:\n%s", err, run.stdout, run.stderr)
		}
		_ = json.Unmarshal([]byte(run.stdout), &run.keys)
	}
	return run
}

// approvalFile is the approval record of tree in the repository's state dir.
func (r *gateRepo) approvalFile(tree string) string {
	return filepath.Join(r.stateDir, "approvals", tree+".json")
}

func (r *gateRepo) hasApproval(tree string) bool {
	_, err := os.Stat(r.approvalFile(tree))
	return err == nil
}

// plantBug changes Add to subtract, uncommitted. The new content has another
// size than the old: a same-size edit in the second of the commit can hide
// from the snapshot's copy of the index stat cache (reported separately).
func (r *gateRepo) plantBug() {
	r.write("app.go", "package app\n\nfunc Add(a, b int) int { return a - b } // sum\n")
}

// ── Item 9: the result is bound to what was reviewed ──

func TestLocalJSONSaysWhatWasReviewed(t *testing.T) {
	r := newGateRepo(t, gateConfig)
	r.model.review = subtractBug
	r.plantBug()
	run := r.review(nil)
	if run.err != nil {
		t.Fatalf("Run: %v\n%s", run.err, run.stderr)
	}
	res := run.result
	if res.Tree != run.pr.TreeSHA || res.Tree == "" {
		t.Errorf("tree = %q, want the snapshot %q", res.Tree, run.pr.TreeSHA)
	}
	if want := r.git("rev-parse", "main"); res.MergeBase != want {
		t.Errorf("merge_base = %q, want %q", res.MergeBase, want)
	}
	if res.BaseBranch != "main" {
		t.Errorf("base_branch = %q, want main", res.BaseBranch)
	}
	if res.Complete == nil || !*res.Complete {
		t.Errorf("complete = %v, want true", res.Complete)
	}
	if res.Approved == nil || *res.Approved {
		t.Errorf("approved = %v, want false (a bug is open)", res.Approved)
	}
	if _, ok := run.keys["unread"]; ok {
		t.Error("unread present although every file was read")
	}
	if len(res.Findings) != 1 {
		t.Fatalf("findings = %+v, want one", res.Findings)
	}
	// The model numbered it local-9; locally fix_refs are handed out in Go.
	if f := res.Findings[0]; f.ID != "wrong-operator" || f.Severity != "bug" || f.FixRef != "local-1" {
		t.Errorf("finding = %+v, want wrong-operator / bug / local-1", f)
	}
	if strings.Contains(run.stdout, "Not approved") {
		t.Error("the approval line went to stdout in JSON mode")
	}
	if r.hasApproval(res.Tree) {
		t.Error("an approval was recorded with a bug open")
	}
}

func TestPRResultJSONHasNoLocalKeys(t *testing.T) {
	out, err := FormatJSON(&ReviewResult{PRNumber: 7, Repo: "o/r", SHA: "abc", Findings: []Finding{{ID: "x", FixRef: "7-1"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"base_branch", "complete", "unread", "approved", "tree", "merge_base"} {
		if strings.Contains(out, `"`+key+`"`) {
			t.Errorf("PR JSON carries %q:\n%s", key, out)
		}
	}
}

func TestLocalCleanReviewRecordsTheApproval(t *testing.T) {
	r := newGateRepo(t, gateConfig)
	r.write("app.go", "package app\n\n// Add returns the sum.\nfunc Add(a, b int) int { return a + b }\n")
	run := r.review(nil)
	if run.err != nil {
		t.Fatalf("Run: %v\n%s", run.err, run.stderr)
	}
	if run.result.Approved == nil || !*run.result.Approved {
		t.Fatalf("approved = %v, want true\n%s", run.result.Approved, run.stderr)
	}
	tree := run.pr.TreeSHA
	path := r.approvalFile(tree)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("no approval record: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("record mode = %v, want 0600", fi.Mode().Perm())
	}
	if di, _ := os.Stat(filepath.Dir(path)); di.Mode().Perm() != 0o700 {
		t.Errorf("approvals dir mode = %v, want 0700", di.Mode().Perm())
	}
	store, _ := NewStateStore(r.stateDir)
	rec, err := store.LoadApproval(tree)
	if err != nil || rec == nil {
		t.Fatalf("LoadApproval: %v, %v", rec, err)
	}
	head := r.git("rev-parse", "HEAD")
	if rec.Tree != tree || rec.MergeBase != head || rec.BaseBranch != "main" || rec.HeadBranch != "feature" ||
		rec.Head != head || rec.Version != "test" || rec.ReviewModel != "review-model" || rec.ReviewedAt == "" || rec.IntentHash != "" {
		t.Errorf("record = %+v", rec)
	}
	if !strings.Contains(run.stderr, "Approved tree "+tree+"\n") {
		t.Errorf("stderr does not say the tree was approved:\n%s", run.stderr)
	}
}

func TestLocalApprovalRecordsTheTierAndIntent(t *testing.T) {
	r := newGateRepo(t, gateConfig+"default_tier: low\ntiers:\n  low: {}\n  high:\n    review_model: big-model\nintent:\n  enabled: true\n")
	r.write("app.go", "package app\n\n// Add returns the sum.\nfunc Add(a, b int) int { return a + b }\n")
	intent := "Document Add."
	run := r.review(func(o *RunOptions) { o.Tier = "high"; o.PR.LocalIntent = &intent })
	if run.err != nil || run.result.Approved == nil || !*run.result.Approved {
		t.Fatalf("Run: %v approved=%v\n%s", run.err, run.result.Approved, run.stderr)
	}
	store, _ := NewStateStore(r.stateDir)
	rec, _ := store.LoadApproval(run.pr.TreeSHA)
	want := ExtractIntent(run.pr, &ReviewConfig{Intent: &IntentConfig{Enabled: true}}).Hash()
	if rec == nil || rec.Tier != "high" || rec.ReviewModel != "big-model" || rec.IntentHash == "" || rec.IntentHash != want {
		t.Errorf("record = %+v, want tier high, model big-model, intent hash %q", rec, want)
	}
}

func TestLocalPartialReviewIsNeverAnApproval(t *testing.T) {
	for _, allow := range []bool{false, true} {
		r := newGateRepo(t, gateConfig)
		r.plantBug()
		// A truncated answer that cannot be read: the file was not reviewed.
		r.model.review = func(string) (*providerResult, error) {
			return &providerResult{Text: "cut off", Truncated: true}, nil
		}
		run := r.review(func(o *RunOptions) { o.AllowPartial = allow })
		var partial *PartialReviewError
		if allow != (run.err == nil) || !allow && !errors.As(run.err, &partial) {
			t.Errorf("allow-partial=%v: err = %v", allow, run.err)
		}
		res := run.result
		if res.Complete == nil || *res.Complete || res.Approved == nil || *res.Approved {
			t.Errorf("allow-partial=%v: complete = %v, approved = %v, want false, false", allow, res.Complete, res.Approved)
		}
		if want := []UnreadFile{{Path: "app.go", Reason: UnreadAnswerTruncated, Partial: true}}; len(res.Unread) != 1 || res.Unread[0] != want[0] {
			t.Errorf("allow-partial=%v: unread = %+v, want %+v", allow, res.Unread, want)
		}
		if r.hasApproval(run.pr.TreeSHA) {
			t.Errorf("allow-partial=%v: a partial review recorded an approval", allow)
		}
	}
}

func TestLocalUnreadListsPolicyFilesAsNotPartial(t *testing.T) {
	r := newGateRepo(t, gateConfig)
	r.write(".codecanary/review.yml", "ignore:\n  - \"*.lock\"\n")
	r.write("deps.lock", "pinned\n")
	run := r.review(nil)
	if run.err != nil {
		t.Fatalf("Run: %v", run.err)
	}
	want := UnreadFile{Path: "deps.lock", Reason: UnreadIgnored, Partial: false}
	if len(run.result.Unread) != 1 || run.result.Unread[0] != want {
		t.Errorf("unread = %+v, want [%+v]", run.result.Unread, want)
	}
	if run.result.Complete == nil || !*run.result.Complete || !*run.result.Approved {
		t.Errorf("complete = %v, approved = %v: an ignored file must not block", run.result.Complete, run.result.Approved)
	}
}

func TestLocalTreeChangedDuringTheReviewIsNotApproved(t *testing.T) {
	r := newGateRepo(t, gateConfig)
	r.write("app.go", "package app\n\n// Add returns the sum.\nfunc Add(a, b int) int { return a + b }\n")
	r.model.review = func(p string) (*providerResult, error) {
		r.write("app.go", "package app\n\nfunc Add(a, b int) int { return a * b }\n")
		return noFindings(p)
	}
	run := r.review(nil)
	var moved *TreeMovedError
	if !errors.As(run.err, &moved) {
		t.Fatalf("err = %v, want a TreeMovedError", run.err)
	}
	if run.result.Approved == nil || *run.result.Approved {
		t.Errorf("approved = %v, want false", run.result.Approved)
	}
	if r.hasApproval(run.pr.TreeSHA) {
		t.Error("an approval was recorded for a tree that moved during the review")
	}
	if !strings.Contains(run.stderr, "the working tree changed while the review ran (reviewed tree "+run.pr.TreeSHA+", now ") {
		t.Errorf("stderr does not say the tree moved:\n%s", run.stderr)
	}
	if isRunFailure(run.err) != true {
		t.Error("a moved tree must make the run fail")
	}
}

func TestLocalDryRunRecordsNothing(t *testing.T) {
	r := newGateRepo(t, gateConfig)
	r.write("app.go", "package app\n\n// Add returns the sum.\nfunc Add(a, b int) int { return a + b }\n")
	run := r.review(func(o *RunOptions) { o.DryRun = true })
	if run.err != nil {
		t.Fatalf("Run: %v", run.err)
	}
	if r.hasApproval(run.pr.TreeSHA) {
		t.Error("a dry run recorded an approval")
	}
}

func TestLocalLaterReviewOfTheSameTreeWithdrawsTheApproval(t *testing.T) {
	r := newGateRepo(t, gateConfig)
	r.plantBug()
	first := r.review(nil) // noFindings: approved
	if !r.hasApproval(first.pr.TreeSHA) {
		t.Fatalf("first review did not approve\n%s", first.stderr)
	}
	// The same tree, reviewed afresh by a model that sees the bug.
	if err := os.Remove(filepath.Join(r.stateDir, "feature.json")); err != nil {
		t.Fatal(err)
	}
	r.model.review = subtractBug
	second := r.review(nil)
	if second.pr.TreeSHA != first.pr.TreeSHA {
		t.Fatal("the tree changed between the reviews")
	}
	if r.hasApproval(first.pr.TreeSHA) {
		t.Error("the older approval stands after a review of the same tree found a bug")
	}
}

func TestLocalIntentGateWithdrawsTheApproval(t *testing.T) {
	r := newGateRepo(t, gateConfig+"intent:\n  enabled: true\n")
	r.write("app.go", "package app\n\n// Add returns the sum.\nfunc Add(a, b int) int { return a + b }\n")
	intent := "Document Add."
	first := r.review(func(o *RunOptions) { o.PR.LocalIntent = &intent })
	if !r.hasApproval(first.pr.TreeSHA) {
		t.Fatalf("not approved:\n%s", first.stderr)
	}
	// An intent file with nothing in it: the gate stops the run.
	pr, _ := FetchLocalDiff("main")
	empty := ""
	pr.LocalIntent = &empty
	store, _ := NewStateStore(r.stateDir)
	_, _, err := captureOutput(t, func() error {
		return Run(RunOptions{PR: pr, ConfigPath: ".codecanary/config.yml", MultiPass: true, Platform: &LocalPlatform{Branch: "feature", State: store}})
	})
	if err == nil {
		t.Fatal("a gated run exited 0")
	}
	if r.hasApproval(first.pr.TreeSHA) {
		t.Error("the approval stands after a run the intent gate stopped")
	}
}

// A file whose pass did not complete stays unread in the state, and the next
// round, with no code change, reads it again in full.
func TestLocalUnreadFileIsReadAgainNextRound(t *testing.T) {
	r := newGateRepo(t, gateConfig)
	r.plantBug()
	r.model.review = func(string) (*providerResult, error) {
		return &providerResult{Text: "cut off", Truncated: true}, nil
	}
	first := r.review(func(o *RunOptions) { o.AllowPartial = true })
	store, _ := NewStateStore(r.stateDir)
	state, _ := store.Load("feature")
	if state == nil || len(state.Unread) != 1 || state.Unread[0].Path != "app.go" || state.Unread[0].Reason != UnreadAnswerTruncated {
		t.Fatalf("state unread = %+v, want app.go answer_truncated", state)
	}

	// Still failing: the file stays unread, the round stays partial.
	r.model.reviews = nil
	again := r.review(func(o *RunOptions) { o.AllowPartial = true })
	if len(r.model.reviews) != 1 || !strings.Contains(r.model.reviews[0], "a - b") {
		t.Fatalf("second round review calls = %d, want one re-reading app.go", len(r.model.reviews))
	}
	if again.result.Complete == nil || *again.result.Complete {
		t.Errorf("second round complete = %v, want false", again.result.Complete)
	}

	// Answering now: the file is read whole, the round is complete.
	r.model.review = subtractBug
	r.model.reviews = nil
	third := r.review(nil)
	if third.err != nil {
		t.Fatalf("third round: %v\n%s", third.err, third.stderr)
	}
	if len(r.model.reviews) != 1 || !strings.Contains(r.model.reviews[0], "## Incremental Diff") || !strings.Contains(r.model.reviews[0], "a - b") {
		t.Fatalf("third round did not re-read app.go in an incremental prompt:\n%v", r.model.reviews)
	}
	if third.result.Complete == nil || !*third.result.Complete || len(third.result.Unread) != 0 {
		t.Errorf("third round complete = %v, unread = %+v", third.result.Complete, third.result.Unread)
	}
	if len(third.result.Findings) != 1 || third.result.Findings[0].FixRef != "local-1" {
		t.Errorf("third round findings = %+v, want the bug as local-1", third.result.Findings)
	}
	state, _ = store.Load("feature")
	if len(state.Unread) != 0 {
		t.Errorf("state unread = %+v after a whole read", state.Unread)
	}
	if first.pr.TreeSHA != third.pr.TreeSHA {
		t.Error("the tree changed between rounds")
	}
}

// fix_refs stay unique: a new finding never takes the number of one still
// open, even after an earlier one was resolved.
func TestLocalFixRefsStayUnique(t *testing.T) {
	findings := []Finding{{FixRef: "local-2"}, {FixRef: "local-7"}, {FixRef: "3-1"}}
	if got := highestFixRef(findings); got != 7 {
		t.Errorf("highestFixRef = %d, want 7", got)
	}
}

// A requeued path with two blocks in the increment (the branch's diff plus
// the working tree's) gets its whole change once, both of its blocks in it.
func TestRequeueUnreadPutsAWholeChangeInOnce(t *testing.T) {
	branch := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-one\n+two\n"
	tree := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-two\n+three\n"
	other := "diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -1 +1 @@\n-x\n+y\n"
	pr := &PRData{Files: []string{"a.go", "b.go"}, Diff: branch + other + tree}
	carried := []UnreadFile{{Path: "a.go", Reason: UnreadPassFailed, Partial: true}}

	got := requeueUnread(branch+other+tree, pr, carried)
	if n := strings.Count(got, branch); n != 1 {
		t.Errorf("the branch block is in the increment %d times, want 1:\n%s", n, got)
	}
	if n := strings.Count(got, tree); n != 1 {
		t.Errorf("the working-tree block is in the increment %d times, want 1:\n%s", n, got)
	}
	if n := strings.Count(got, other); n != 1 {
		t.Errorf("b.go is in the increment %d times, want 1", n)
	}
}

func TestLocalGateLineNamesTheRealReason(t *testing.T) {
	no, yes := false, true
	for want, r := range map[string]*ReviewResult{
		"Not approved: no snapshot of the working tree was taken": {Approved: &no, Complete: &yes, treeNote: "no snapshot of the working tree was taken"},
		"Not approved: open findings (blocking: 1, non-blocking: 0); the working tree changed while the review ran": {
			Approved: &no, Complete: &yes, treeNote: "the working tree changed while the review ran",
			Findings: []Finding{{Severity: "bug"}},
		},
	} {
		if got := localGateLine(r); got != want {
			t.Errorf("gate line = %q, want %q", got, want)
		}
	}
}
