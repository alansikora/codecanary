package setup

import (
	"github.com/alansikora/codecanary/internal/credentials"
)

// ProviderGuidance returns human-readable guidance on where to get credentials for a provider.
func ProviderGuidance(provider string) string {
	switch provider {
	case "anthropic":
		return "Get your API key at console.anthropic.com"
	case "openai":
		return "Get your API key at platform.openai.com"
	case "grok":
		return "Get your API key at console.x.ai"
	case "openrouter":
		return "Get your API key at openrouter.ai"
	case "claude":
		return "CodeCanary will use your Claude CLI's authentication.\nMake sure you're logged in by running: claude"
	default:
		return ""
	}
}

// ProviderEnvVar returns the canonical name used for provider credentials — both as
// a local environment variable and as a GitHub Actions secret name.
func ProviderEnvVar() string {
	return credentials.EnvVar
}

// GitHubPermissionsGuidance returns an explanation of the GitHub Actions permissions.
func GitHubPermissionsGuidance() string {
	return `The workflow requires these GitHub Actions permissions:
  contents: read         — read repository code
  pull-requests: write   — post review comments on PRs
  id-token: write        — OIDC token for secure authentication`
}

// PublicRepoPolicyGuidance returns the extra step a public repository needs
// before the workflow can start: GitHub does not run pull_request_target
// workflows there until an Actions policy allows the event.
func PublicRepoPolicyGuidance() string {
	return `If this repository is public, allow the workflow's triggers first:
  GitHub restricts pull_request_target on public repositories by default.
  In the repository's Settings → Actions → Policies, add an active policy for
  .github/workflows/codecanary.yml that allows the pull_request_target and
  pull_request_review_comment events. Until then every run ends in a startup
  failure and no review is posted. Reopen a pull request (or push to it)
  afterwards to start its review.`
}

// telemetryOptOutMessage is the message shown on first run to inform about telemetry.
const telemetryOptOutMessage = "\nAnonymous telemetry is on. Opt out: CODECANARY_NO_TELEMETRY=1\n"
