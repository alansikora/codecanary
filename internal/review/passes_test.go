package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// newFileDiff is the git diff block that adds path with content.
func newFileDiff(path, content string) string {
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", path, path, path, len(lines))
	for _, l := range lines {
		b.WriteString("+" + l + "\n")
	}
	return b.String()
}

// passSource builds a promptSource of new files whose prompt lists the files
// and shows the diff, like the real builders.
func passSource(files map[string]string) *promptSource {
	src := &promptSource{Contents: map[string]string{}}
	for _, f := range sortedPaths(files) {
		src.Files = append(src.Files, f)
		src.Diff += newFileDiff(f, files[f])
		src.Contents[f] = files[f]
	}
	src.Build = func(files []string, diff string, contents map[string]string) string {
		pr := &PRData{HeadBranch: "feat", Files: files, Diff: diff, FileContents: contents}
		return BuildPrompt(pr, &ReviewConfig{}, 0, nil)
	}
	return src
}

func sortedPaths(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

// A change that fits one prompt is not split: the caller sends the prompt it
// already has.
func TestPlanPassesFitsInOnePrompt(t *testing.T) {
	src := passSource(map[string]string{"a.go": "one\n", "b.go": "two\n"})
	if got := planPasses(src, len(src.Diff), 1<<20); got != nil {
		t.Fatalf("planPasses = %d passes, want nil for a change that fits", len(got))
	}
}

// Many small files over max_diff_size are packed into passes that each fit
// both limits, in path order, every file in exactly one pass, the same plan
// every time.
func TestPlanPassesPacksSmallFilesWithinBounds(t *testing.T) {
	files := map[string]string{}
	for i := range 12 {
		dir := []string{"api", "cli", "web"}[i%3]
		files[fmt.Sprintf("%s/f%02d.go", dir, i)] = strings.Repeat(fmt.Sprintf("line %d\n", i), 5)
	}
	src := passSource(files)
	maxDiff, maxTotal := 400, 150
	passes := planPasses(src, maxDiff, maxTotal)
	if len(passes) < 2 {
		t.Fatalf("passes = %d, want several", len(passes))
	}
	var seen []string
	for i, p := range passes {
		if len(p.Diff) > maxDiff {
			t.Errorf("pass %d diff = %d bytes, over %d", i+1, len(p.Diff), maxDiff)
		}
		total := 0
		for _, c := range p.Contents {
			total += len(c)
		}
		if total > maxTotal {
			t.Errorf("pass %d contents = %d bytes, over %d", i+1, total, maxTotal)
		}
		if len(p.Truncated)+len(p.DiffOnly) > 0 {
			t.Errorf("pass %d trimmed %v / dropped contents of %v; every file fits on its own", i+1, p.Truncated, p.DiffOnly)
		}
		if !strings.Contains(p.Prompt, fmt.Sprintf("## Review Pass %d of %d\n", i+1, len(passes))) {
			t.Errorf("pass %d prompt has no pass note", i+1)
		}
		seen = append(seen, p.Files...)
	}
	if want := sortedPaths(files); !reflect.DeepEqual(seen, want) {
		t.Errorf("files across passes = %v, want each once in path order %v", seen, want)
	}
	if again := planPasses(src, maxDiff, maxTotal); !reflect.DeepEqual(again, passes) {
		t.Error("planPasses is not deterministic")
	}
}

// A file whose own diff is over max_diff_size gets a pass of its own with its
// diff trimmed; the other files are still read whole.
func TestPlanPassesTrimsOnlyAFileTooLargeAlone(t *testing.T) {
	src := passSource(map[string]string{
		"a.go":   "small\n",
		"big.go": strings.Repeat("a long line of generated code\n", 40),
		"c.go":   "small too\n",
	})
	passes := planPasses(src, 300, 1<<20)
	var trimmed []string
	for _, p := range passes {
		trimmed = append(trimmed, p.Truncated...)
		if len(p.Truncated) > 0 && !reflect.DeepEqual(p.Files, []string{"big.go"}) {
			t.Errorf("trimmed pass files = %v, want big.go alone", p.Files)
		}
	}
	if !reflect.DeepEqual(trimmed, []string{"big.go"}) {
		t.Errorf("trimmed = %v, want [big.go]", trimmed)
	}
}

// A change that is one file too large on its own cannot be split: the plan
// has one pass, its prompt is the plain prompt (no pass note claiming other
// passes), and the stderr line says it is reviewed in one prompt, trimmed.
func TestPlanPassesOneFileTooLargeIsOnePlainPrompt(t *testing.T) {
	src := passSource(map[string]string{"big.go": strings.Repeat("a long line of generated code\n", 40)})
	passes := planPasses(src, 300, 1<<20)
	if len(passes) != 1 {
		t.Fatalf("passes = %d, want 1", len(passes))
	}
	p := passes[0]
	if want := src.Build(p.Files, p.Diff, p.Contents); p.Prompt != want {
		t.Errorf("one-pass prompt is not the plain prompt:\n%s", p.Prompt)
	}
	if strings.Contains(p.Prompt, "## Review Pass") {
		t.Error("a one-pass prompt carries a pass note")
	}
	if !reflect.DeepEqual(p.Truncated, []string{"big.go"}) {
		t.Errorf("truncated = %v, want [big.go]", p.Truncated)
	}
	if got, want := planNote(passes, 300, 1<<20), "Change is over max_diff_size (300) or max_total_size (1048576) and cannot be split — reviewing it in one prompt, trimmed to fit, so partially\n"; got != want {
		t.Errorf("planNote = %q, want %q", got, want)
	}
	several := planPasses(passSource(smallFiles()), 250, 1<<20)
	if got, want := planNote(several, 250, 1<<20), fmt.Sprintf("Change is over max_diff_size (250) or max_total_size (1048576) — reviewing it in %d passes\n", len(several)); got != want {
		t.Errorf("planNote = %q, want %q", got, want)
	}
}

// Through Run, a one-file change too large on its own is one review call
// with no pass note, and the review is partial for the trimmed file.
func TestMultiPassOneFileTooLargeIsOneCall(t *testing.T) {
	r := newPassRun(t, map[string]string{"big.go": strings.Repeat("a long line of generated code\n", 40)}, answerEveryFile)
	r.cfg.MaxDiffSize = 300
	err := r.run()
	var partial *PartialReviewError
	if !errors.As(err, &partial) {
		t.Fatalf("Run = %v, want a PartialReviewError", err)
	}
	if want := []UnreadFile{{Path: "big.go", Reason: UnreadDiffTruncated, Partial: true}}; !reflect.DeepEqual(partial.Unread, want) {
		t.Errorf("unread = %+v, want %+v", partial.Unread, want)
	}
	if len(r.model.prompts) != 1 {
		t.Fatalf("review calls = %d, want 1", len(r.model.prompts))
	}
	if strings.Contains(r.model.prompts[0], "## Review Pass") {
		t.Error("the one review prompt carries a pass note")
	}
	if n := len(r.p.published.Findings); n != 1 {
		t.Errorf("findings = %d, want 1", n)
	}
}

// The pass note names at most maxPassNoteFiles other files and stays out of
// a prompt without passes.
func TestWithPassNoteCapsTheOtherFiles(t *testing.T) {
	var others []string
	for i := range maxPassNoteFiles + 3 {
		others = append(others, fmt.Sprintf("f%d.go", i))
	}
	base := BuildPrompt(&PRData{HeadBranch: "feat", Files: []string{"a.go"}, Diff: "d"}, &ReviewConfig{}, 0, nil)
	got := withPassNote(base, 2, 3, others)
	if !strings.Contains(got, "- … and 3 more\n\n## Output Format\n") {
		t.Errorf("pass note does not end with the cap line before the output format:\n%s", got)
	}
	if strings.Contains(base, "## Review Pass") {
		t.Error("a single-pass prompt carries a pass note")
	}
}

// ── Run-level tests: MultiPass reviews through the whole pipeline ──

const passFakeProvider = "passes-fake"

// passModel answers each review prompt with answer(prompt).
type passModel struct {
	mu      sync.Mutex
	prompts []string
	answer  func(prompt string) (*providerResult, error)
}

func (m *passModel) Run(_ context.Context, prompt string, _ RunOpts) (*providerResult, error) {
	m.mu.Lock()
	m.prompts = append(m.prompts, prompt)
	m.mu.Unlock()
	return m.answer(prompt)
}

// fileListRe matches one path of a prompt's file list.
var fileListRe = regexp.MustCompile("(?m)^- `([^`]+)`$")

// filesInPrompt returns the paths a prompt's "Files in This Diff" lists.
func filesInPrompt(prompt string) []string {
	start := strings.Index(prompt, "## Files in This Diff\n")
	if start < 0 {
		return nil
	}
	section, _, _ := strings.Cut(prompt[start:], "\n\n## ")
	var out []string
	for _, m := range fileListRe.FindAllStringSubmatch(section, -1) {
		out = append(out, m[1])
	}
	return out
}

// findingOn is a model answer raising one bug on line 1 of each file.
func findingOn(files ...string) string {
	var parts []string
	for _, f := range files {
		parts = append(parts, fmt.Sprintf(`{"id":"bug-in-%s","file":%q,"line":1,"severity":"bug","title":"Wrong line in %s","description":"d","fix_ref":"local-1","actionable":true}`, f, f, f))
	}
	return "```json\n[" + strings.Join(parts, ",") + "]\n```"
}

// passRun is a review run in a temporary repository holding files.
type passRun struct {
	opts  RunOptions
	cfg   *ReviewConfig
	model *passModel
	p     *limitPlatform
}

// newPassRun writes files to a fresh repository, commits them, and prepares a
// first review of them as new files.
func newPassRun(t *testing.T, files map[string]string, answer func(string) (*providerResult, error)) *passRun {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo := gitRepo{t: t, dir: dir}
	repo.git("init", "-q")
	repo.git("config", "user.email", "test@example.com")
	repo.git("config", "user.name", "test")
	var diff string
	var paths []string
	for _, f := range sortedPaths(files) {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o755); err != nil {
			t.Fatal(err)
		}
		repo.write(f, files[f])
		diff += newFileDiff(f, files[f])
		paths = append(paths, f)
	}
	head := repo.commitAll("change")
	t.Chdir(dir)
	t.Setenv("CODECANARY_NO_TELEMETRY", "1")
	t.Setenv("CODECANARY_PROVIDER_SECRET", "test")
	t.Setenv("GITHUB_OUTPUT", "")

	model := &passModel{answer: answer}
	providers[passFakeProvider] = ProviderFactory{
		New: func(*ModelConfig, []string) ModelProvider { return model },
	}
	t.Cleanup(func() { delete(providers, passFakeProvider) })

	cfg := &ReviewConfig{Provider: passFakeProvider, ReviewModel: "review-model", TriageModel: "triage-model"}
	p := &limitPlatform{cfg: cfg, root: dir}
	return &passRun{
		cfg:   cfg,
		model: model,
		p:     p,
		opts: RunOptions{
			MultiPass: true,
			Platform:  p,
			PR:        &PRData{HeadBranch: "feat", BaseBranch: "main", Files: paths, Diff: diff, HeadSHA: head},
		},
	}
}

