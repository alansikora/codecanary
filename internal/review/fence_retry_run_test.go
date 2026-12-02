package review

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"testing"
)

// fenceFakeProvider is the provider name the fence-retry run tests register.
const fenceFakeProvider = "fenceretry-fake"

// fenceModel answers review calls from a script, one answer per call,
// and records each prompt it saw.
type fenceModel struct {
	mu      sync.Mutex
	answers []string
	prompts []string
}

func (m *fenceModel) Run(_ context.Context, prompt string, _ RunOpts) (*providerResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prompts = append(m.prompts, prompt)
	if len(m.answers) == 0 {
		return nil, errors.New("unexpected review call")
	}
	answer := m.answers[0]
	m.answers = m.answers[1:]
	return &providerResult{Text: answer, Usage: CallUsage{InputTokens: 100, OutputTokens: 10}}, nil
}

// runFirstReview runs a first review of a one-file PR with a review model
// that gives answers in order. It returns the model, the platform and
// Run's error.
func runFirstReview(t *testing.T, answers ...string) (*fenceModel, *limitPlatform, error) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	repo := gitRepo{t: t, dir: dir}
	repo.git("init", "-q")
	repo.git("config", "user.email", "test@example.com")
	repo.git("config", "user.name", "test")
	repo.write(limitFile, "line one\nline two\nconst held = await read().catch(() => null)\nline four\n")
	head := repo.commitAll("fix the read")
	t.Chdir(dir)
	t.Setenv("CODECANARY_NO_TELEMETRY", "1")
	t.Setenv("CODECANARY_PROVIDER_SECRET", "test")
	t.Setenv("GITHUB_OUTPUT", "")

	model := &fenceModel{answers: answers}
	providers[fenceFakeProvider] = ProviderFactory{
		New: func(*ModelConfig, []string) ModelProvider { return model },
	}
	t.Cleanup(func() { delete(providers, fenceFakeProvider) })

	p := &limitPlatform{
		cfg: &ReviewConfig{
			Provider:    fenceFakeProvider,
			ReviewModel: "review-model",
			TriageModel: "triage-model",
		},
		root: dir,
	}
	err := Run(RunOptions{
		Repo:     "owner/repo",
		PRNumber: 228,
		Post:     true,
		Platform: p,
		PR: &PRData{
			Number:  228,
			Files:   []string{limitFile},
			Diff:    limitFixDiff,
			HeadSHA: head,
		},
	})
	return model, p, err
}

const proseAnswer = "No findings. I traced each change in the diff and found nothing to report."

// A prose answer with no ```json fence is retried once with the fence
// instruction; a fenced answer on the retry completes the review.
func TestReviewRetriesAnAnswerWithoutAJSONFence(t *testing.T) {
	model, p, err := runFirstReview(t, proseAnswer, "```json\n[]\n```")
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(model.prompts) != 2 {
		t.Fatalf("review calls = %d, want 2 (the answer and one retry)", len(model.prompts))
	}
	if strings.Contains(model.prompts[0], fenceRetryInstruction) {
		t.Error("the first review prompt carries the retry instruction")
	}
	if model.prompts[1] != WithFenceRetry(model.prompts[0]) {
		t.Error("the retry prompt is not the review prompt with the retry instruction appended")
	}
	if p.published == nil {
		t.Fatal("the review was not published")
	}
	if len(p.published.Findings) != 0 {
		t.Errorf("findings = %+v, want none", p.published.Findings)
	}
	if p.published.Cost == nil || p.published.Cost.InputTokens != 200 {
		t.Errorf("cost = %+v, want both review calls' 200 input tokens tracked", p.published.Cost)
	}
}

// Prose on the retry too fails the run as before: prose is never read as
// zero findings, and there is no third call.
func TestReviewFailsWhenTheRetryHasNoJSONFence(t *testing.T) {
	model, p, err := runFirstReview(t, proseAnswer, proseAnswer)
	if err == nil || !errors.Is(err, ErrNoJSONFence) {
		t.Fatalf("Run = %v, want ErrNoJSONFence", err)
	}
	if len(model.prompts) != 2 {
		t.Errorf("review calls = %d, want 2", len(model.prompts))
	}
	if p.published != nil {
		t.Errorf("published %+v after two answers without a fence", p.published)
	}
}

// A fence whose JSON does not parse is not a missing fence: no retry.
func TestReviewDoesNotRetryABrokenJSONFence(t *testing.T) {
	model, _, err := runFirstReview(t, "```json\n[{\"id\": \n```")
	if err == nil || errors.Is(err, ErrNoJSONFence) {
		t.Fatalf("Run = %v, want a JSON parse error", err)
	}
	if len(model.prompts) != 1 {
		t.Errorf("review calls = %d, want 1", len(model.prompts))
	}
}
