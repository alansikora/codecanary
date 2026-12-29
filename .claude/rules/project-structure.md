---
description: Map of the repository — where each command, pipeline stage, provider and platform lives
---

# Project structure

Keep this file under 8 KB (`maxRuleBytes`, `internal/review/rules.go`). CodeCanary truncates rule files past that point. If it grows close to the limit, split it by area into separate rule files. `internal/review/` has its own map in `review-package.md`.

```
cmd/
  review/          # Main binary — review CLI + setup wizard
    main.go        # Entry point
    cli/           # Cobra commands
      root.go      # Root "codecanary" command
      review.go    # codecanary review <pr>
      findings.go  # codecanary findings <pr> — fetch bot findings for the review skill
      reply.go     # codecanary reply --url <comment-url> --body <text> — post a reply on a review thread
      resolve.go   # codecanary resolve <pr> --threads <ids> — action step: resolve the threads a review settled
      fix.go       # codecanary fix <pr> — CI fix cycle (workflow fix job; fix.enabled)
      checks.go    # codecanary checks <pr> — a PR's required checks other than CodeCanary's own
      mode.go      # codecanary mode — detect which loop the codecanary-fix skill runs (JSON is load-bearing)
      signoff.go   # codecanary signoff — post the commit status from the latest local review
      approved.go  # codecanary approved [tree-ish] — offline: did a local review approve this tree?
      refuse.go    # codecanary refuse <finding> --reason — refuse a local finding
      costs.go     # codecanary costs — usage summary from a review run
      precision.go # codecanary review precision — each rule's precision from the bot's review threads (reads GitHub only)
      upgrade.go   # codecanary upgrade — self-update, then offer a skill refresh
      install_skill.go # codecanary install-skill — write embedded Claude skill to disk
      setup.go     # codecanary setup [local|github]
      auth.go      # codecanary auth [status|delete]
  evalsnap/        # Dev tool — freeze a PR's review inputs into a corpus fixture
    main.go        # NOT part of the codecanary binary
internal/
  review/          # The review engine, providers, platforms, local flow and CI fix (map: review-package.md)
  credentials/     # Credential storage (keychain with file fallback)
    keyring.go     # Store/Retrieve/Delete — keychain first, ~/.codecanary/credentials.json fallback
  evalcorpus/      # Frozen review inputs — fixture format + load/save (dev tooling)
    corpus.go      # Fixture type, Dir/Load/Save/List
  skills/          # Claude Code skills embedded in the binary via //go:embed
    skills.go      # Exports CodecanaryFix() returning the skill body
    codecanary-fix/SKILL.md  # Canonical skill source (duplicated at .claude/skills/codecanary-fix/SKILL.md; parity enforced by skills_test.go)
  setup/           # Setup wizard logic (huh forms)
    forms.go       # Shared huh form components
    validate.go    # API key validation via test calls
    guidance.go    # Token/permissions guidance text
    workflow.go    # GitHub Actions workflow template
    local.go       # RunLocal() — local setup flow
    github.go      # RunGitHub() — GitHub Actions setup flow
  auth/            # OAuth PKCE flow, GitHub App installation
  selfupdate/      # Binary self-update (`codecanary upgrade`)
  telemetry/       # Anonymous usage reporting client (ingest side is telemetry/worker/)
telemetry/         # Telemetry domain (anonymous usage analytics)
  worker/          # Cloudflare Worker — telemetry ingestion (TypeScript)
  dashboard/       # Cloudflare Pages — internal analytics dashboard (vanilla JS + Chart.js)
oidc/              # OIDC domain
  worker/          # Cloudflare Worker — OIDC token exchange proxy (TypeScript)
scripts/
  e2e-local-gate.sh  # End to end: the local review as a pre-push gate (real model, run by hand)
  e2e-local-exec.sh  # End to end: claude_review_exec (real model and sandbox, run by hand)
  e2e-common.sh      # Shared prologue of the e2e scripts
action.yml         # GitHub Action definition (composite action)
install.sh         # Downloads and installs codecanary binary permanently
.claude/
  skills/
    codecanary-fix/ # Claude Code skill — drives review→fix→push loop using `codecanary findings` + `codecanary reply`
```