func (r *passRun) run() error { return Run(r.opts) }

// answerEveryFile raises one finding on each file of the pass.
func answerEveryFile(prompt string) (*providerResult, error) {
	return &providerResult{Text: findingOn(filesInPrompt(prompt)...)}, nil
}

// smallFiles are six files that each fit max_diff_size but together do not.
func smallFiles() map[string]string {
	files := map[string]string{}
	for i := range 6 {
		files[fmt.Sprintf("pkg%d/f%d.go", i%2, i)] = fmt.Sprintf("value %d\n", i)
	}
	return files
}

// Many small files over max_diff_size: several passes, every file read, the
// findings of every pass merged with unique fix_refs, exit 0.
func TestMultiPassReadsEveryFileOfALargeChange(t *testing.T) {
	r := newPassRun(t, smallFiles(), answerEveryFile)
	r.cfg.MaxDiffSize = 250
	if err := r.run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(r.model.prompts) < 2 {
		t.Fatalf("review calls = %d, want one per pass (several)", len(r.model.prompts))
	}
	got := r.p.published
	if got == nil {
		t.Fatal("nothing published")
	}
	if len(got.Findings) != 6 {
		t.Fatalf("findings = %d, want one per file (6)", len(got.Findings))
	}
	refs := map[string]bool{}
	for i, f := range got.Findings {
		if want := fmt.Sprintf("local-%d", i+1); f.FixRef != want {
			t.Errorf("finding %d fix_ref = %q, want %q", i, f.FixRef, want)
		}
		refs[f.FixRef] = true
	}
	if len(refs) != 6 {
		t.Errorf("fix_refs not unique: %v", refs)
	}
	if got.Coverage.Partial() {
		t.Errorf("coverage = %+v, want nothing unread", got.Coverage)
	}
}

