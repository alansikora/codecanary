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

func TestLocalExecGuidance(t *testing.T) {
	want := `Optional: claude_review_exec lets the reviewer run commands (a test, a
  short script) to prove a finding, inside Claude Code's sandbox, in a
  throwaway clone of your change. It is off by default and works on local
  reviews only, from a config you trust: /home/u/.codecanary/repos/acme/widgets/config.yml
  or a file you pass with -c (never in the GitHub Action). The sandbox
  still lets commands read files that are not on its hidden list and reach
  the allowed package registries, so turn it on only for repositories whose
  authors you trust; first read
  https://github.com/alansikora/codecanary/blob/main/docs/configuration.md#running-commands-in-a-local-review`
	if got := LocalExecGuidance("/home/u/.codecanary/repos/acme/widgets/config.yml"); got != want {
		t.Errorf("LocalExecGuidance() =\n%s\nwant\n%s", got, want)
	}
}
