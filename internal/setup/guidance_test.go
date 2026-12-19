package setup

import "testing"

func TestPublicRepoPolicyGuidance(t *testing.T) {
	want := `If this repository is public, allow the workflow's triggers first:
  GitHub restricts pull_request_target on public repositories by default.
  In the repository's Settings → Actions → Policies, add an active policy for
  .github/workflows/codecanary.yml that allows the pull_request_target and
  pull_request_review_comment events. Until then every run ends in a startup
  failure and no review is posted. Reopen a pull request (or push to it)
  afterwards to start its review.`
	if got := PublicRepoPolicyGuidance(); got != want {
		t.Errorf("PublicRepoPolicyGuidance() =\n%s\nwant\n%s", got, want)
	}
}