// One file whose own diff is over max_diff_size is trimmed: the review is
// published, then fails as partial, naming the file. --allow-partial accepts
// it.
func TestMultiPassFailsWhenOneFileCannotBeReadWhole(t *testing.T) {
	files := map[string]string{
		"big.go":   strings.Repeat("a long line of generated code\n", 40),
		"small.go": "small\n",
	}
	for _, allow := range []bool{false, true} {
		t.Run(fmt.Sprintf("allow-partial=%v", allow), func(t *testing.T) {
			r := newPassRun(t, files, answerEveryFile)
			r.cfg.MaxDiffSize = 300
			r.opts.AllowPartial = allow
			err := r.run()
			if r.p.published == nil {
				t.Fatal("a partial review must still be published")
			}
			if allow {
				if err != nil {
					t.Fatalf("Run with --allow-partial = %v, want nil", err)
				}
				return
			}
			var partial *PartialReviewError
			if !errors.As(err, &partial) {
				t.Fatalf("Run = %v, want a PartialReviewError", err)
			}
			if isRunFailure(err) {
				t.Error("a partial review is a finished review, not a run failure")
			}
			want := []UnreadFile{{Path: "big.go", Reason: UnreadDiffTruncated, Partial: true}}
			if !reflect.DeepEqual(partial.Unread, want) {
				t.Errorf("unread = %+v, want %+v", partial.Unread, want)
			}
			if got := err.Error(); got != "partial review: 1 file(s) not read in full (--allow-partial accepts a partial review)" {
				t.Errorf("error = %q", got)
			}
		})
	}
}

