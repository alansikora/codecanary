---
description: Map of internal/review — the review engine, its providers and platforms, the local flow and the CI fix
---

# internal/review

The rest of the repository is mapped in `project-structure.md`. Keep this file under 8 KB (`maxRuleBytes`).

```
internal/review/
runner.go            # Core review pipeline — single Run() entry point
config.go            # Config loading, validation, defaults
policy.go            # PR policy keys: tiers, intent, context_files, status_context
rulesource.go        # Rule sources (config, CLAUDE.md, Claude rules, context_files) — read from the base branch in GitHub mode
github_rules.go      # GitHub mode: copy rule sources out of the base commit's git objects
rules.go             # .claude/rules/*.md loading and size caps
# Provider layer (LLM abstraction)
provider.go          # ModelProvider interface + factory registry
provider_anthropic.go
provider_openai.go
provider_openrouter.go
provider_grok.go     # xAI Grok (OpenAI-compatible)
provider_claude.go   # Claude CLI wrapper (project-config isolation, opt-in confined reviewer tools)
provider_claude_exec.go # claude_review_exec: generated sandbox, env and deny rules for a reviewer that runs commands
provider_codex.go    # Codex CLI — fix-only (never reviews)
provider_compat.go   # Shared types for OpenAI-compatible APIs
provider_errors.go   # ProviderError + ErrorKind classification and hints
advisor.go           # Anthropic advisor tool (executor consults a stronger model)
pricing.go           # Token-based cost estimation
# Platform layer (environment abstraction)
platform.go          # ReviewPlatform interface
platform_github.go   # GitHub Actions implementation
platform_local.go    # Local CLI implementation
# Supporting modules
prompt.go            # Prompt building (review, incremental, per-thread)
findings.go          # Finding parsing, filtering, result structures
body.go              # Findings about the PR description, triaged against the current body
intent.go            # Intent review: the PR body's intent section, escaped and framed as untrusted data
incremental.go       # IncrementalDiff since the last reviewed SHA (both platforms)
coverage.go          # File contents fetch + ReviewCoverage (files not seen in full)
passes.go            # Local review of a large change in passes; partial-review exit
summary.go           # Review status block + commit status from findings
update_notice.go     # "Your workflow/binary is outdated" note on the bot's review
triage.go            # Thread classification + parallel LLM evaluation
formatter.go         # JSON/Markdown/Terminal output formatting
usage.go             # Token tracking, budget checking
github.go            # GitHub API calls (fetch threads, post reviews)
comments.go          # PR review comment fetch + finding marker parser + review-check watcher
precision.go         # Precision per rule from thread dispositions (pure counting + markdown/JSON)
precision_github.go  # GitHub reads for precision: repo review comments, thread states, rule ids
checks.go            # Required-check fetch/wait for `codecanary checks`
mode.go              # DetectMode() for `codecanary mode`
review_on.go         # review_on: ready skip logic
color.go             # ANSI color helpers (TTY-aware)
local.go             # Local diff & git operations
repo.go              # Git repo helpers shared across flows (repo root)
workspace.go         # Throwaway clone of the reviewed tree, for claude_review_exec
state.go             # Local state persistence
approval.go          # Local approval records (<state dir>/approvals/<tree>.json)
refuse.go            # Local refusals: stored in state, judged by triage as replies
# CI fix cycle (codecanary fix)
fix.go               # RunFix() + FixPlatform interface, loop limits
fix_prompt.go        # Fix prompt + disposition parsing (applied/refuted/skipped)
fix_git.go           # Fix-commit counting, commit, protected-path revert
fix_format.go        # fix.format_command on the fix's files, inside a bubblewrap sandbox
fix_github.go        # GithubPlatform's FixPlatform implementation (push with app token)
reply.go             # Review-thread replies (shared by `codecanary reply` and the fix)
resolve.go           # Resolving finding threads after a review (`codecanary resolve`; the review token can't)
docs.go              # Project doc discovery
imports.go           # `@path` import expansion for local reviews
prompt_golden_test.go # Renders corpus fixtures into prompts, diffs vs goldens
testdata/corpus/     # Frozen review inputs + prompt goldens + SIZES.txt (public PRs only)
```