// A pass that fails leaves its files unread: the other passes' findings are
// kept, and the review ends partial.
func TestMultiPassFailedPassLeavesItsFilesUnread(t *testing.T) {
	r := newPassRun(t, smallFiles(), func(prompt string) (*providerResult, error) {
		if strings.Contains(prompt, "## Review Pass 2 of") {
			return nil, errors.New("provider down")
		}
		return answerEveryFile(prompt)
	})
	r.cfg.MaxDiffSize = 250
	err := r.run()
	var partial *PartialReviewError
	if !errors.As(err, &partial) {
		t.Fatalf("Run = %v, want a PartialReviewError", err)
	}
	pass2 := filesInPrompt(r.model.prompts[1])
	var want []UnreadFile
	for _, f := range pass2 {
		want = append(want, UnreadFile{Path: f, Reason: UnreadPassFailed, Partial: true})
	}
	if !reflect.DeepEqual(partial.Unread, want) {
		t.Errorf("unread = %+v, want pass 2's files %+v", partial.Unread, want)
	}
	if n := len(r.p.published.Findings); n != 6-len(pass2) {
		t.Errorf("findings = %d, want %d from the passes that ran", n, 6-len(pass2))
	}
}

// When every pass fails, the run fails as a single failed review call does.
func TestMultiPassEveryPassFailedIsARunFailure(t *testing.T) {
	r := newPassRun(t, smallFiles(), func(string) (*providerResult, error) {
		return nil, errors.New("provider down")
	})
	r.cfg.MaxDiffSize = 250
	err := r.run()
	if err == nil || err.Error() != "provider down" || !isRunFailure(err) {
		t.Fatalf("Run = %v, want the provider's error as a run failure", err)
	}
	if r.p.published != nil {
		t.Error("a review whose every pass failed was published")
	}
}

// The budget is checked before every pass: once spent, the remaining passes
// are skipped and their files are unread.
func TestMultiPassBudgetSpentMidwaySkipsTheRest(t *testing.T) {
	r := newPassRun(t, smallFiles(), func(prompt string) (*providerResult, error) {
		res, _ := answerEveryFile(prompt)
		res.Usage = CallUsage{CostUSD: 1}
		return res, nil
	})
	r.cfg.MaxDiffSize = 250
	r.cfg.MaxBudgetUSD = 0.5
	err := r.run()
	var partial *PartialReviewError
	if !errors.As(err, &partial) {
		t.Fatalf("Run = %v, want a PartialReviewError", err)
	}
	if len(r.model.prompts) != 1 {
		t.Fatalf("review calls = %d, want 1 (the budget is spent after it)", len(r.model.prompts))
	}
	read := filesInPrompt(r.model.prompts[0])
	if len(partial.Unread) != 6-len(read) {
		t.Errorf("unread = %+v, want the %d files of the skipped passes", partial.Unread, 6-len(read))
	}
	for _, u := range partial.Unread {
		if u.Reason != UnreadPassFailed {
			t.Errorf("unread %s reason = %q, want %q", u.Path, u.Reason, UnreadPassFailed)
		}
	}
}

// A truncated answer that cannot be parsed leaves the pass's files unread.
func TestMultiPassUnreadableTruncatedAnswerIsPartial(t *testing.T) {
	r := newPassRun(t, map[string]string{"a.go": "one\n"}, func(string) (*providerResult, error) {
		return &providerResult{Text: "```json\n[{\"id\": \"cut", Truncated: true}, nil
	})
	err := r.run()
	var partial *PartialReviewError
	if !errors.As(err, &partial) {
		t.Fatalf("Run = %v, want a PartialReviewError", err)
	}
	if want := []UnreadFile{{Path: "a.go", Reason: UnreadAnswerTruncated, Partial: true}}; !reflect.DeepEqual(partial.Unread, want) {
		t.Errorf("unread = %+v, want %+v", partial.Unread, want)
	}
}

// cutAfterFirst answers with a finding on the prompt's first file, then an
// answer cut off at the output limit mid-way through the next finding.
func cutAfterFirst(prompt string) (*providerResult, error) {
	first := filesInPrompt(prompt)[0]
	text := strings.TrimSuffix(findingOn(first), "]\n```") + `,{"id":"cut-off","file":"`
	return &providerResult{Text: text, Truncated: true}, nil
}

// A pass whose answer was cut short at the output limit keeps the findings
// salvaged from it, but its files count as not read whole: the review is
// partial (answer_truncated).
func TestMultiPassSalvagedTruncatedPassIsPartial(t *testing.T) {
	r := newPassRun(t, smallFiles(), func(prompt string) (*providerResult, error) {
		if strings.Contains(prompt, "## Review Pass 2 of") {
			return cutAfterFirst(prompt)
		}
		return answerEveryFile(prompt)
	})
	r.cfg.MaxDiffSize = 250
	err := r.run()
	var partial *PartialReviewError
	if !errors.As(err, &partial) {
		t.Fatalf("Run = %v, want a PartialReviewError", err)
	}
	pass2 := filesInPrompt(r.model.prompts[1])
	if len(pass2) < 2 {
		t.Fatalf("pass 2 files = %v, want several so some findings are lost", pass2)
	}
	var want []UnreadFile
	for _, f := range pass2 {
		want = append(want, UnreadFile{Path: f, Reason: UnreadAnswerTruncated, Partial: true})
	}
	if !reflect.DeepEqual(partial.Unread, want) {
		t.Errorf("unread = %+v, want pass 2's files %+v", partial.Unread, want)
	}
	var salvaged bool
	for _, f := range r.p.published.Findings {
		if f.File == pass2[0] {
			salvaged = true
		}
	}
	if n := len(r.p.published.Findings); n != 6-len(pass2)+1 || !salvaged {
		t.Errorf("findings = %d (salvaged from pass 2: %v), want %d with the salvaged one", n, salvaged, 6-len(pass2)+1)
	}
}

// A single-call local review whose answer was cut short keeps the salvaged
// findings and is partial too.
func TestMultiPassSalvagedTruncatedSingleCallIsPartial(t *testing.T) {
	r := newPassRun(t, map[string]string{"a.go": "one\n", "b.go": "two\n"}, cutAfterFirst)
	err := r.run()
	var partial *PartialReviewError
	if !errors.As(err, &partial) {
		t.Fatalf("Run = %v, want a PartialReviewError", err)
	}
	if len(r.model.prompts) != 1 {
		t.Fatalf("review calls = %d, want 1", len(r.model.prompts))
	}
	want := []UnreadFile{{Path: "a.go", Reason: UnreadAnswerTruncated, Partial: true}, {Path: "b.go", Reason: UnreadAnswerTruncated, Partial: true}}
	if !reflect.DeepEqual(partial.Unread, want) {
		t.Errorf("unread = %+v, want %+v", partial.Unread, want)
	}
	if got := r.p.published.Findings; len(got) != 1 || got[0].File != "a.go" {
		t.Errorf("findings = %+v, want the one salvaged on a.go", got)
	}
}

// A PR review ignores a cut-short answer as before: the salvaged findings
// are published, nothing is recorded as unread, no error.
func TestWithoutMultiPassTruncatedAnswerUnchanged(t *testing.T) {
	for name, answer := range map[string]func(string) (*providerResult, error){
		"salvaged": cutAfterFirst,
		"lost": func(string) (*providerResult, error) {
			return &providerResult{Text: "```json\n[{\"id\": \"cut", Truncated: true}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newPassRun(t, map[string]string{"a.go": "one\n", "b.go": "two\n"}, answer)
			r.opts.MultiPass = false
			r.opts.Repo, r.opts.PRNumber, r.opts.Post = "owner/repo", 7, true
			r.opts.PR.Number = 7
			if err := r.run(); err != nil {
				t.Fatalf("Run = %v, want nil", err)
			}
			if c := r.p.published.Coverage; c != nil {
				t.Errorf("coverage = %+v, want none", c)
			}
			want := 0
			if name == "salvaged" {
				want = 1
			}
			if n := len(r.p.published.Findings); n != want {
				t.Errorf("findings = %d, want %d", n, want)
			}
		})
	}
}

// --fail-on and a partial review both apply: both are in the error.
func TestMultiPassPartialAndFailOnAreBothVisible(t *testing.T) {
	files := map[string]string{
		"big.go":   strings.Repeat("a long line of generated code\n", 40),
		"small.go": "small\n",
	}
	r := newPassRun(t, files, answerEveryFile)
	r.cfg.MaxDiffSize = 300
	r.opts.FailOnSeverity = "bug"
	err := r.run()
	var partial *PartialReviewError
	var failOn *FailOnSeverityError
	if !errors.As(err, &partial) || !errors.As(err, &failOn) {
		t.Fatalf("Run = %v, want both a PartialReviewError and a FailOnSeverityError", err)
	}
	if isRunFailure(err) {
		t.Error("--fail-on with a partial review is a finished review, not a run failure")
	}
}

// Without MultiPass (a PR review) nothing changes: one call, today's trimmed
// prompt with no pass note, no partial error.
func TestWithoutMultiPassOneTrimmedPrompt(t *testing.T) {
	r := newPassRun(t, smallFiles(), answerEveryFile)
	r.cfg.MaxDiffSize = 250
	r.opts.MultiPass = false
	r.opts.Repo, r.opts.PRNumber, r.opts.Post = "owner/repo", 7, true
	r.opts.PR.Number = 7
	want := *r.opts.PR
	if err := r.run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(r.model.prompts) != 1 {
		t.Fatalf("review calls = %d, want 1", len(r.model.prompts))
	}
	scopePRForPrompt(&want, FetchFileContents(want.Files, nil, r.cfg.EffectiveMaxFileSize(), r.cfg.EffectiveMaxTotalSize()), 250)
	if expected := BuildPrompt(&want, r.cfg, 0, nil); r.model.prompts[0] != expected {
		t.Error("the review prompt is not today's single trimmed prompt")
	}
	if c := r.p.published.Coverage; c == nil || len(c.TruncatedDiff) == 0 || len(c.PassFailed) != 0 {
		t.Errorf("coverage = %+v, want the trimmed files and no failed pass", c)
	}
}

// Unread gives each file one reason; ignored, binary and symlinked files do
// not make a review partial.
func TestCoverageUnreadAndPartial(t *testing.T) {
	c := &ReviewCoverage{
		DiffOnly:      []string{"huge.go", "link", "cut.go"},
		TruncatedDiff: []string{"cut.go"},
		Excluded:      []string{"go.sum", "logo.png"},
		PassFailed:    []string{"lost.go"},
		binary:        []string{"logo.png"},
		symlinks:      []string{"link"},
	}
	want := []UnreadFile{
		{"cut.go", UnreadDiffTruncated, true},
		{"go.sum", UnreadIgnored, false},
		{"huge.go", UnreadContentsTooLarge, true},
		{"logo.png", UnreadBinary, false},
		{"lost.go", UnreadPassFailed, true},
	}
	if got := c.Unread(); !reflect.DeepEqual(got, want) {
		t.Errorf("Unread = %+v, want %+v", got, want)
	}
	if !c.Partial() {
		t.Error("Partial = false, want true")
	}
	policyOnly := &ReviewCoverage{Excluded: []string{"go.sum", "logo.png"}, DiffOnly: []string{"link"}, binary: []string{"logo.png"}, symlinks: []string{"link"}}
	if policyOnly.Partial() {
		t.Error("ignored, binary and symlinked files made the review partial")
	}
	var none *ReviewCoverage
	if none.Partial() || none.Unread() != nil {
		t.Error("nil coverage is not complete")
	}
}

// The incremental round splits an oversize incremental diff the same way.
func TestMultiPassSplitsTheIncrementalRound(t *testing.T) {
	r := newPassRun(t, smallFiles(), answerEveryFile)
	r.cfg.MaxDiffSize = 250
	r.p.previousSHA = "reviewed-before"
	r.p.incDiff = r.opts.PR.Diff
	if err := r.run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(r.model.prompts) < 2 {
		t.Fatalf("review calls = %d, want several passes", len(r.model.prompts))
	}
	for i, p := range r.model.prompts {
		if !strings.Contains(p, "## Incremental Diff\n") || !strings.Contains(p, fmt.Sprintf("## Review Pass %d of %d\n", i+1, len(r.model.prompts))) {
			t.Errorf("prompt %d is not an incremental pass prompt", i+1)
		}
	}
	got := r.p.published.Findings
	if len(got) != 6 {
		t.Fatalf("findings = %d, want 6", len(got))
	}
	for _, f := range got {
		if f.Status != "new" {
			t.Errorf("finding %s status = %q, want new", f.FixRef, f.Status)
		}
	}
}

// A file that is itself a symlink is read whole (its diff is the link
// target); a file under a symlinked directory leaving the repository has its
// contents refused and is listed as unreadable_link. Neither makes a review
// partial, and the JSON coverage keeps today's keys and contents.
func TestCoverageSymlinkAndSymlinkedParent(t *testing.T) {
	files := map[string]string{"a.go": "package a\n"}
	r := newPassRun(t, files, answerEveryFile)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.go"), []byte("package secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, "ext"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.go", "link.go"); err != nil {
		t.Fatal(err)
	}
	r.opts.PR.Files = append(r.opts.PR.Files, "ext/secret.go", "link.go")
	r.opts.PR.Diff += newFileDiff("ext/secret.go", "package secret\n") + newFileDiff("link.go", "a.go")
	if err := r.run(); err != nil {
		t.Fatalf("Run = %v, want nil: a link refused for safety does not make a review partial", err)
	}
	c := r.p.published.Coverage
	if want := []UnreadFile{{Path: "ext/secret.go", Reason: UnreadUnreadableLink}}; !reflect.DeepEqual(c.Unread(), want) {
		t.Errorf("Unread = %+v, want %+v", c.Unread(), want)
	}
	if c.Partial() {
		t.Error("Partial = true, want false")
	}
	got, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"diff_only":["ext/secret.go","link.go"]}`; string(got) != want {
		t.Errorf("coverage JSON = %s, want %s", got, want)
	}
}

// Blocks with no ---/+++ lines (a pure rename, a mode-only change, an empty
// new file) are packed under their own path, so across several passes every
// block of the change is in exactly one pass prompt. A path with two blocks
// (the branch's diff and the working tree's) keeps both.
func TestPlanPassesKeepsHeaderlessBlocks(t *testing.T) {
	rename := "diff --git a/old name.go b/new name.go\nsimilarity index 100%\nrename from old name.go\nrename to new name.go\n"
	mode := "diff --git a/run.sh b/run.sh\nold mode 100644\nnew mode 100755\n"
	empty := "diff --git a/empty.txt b/empty.txt\nnew file mode 100644\nindex 0000000..e69de29\n"
	src := passSource(smallFiles())
	worktree := strings.Replace(newFileDiff("pkg0/f0.go", "value 0\n"), "new file mode 100644\n--- /dev/null\n+++ b/pkg0/f0.go\n@@ -0,0 +1,1 @@\n+value 0", "--- a/pkg0/f0.go\n+++ b/pkg0/f0.go\n@@ -1 +1 @@\n-value 0\n+value zero", 1)
	src.Diff += rename + mode + empty + worktree
	src.Files = FilesFromDiff(src.Diff)
	if slices.Contains(src.Files, "run.sh") || slices.Contains(src.Files, "new name.go") || slices.Contains(src.Files, "empty.txt") {
		t.Fatalf("FilesFromDiff = %v: the test assumes it lists no header-less block", src.Files)
	}
	src.Files = append(src.Files, "run.sh") // listed, as a PR's file list would

	passes := planPasses(src, 250, 1<<20)
	if len(passes) < 3 {
		t.Fatalf("passes = %d, want several", len(passes))
	}
	_, blocks := splitDiffBlocks(src.Diff)
	for _, b := range blocks {
		n := 0
		for _, p := range passes {
			n += strings.Count(p.Prompt, b)
		}
		if n != 1 {
			t.Errorf("block %q is in %d pass prompts, want 1", strings.SplitN(b, "\n", 2)[0], n)
		}
	}
	for _, p := range passes {
		if len(p.Files) == 0 {
			t.Errorf("a pass has no listed file; its diff:\n%s", p.Diff)
		}
		if slices.Contains(p.Files, "run.sh") != strings.Contains(p.Diff, mode) {
			t.Errorf("pass files %v and its diff disagree on run.sh", p.Files)
		}
		for _, f := range p.Files {
			if f == "new name.go" || f == "empty.txt" {
				t.Errorf("pass lists %s, which the change's file list does not", f)
			}
		}
	}
}

// passBlockPath falls back to the header only for a block with no ---/+++
// lines; diffBlockPath (and so capDiff, a PR review's trim) is unchanged.
func TestPassBlockPath(t *testing.T) {
	for block, want := range map[string]string{
		newFileDiff("a b/c.go", "x\n"): "a b/c.go",
		"diff --git a/x.go b/x.go\ndeleted file mode 100644\n--- a/x.go\n+++ /dev/null\n": "x.go",
		"diff --git a/old.go b/new.go\nrename from old.go\nrename to new.go\n":            "new.go",
		"diff --git a/a.go b/b.go\ncopy from a.go\ncopy to b.go\n":                        "b.go",
		"diff --git a/run.sh b/run.sh\nold mode 100644\nnew mode 100755\n":                "run.sh",
		"diff --git a/x b/y b/x b/y\nnew file mode 100644\n":                              "x b/y",
	} {
		if got := passBlockPath(block); got != want {
			t.Errorf("passBlockPath(%q) = %q, want %q", block, got, want)
		}
	}
	if got := diffBlockPath("diff --git a/run.sh b/run.sh\nold mode 100644\nnew mode 100755\n"); got != "" {
		t.Errorf("diffBlockPath of a header-less block = %q, want \"\" (unchanged for capDiff)", got)
	}
}
