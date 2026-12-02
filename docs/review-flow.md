# Review Flow

How CodeCanary reviews a pull request, step by step.

## Overview

The review pipeline has two modes of operation:

- **First review**: Reviews the full PR diff against the base branch.
- **Incremental review**: Re-evaluates previous findings and reviews only new changes since the last review.

Both modes run through the same `Run()` function in `runner.go`. The pipeline is platform-agnostic -- GitHub and local modes differ only in which `ReviewPlatform` adapter is injected.

## Platforms

Two platforms, routed strictly by `--post`:

| Context | Platform | How it runs | State storage | Output |
|---------|----------|-------------|---------------|--------|
| **GitHub PR** | `GithubPlatform` | `codecanary review --post` (locally or in CI) | PR review threads via API | Posts review comments on the PR |
| **Local** | `LocalPlatform` | `codecanary review` (with or without a PR for the branch) | `~/.codecanary/repos/<owner>/<repo>/state/<branch>.json` | Prints to terminal |

`codecanary review` without `--post` is always local — even if the branch has an open PR. "Local is local": the branch diff (including uncommitted changes) is reviewed against the default base, and previous findings come from the repo-scoped state file. There is no hybrid mode that reads GitHub but writes local state. Two consecutive local runs go incremental off the saved state (locked in by `TestLocalPlatformIncrementalHandoff` in `state_test.go`).

State files are keyed by `owner/repo/branch` so the same branch name across different repos (e.g. `main` in repo A vs. repo B) no longer collides. When the git remote can't be resolved (detached worktree, no remote), state falls back to the legacy `~/.codecanary/state/<branch>.json` path. On first save after the upgrade, any existing legacy file is read once, migrated to the repo-scoped path, and the legacy copy is removed — transparent to the operator.

## Pipeline Steps

### 0. Rules, tier and skip check

After fetching the PR (step 1), `Run()` settles what this run does before any model call.

**Rules** (`ReviewPlatform.LoadRules`, returning `RuleSources`). Locally the config is found as usual and every rule source is read from the working tree. On GitHub, every rule source — `.codecanary/config.yml`, `review.yml`, `review.local.yml`, legacy `.codecanary.yml`, every `CLAUDE.md`, `.claude/rules/*.md`, and the files `context_files` lists — is read from the PR's **base commit** (`baseRefOid`), never its head, for same-repo and fork PRs alike (`github_rules.go`). The base commit is fetched if the shallow checkout lacks it (retrying with `GH_TOKEN` as an HTTP header passed through `GIT_CONFIG_*` env vars, for fork checkouts without credentials), the rule-source paths are listed with `git ls-tree`, and their contents are copied out of git objects with `git cat-file --batch --follow-symlinks` into a temporary directory. Links inside the tree are followed (`CLAUDE.md -> AGENTS.md`); links leaving the tree, missing paths and non-files are skipped. The config is then loaded from that copy with `loadConfig(path, walkRepo=false)`, so a policy file missing on the base is never picked up from the checkout. Changed files are still read from the checkout — only the rules come from the base. A PR that edits a rule source gets a non-blocking note on its review (`ReviewResult.RulesChanged`, `renderRulesChangedNote`); the edit takes effect once it merges. `LoadRules` also sets the platform's status name, `FixOnCI` and `ResolveAcceptedReplies` from the base config, so a PR cannot turn the CI fix on for itself.

**Tier** (`ReviewConfig.ResolveTier`, `policy.go`). With `tiers:` configured, the PR's labels pick a tier: exactly one configured tier label selects it; none or more than one selects `default_tier`. A tier with `review: false` ends the run with a `success` status `skipped: <tier>` (e.g. `skipped: tier low`) and posts nothing else. A tier's `review_model` replaces `review_model` for this run; the tier and model are shown in the review's cost line. A tier's `context_files` are added to the context files the changed paths select (`ContextFilesFor`), for every PR in the tier; `AllContextFiles` includes them, so GitHub mode copies them from the base commit and `changedRuleFiles` flags a PR that edits one.

**Skip check.** `Run()` then asks the platform whether this run should review at all (`ReviewPlatform.SkipReview`). Locally the answer is always no. The answer is a `ReviewScope`: full, skip, or body. On GitHub, events that change no code are decided by `metadataEventScope`. A `labeled`/`unlabeled` event reviews only for a configured tier label on a head with no review yet (no baseline marker for it): a PR relabeled from a skipped tier. Any other label is skipped, and a tier change on a reviewed head applies from the next push. An `edited` event that leaves the body alone (a title edit) is skipped. A body edit on an unreviewed head under `intent:` reviews it in full (a PR whose missing intent section was fixed). Any other body edit is `ScopeBody`: the run becomes reply-only with `opts.BodyOnly`, and `GithubPlatform` also sets its own `ReplyOnly`, so `Publish` never posts a review (and baseline marker) for a head no review ran on. After triage, `keepBodyThreadsOnly` skips every thread that does not depend on the body and would need the model. Verdicts Go settles without the model (a previous ack or fix, a file removed from the PR) are kept, so the published status still counts them. Only body findings and `intent-*` threads are re-checked on the triage model (see **Body findings** in step 5). No review model call, no new finding. Before this, a body fix on a reviewed head waited for the next push, which re-checked a body finding against code and never resolved it. Then `review_on: ready` skips a push (`synchronize` event) to a PR that is already ready; reply-only runs are never skipped. A skipped push still gets a `CodeCanary / review` commit status on its HEAD, because statuses are keyed by commit and a required check would otherwise block the PR. The status comes from the open threads without a model call: `failure` while a blocking thread (warning or above) is open and not acknowledged, `success` otherwise. The description ends with "push not reviewed (review_on: ready)".

**Round limit** (`ReviewPlatform.AtRoundLimit`). With the tier's `max_rounds` above 0 (and not a dry run), the platform counts the heads other than the current one that carry a CodeCanary review baseline marker in a review the bot wrote (`FetchReviewedSHAs`, `roundsBefore`; reviews come from `fetchBotReviews`, so a marker in someone else's review cannot use up the rounds). Below the limit the run continues. At it, the PR gets a notice once per limit value (`roundLimitNoticeKey`), and the run, push or reply alike, becomes a reply-only run (`opts.ReplyOnly`) with `roundLimit` set: it skips the intent gate, triages the open threads against the incremental diff since the last reviewed head (the triage model judges fixes and replies, as in step 5; that baseline does not move past the limit, so once a later head was pushed the activity diff is never empty and every open thread is evaluated on each run, up to two calls each with the widened-scope fallback), never calls the review model, and raises no new findings. The result carries `RoundLimit`, and `GithubPlatform.Publish` (`publishRoundLimit`) posts only the head's status: `computeReviewSummary` over the threads and this run's resolutions (`roundLimitStatus`, plus "review limit reached (N rounds)"). It posts no review, so the head stays unreviewed (no round used, the baseline stays the last reviewed head), and writes no `findings` output, so the fix job does not run; deferred thread resolutions go to the resolve step as usual. With no open threads the head passes, unless the previous review could not be read (no baseline SHA): that is a run error (`publishRoundLimitWithNothingOpen`), never a guessed result, as is failing to count the reviews. The current head counts as within its round when it already has a review, so replies on the last reviewed head are triaged as a normal reply run. Locally the limit is never reached.

**Intent gate.** With `intent.enabled`, a PR whose body has no `## Intent` section (or an empty one) is not reviewed: `PublishGate` posts one top-level review listing the blocker (once per head) and sets the status to `failure` (`blocking: 1, non-blocking: 0`). That review carries no baseline marker, so the head stays unreviewed and the next run — a push, or the `edited` event when the body is fixed — reviews it in full. Local reviews (no PR body) skip intent review.

**Run status.** From here a review run (not reply-only, not dry-run) owns its head's status: it sets `pending` ("review running"), and if it fails before publishing, `error` with a one-line description that names the kind (`config error:`, `timeout:`, `provider error:`, `review failed:`; `errorStatusDescription`). A `--fail-on` exit is not an error. A config that fails to load is reported the same way.

### 1. Fetch PR data

**GitHub PR** (`--post`): Fetches PR metadata (title, body, author, branches, base and head SHAs, labels) via `gh pr view`, the changed-file list via the paginated files API (`gh api --paginate repos/{repo}/pulls/{n}/files`; `gh pr view --json files` stops at 100 files), and the diff via `gh pr diff`. When GitHub refuses the diff (HTTP 406: over 300 files or about 20,000 lines), `FetchPR` returns a `DiffTooLargeError` that names the file count and asks for smaller PRs.

**Local**: Detects the default branch (`main`, falling back to `master`, or the explicit `--base`) and computes diff from merge-base to HEAD via `git diff $(git merge-base HEAD <default-branch>)..HEAD`. Uncommitted working-tree changes scoped to the branch files are appended to the incremental diff on subsequent runs. Uses current branch name as the title and `git config user.name` as the author.

If the PR is a setup PR (only adds workflow files with no real code changes), the review is skipped with an informational comment.

### 2. Prepare review context

`prepareReview()` loads everything the review needs:

- **Config**: Loaded in step 0 from `RuleSources` (provider, models, budgets, timeouts). If a `review.yml` exists alongside it, its rules/context/ignore fields override the config. If a `review.local.yml` also exists, its fields are appended (not replaced) on top of `review.yml`.
- **Project docs**: Discovers CLAUDE.md files at the repo root and in every ancestor directory of a changed PR file. Skips `vendor/`, `node_modules/`, hidden dirs, and other build artifacts. Up to 10 files, 16 KB each, 48 KB total. Monorepos commonly keep per-app conventions (e.g. `apps/exchange-api/CLAUDE.md`) — those load automatically when a PR touches files under that directory, so the reviewer sees the conventions specific to the code being changed rather than only the repo-root overview.
- **Context files**: `context_files` entries whose `paths` match a changed file add their `files` to the project docs (`readContextFiles`), cut to `max_file_size` each. A listed file that does not exist is a config error (status `error`), not a skip. All rule sources are read from `RuleSources.Root`.
- **Path-scoped rules**: Discovers Claude Code rule files under `.claude/rules/*.md`. Each may carry YAML frontmatter (`description`, `paths`); a rule is included only when a changed file matches one of its `paths` globs (no `paths` = always included), reusing the same full-path matcher (`matchesAny`) as `review.yml` rule scoping. Rules have their own byte budget (8KB per file, 32KB total) separate from the CLAUDE.md caps, and merge into the same project-docs context. Rule files are read through `readRepoFile`, so a rule (or the rules directory) that links outside the repository is skipped.
- **File contents** (`FetchFileContents`, `scopePRForPrompt` in `coverage.go`): Reads changed files from disk and sorts them into three groups:
  - *Full contents*: read into the prompt, up to `max_file_size` per file (default 100KB) and `max_total_size` in total (default 500KB), in PR file order.
  - *Diff only*: files over `max_file_size`, files that would push the total past `max_total_size`, PR files that are symlinks (their diff is the target path; the target's contents would be shown under the wrong name), and paths through a symlinked directory that leaves the repository or goes into `.git` (`readRepoFile`). Their contents are left out of the prompt, but they stay in the file list and their hunks stay in the diff, so their changes are still reviewed (and their previous threads are triaged normally rather than auto-resolved as "file removed").
  - *Excluded*: files matching an `ignore` pattern, and binary files. These leave the review entirely: they are dropped from the file list and their hunks are removed from the prompt diff (via `ScopeDiffToFiles`).

  Files that can't be read (deleted in the PR) are in none of the groups; their diff is reviewed as usual.
- **Diff size guard** (`capDiff`): if the prompt diff is larger than `max_diff_size` (default 300KB), it is trimmed so a huge change (a schema dump, a generated file) can't push the prompt past the provider's context window. The budget is shared per file, smallest first: each file gets an equal share of what is left, files under their share keep their whole diff, and only the largest files are cut — keeping the file header and the first lines that fit, followed by a `[codecanary: diff truncated ...]` marker line. The result is deterministic. There is no token-based fitting against the model's context window; `max_total_size` + `max_diff_size` bound the two largest prompt sections.
- **Coverage**: the diff-only, truncated, and excluded files are recorded on `ReviewResult.Coverage` and rendered by each platform (see step 8). The untouched PR diff is always kept in `FullDiff` for finding validation.
- **Environment**: Builds a filtered env for LLM subprocesses (only allowed prefixes like `CODECANARY_`, `GITHUB_`, plus essential vars like `PATH`). Injects keychain credentials if not already set.

### 3. Create providers

Two `ModelProvider` instances are created from config:

- **Review provider**: The main model that reviews code (configured via `review_model` in config). When `advisor_model` is set (anthropic or claude provider only), the review provider also enables Anthropic's server-side advisor tool so a stronger advisor model can weigh in mid-generation — the triage provider never uses advisor, since its classifier turns are too short to benefit.
- **Triage provider**: A cheaper model for re-evaluating previous findings (configured via `triage_model` in config).

Each provider is constructed via the factory registry in `provider.go`. The provider name determines which adapter handles the API call (Anthropic, OpenAI, OpenRouter, or Claude CLI).

**Claude CLI specifics** (`provider_claude.go`): every call — review and triage — runs with `--setting-sources user --strict-mcp-config` and `disableAllHooks` in the generated `--settings`, so the checked-out PR's own `.claude/` settings, hooks and `.mcp.json` servers never load; the CLI's environment is the filtered env above minus GitHub tokens and the raw `CODECANARY_PROVIDER_SECRET` (mapped to `CLAUDE_CODE_OAUTH_TOKEN` first). Calls are single-shot (`--tools ""`) unless `claude_review_tools` is set, in which case only the **review** provider gets `--tools Read,Grep,Glob` (or a subset) so it can check claims against code outside the diff. Those calls are confined to the repository root: the CLI runs from `git rev-parse --show-toplevel` with `--restricted`, `--permission-mode dontAsk`, `blockReadsOutsideWorkingDirectories` and `Read` deny rules for credential and system paths. No repo root, or a user `--settings` in `claude_args`, turns tools off. See [configuration.md](configuration.md#reviewer-tool-use) for the security model.

### 4. Load previous findings

The platform adapter loads unresolved findings from the last review:

**GitHub PR** (`--post`): Fetches review threads via GraphQL. Filters to CodeCanary findings only (detected by HTML marker comments). Extracts the previous review's HEAD SHA from the most recent review body — clean and all-clear reviews embed this marker too, so the baseline advances even when a push produced no findings. Only reviews the CodeCanary bot posted are read (`fetchBotReviews`), for this and every other marker read back from a review (round count, in-place refresh, minimizing, gate keys): anyone who can comment on the PR can post a review carrying a marker, and a forged baseline naming an unreviewed head would make the next run see no new changes and skip it. Returns unresolved threads, the SHA, and a count for fix_ref numbering.

**Local**: Reads `~/.codecanary/repos/<owner>/<repo>/state/<branch>.json`, which stores the SHA, branch name, and findings array from the previous review. Falls back to `~/.codecanary/state/<branch>.json` when the repo slug can't be resolved or a pre-migration state file is present. Converts saved findings into `ReviewThread` shape for the triage pipeline.

If no previous findings exist, this is a first review.

### 5. Triage and build prompt

This step diverges based on whether a previous review SHA exists. A previous SHA alone is enough to enter the incremental path — if previous findings were all resolved (no open threads), the incremental diff still scopes the review to commits since the last baseline, avoiding a redundant full re-review.

#### First review path

Calls `BuildPrompt()` to assemble the full review prompt. The prompt includes (in order):

1. System instructions (reviewer role, diff-only rules, side-effect awareness)
2. PR metadata (number, title, author, description). Under `intent:` the raw body is left out; instead the **Pull Request Intent** section carries only the body's `## Intent` and `## Testing` sections, tag-escaped inside `<pr-intent>` / `<pr-testing>`, framed as untrusted data, with the intent checks: `intent-missing-work` (first review only), `intent-not-asked-for`, `intent-not-doing`, `intent-test-expectation`, `intent-testing-reason`, and `intent-injection` for text addressed to the reviewer (`writeIntentSection`, `intent.go`). The incremental prompt carries the same section. Every `intent-*` finding is raised to at least `warning` after parsing (`enforceIntentFindings`), so it blocks whatever severity the model chose, and records `IntentHash`, the hash of the intent and testing sections it was raised against (in the finding's JSON marker; Go sets it, never the model).
3. Additional context from config
4. Project documentation (CLAUDE.md files in `<project-doc>` tags)
5. Review rules (from config) — filtered to rules whose `paths:` / `exclude_paths:` globs match at least one PR file. Rules scoped to file types not in the diff (e.g. CSS rules on a Ruby-only change) are omitted to keep LLM attention focused. Falls back to a general review instruction when no rules apply.
6. Ignore patterns
7. Explicit file allowlist (anti-hallucination)
8. Full contents of changed files with line numbers
9. The unified diff
10. Output format instructions (JSON schema, examples, escaping rules)

The prompt is not fitted to the model's context window after it is built; its size is bounded up front by `max_total_size` (file contents) and `max_diff_size` (diff) in step 2.

#### Incremental review path (triage)

`runTriage()` handles the incremental case in two phases.

**Phase 1 -- Classify and evaluate previous findings**

First, an incremental diff is computed by `platform.GetIncrementalDiff(previousSHA, pr)`, which both platforms implement on top of the shared `IncrementalDiff()` (`incremental.go`):

- **Linear history** (`previousSHA` is an ancestor of HEAD): `git diff <previousSHA>..HEAD`.
- **Rebase / force-push** (`git merge-base --is-ancestor` fails): a file-level interdiff. For each file, the PR patch before (`merge-base(previousSHA, base)..previousSHA`) is compared with the patch after (`merge-base(HEAD, base)..HEAD`), after normalising away hunk headers, context lines and `index` lines so pure line shifts and base-branch edits around the change don't count. Files whose patch changed contribute their current PR diff; unchanged files are dropped. A rebase with no author changes yields an empty diff, which takes the usual "no new changes" path.
- **GitHub only**: CI clones are shallow, so before diffing `fetchIncrementalHistory()` (`github.go`) fetches the previous SHA by hash if it's missing, and on a rebase fetches the base branch into `refs/remotes/origin/<base>` and deepens (100 → 500 → 2000) until both merge-bases resolve. `--depth`/`--deepen` are only passed when the repo is already shallow, so a full local clone is never made shallow. Local mode uses the local base branch and full history as-is.
- Any failure (commit not fetchable, merge-base out of reach) returns an error and the run falls back to the full PR diff, logging the reason.

Two diffs serve different purposes:

- **Activity diff** (incremental): Determines whether there's new activity to evaluate. If empty, threads with no replies are skipped (no LLM cost).
- **Context diff** (full PR diff): Used for classification and evaluation context. Ensures fixes from earlier pushes are visible even if they predate the incremental window.

`ClassifyThreads()` assigns each unresolved thread one of seven classifications:

| Classification | Condition | Evaluation |
|---|---|---|
| `TriagePreviouslyAcked` | Bot already posted a `<!-- codecanary:ack:* -->` reply and no human reply since | Auto-resolved by Go code (no LLM) -- prior reason carried forward |
| `TriagePreviouslyFixed` | Bot already posted a `<!-- codecanary:fixed -->` reply: an earlier run judged the finding fixed but could not resolve the thread | Resolved as `code_change` by Go code (no LLM), even after a new reply |
| `TriageSkip` | No activity diff, not outdated, no replies | Skipped (no LLM) |
| `TriageCodeChanged` | GitHub outdated flag, or file in PR diff | LLM evaluates with file-scoped diff + file snippet |
| `TriageHasReply` | Human replied, no code changes since the last review | LLM evaluates reply intent with a file snippet around the finding |
| `TriageCodeChangedReply` | Human replied, and the thread is outdated or code changed since the last review | LLM evaluates both. When the thread isn't outdated (only the push since the last review makes it this class), it gets the full PR diff: the finding's lines didn't change, so a fix the reply names may be in another file |
| `TriageCrossFileChange` | Changes in other files only | LLM evaluates with full PR diff |
| `TriageFileRemovedFromPR` | File no longer in PR | Auto-resolved by Go code (no LLM) -- thread resolved on GitHub |

**Body findings.** A finding about the PR description itself (a placeholder left in, a claim about testing nothing backs) carries `"target": "body"`: the review prompt's output format asks the model for it when editing the description is the fix. `prepareBodyFindings` (`body.go`) runs before `validateFindings` and keeps the target only on a pull request. It clears the line, so the finding is posted as a file-level thread (GitHub has no thread for a PR description, and a review-level comment can't be resolved or triaged). It moves a file outside the PR to the PR's first file, and records `BodyHash`, the hash of the body it was raised against (Go sets it, never the model). `FormatFindingComment` opens the comment with a note that it is about the description, not the file. `FilterKnownDuplicates` matches two body findings whatever file holds them. In triage, `applyBody` runs after `applyIntent`. Every body thread carries the body as it reads now (`TriagedThread.PRBody`) and is classified on the body, never on code: body edited (hash differs) → `TriageCodeChanged`, or `TriageCodeChangedReply` with a new reply; unchanged with a new reply → `TriageHasReply`; otherwise `TriageSkip`, even when code was pushed or the thread's file left the PR. A previous fixed or ack verdict stands. `buildBodyPrompt` replaces the code prompts: the finding, the replies, and the body tag-escaped inside `<pr-body>` as untrusted data. An edit that removes the problem resolves the thread as `code_change`; with the body unchanged, `validateResolutionReason` still refuses `code_change` for a reply. Until an evaluation resolves it, a body thread whose body changed is re-checked on every run, as intent threads are.

**Intent threads.** Under `intent:`, `applyIntent` runs after `ClassifyThreads`: every `intent-*` thread carries the PR's intent as it reads now (`TriagedThread.Intent`), and its per-thread prompt shows it after the finding (`writeTriageIntent`, framed as untrusted data), so a body edit that settles the finding is seen; no diff would show it. When the current intent's hash differs from the thread's `IntentHash` (or the thread has none), a `TriageSkip` thread becomes `TriageCodeChanged` and a `TriageHasReply` one `TriageCodeChangedReply`: the PR changed, so it is re-checked, and a settling intent edit resolves it as `code_change`.

A "human reply" is any reply not authored by the bot, plus the bot's own replies that carry `<!-- codecanary:fix-reply -->` (`isAuthorReply` in `triage.go`): the CI fix posts its refutations as the bot, and they answer a finding on the author's behalf. The bot's ack replies never count.

`TriagePreviouslyFixed` is checked first, right after the file-removed check: an earlier run's "fixed" verdict stands, and a reply can't reopen it (a human can still unresolve the thread on GitHub). Only the bot's own replies count, so nobody else can type the marker to close a finding. Then `TriagePreviouslyAcked`. When the bot already recorded a deferral (`<!-- codecanary:ack:dismissed/rebutted/acknowledged -->`) and the author hasn't added a fresh reply since, `EvaluateThreadsParallel` short-circuits without an LLM call and re-emits the same fixedThread the prior cycle produced. `computeReviewSummary` then routes the thread back to its original Dismissed/Acknowledged/Rebutted bucket and the `CodeCanary / review` commit status stays green across pushes that don't touch the deferred finding. A new human reply after the ack flips the thread back to `TriageHasReply` (or `TriageCodeChangedReply`) so the fresh signal gets re-evaluated.

Threads classified as `TriageFileRemovedFromPR` are auto-resolved without an LLM call. The Go code sets reason `file_removed` and resolves the thread directly.

**Resolving on GitHub.** `GithubPlatform.HandleResolutions` resolves a thread through `resolveOrDefer`. GitHub refuses `resolveReviewThread` to an app installation token without `contents: write`, and the action's review token is `contents: read` on purpose, so in the action the call is refused. The thread's ID is then added to the `resolve_threads` step output instead (the whole list is rewritten on each call, since `HandleResolutions` runs once for file-removed threads and once for evaluated ones). After the review step, the action mints a separate token (`mode: resolve` at the token service: `contents: write`, `pull_requests: read`) and runs `codecanary resolve <pr> --threads <ids>` (`resolve.go`), which re-fetches the PR's CodeCanary threads, resolves only IDs found among them, skips ones already resolved, and exits non-zero naming any thread left open, failing the job. A thread deferred with reason `code_change` also gets one bot reply carrying `<!-- codecanary:fixed -->` ("Fixed by a code change — resolving."). Without it the verdict would live only in that run: if the resolve step failed, a re-run on the same head sees no new changes, skips the thread and counts it as blocking again. With it, any later run classifies the thread `TriagePreviouslyFixed` and resolves it. `codecanary findings` leaves such threads out, like acknowledged ones. With the thread IDs, the review also writes `resolve_status`: the review status it last posted (SHA, context, description). When the resolve token is refused or `codecanary resolve` leaves a thread open, the action's report step runs `codecanary resolve --report-failure` with the review's token, which sets that status to `error`, keeping the review's counts and adding why the threads are still open (the token service's error, or the resolve step's `resolve_error` output). The job stays red, and the commit status now says why. A token that can resolve (a maintainer's own `gh` login running `review --post`, or the full token an action pinned to v0.8.0 or older gets) resolves directly and nothing is deferred. Outside GitHub Actions a refusal is logged with the reason, as there is no later step.

For remaining threads, `EvaluateThreadsParallel()` runs up to 3 concurrent LLM calls using the triage model. Evaluation uses a **two-level approach** to balance precision and coverage:

- **Level 1 (file-scoped)**: The LLM receives the finding, the current file content (presented first), and a file-scoped diff. This catches same-file fixes with minimal noise. Most evaluations resolve here.
- **Level 2 (widened scope)**: Only when level 1 says "not resolved" and the thread is `TriageCodeChanged` (file is in the PR diff). The LLM receives the full PR diff with a prompt primed to look for cross-file fixes. This catches the edge case where the finding's file has unrelated changes but the actual fix is in a different file.

For `TriageCrossFileChange`, only the full PR diff is used (no level 1 — there's no file-scoped diff to show).

The LLM returns JSON: `{"resolved": true, "reason": "code_change"}` or `{"resolved": false}`. `validateResolutionReason` enforces that code-only classes accept only `code_change`, and that a reply-only thread (`TriageHasReply`) never closes as `code_change`: its prompt shows no diff, so that verdict would rest on the author's word alone. The reply-only prompt offers only `dismissed`, `acknowledged` and `rebutted`, and treats a bare "fixed" as not resolved; the Go check is the backstop. When the backstop fires, the evaluator's rationale is replaced with one saying the code at the finding has not changed, since with `resolve_accepted_replies` that rationale is posted to the author.

LLM resolution reasons and their effects:

| Reason | Effect | Thread stays open? |
|---|---|---|
| `code_change` | Thread resolved on GitHub | No |
| `dismissed` | Ack reply posted | Yes (re-triaged on next push) |
| `acknowledged` | Ack reply posted | Yes |
| `rebutted` | Ack reply posted | Yes |

**Phase 2 -- Build prompt for new findings**

After triage, the pipeline builds an incremental review prompt using `BuildIncrementalPrompt()`. This is similar to `BuildPrompt()` but:

- Uses the incremental diff (or falls back to full PR diff if the incremental diff failed)
- Includes a "Known Issues (Open)" section with each unresolved thread's title, severity, description, and the author's latest reply (bot ack replies excluded, capped at 600 bytes). With the text, the reviewer can spot a reworded duplicate and treat an answered question as settled, which a bare `path:line` list didn't allow. It is also told to raise a new finding when the incremental diff undermines an open finding's premise, not to re-emit it
- Includes a "Recently Resolved Issues" section with findings fixed by code changes (prevents re-raising similar issues -- anti-ping-pong)
- Only includes file contents for files touched in the incremental diff

The prompt is then fitted to the context window, same as the first review path.

### 6. LLM call

If not a dry run and budget permits, the review prompt is sent to the review provider. The provider handles API communication (Anthropic Messages API, OpenAI Chat Completions, OpenRouter, or Claude CLI).

If the response is truncated (hit max output tokens), a warning is logged. The pipeline attempts to salvage complete findings from the truncated JSON by scanning backward for valid objects.

### 7. Process findings

`processFindings()` parses and validates the LLM's output:

1. **Parse JSON**: Extracts the findings array from the ```json fence. Falls back to bracket-matching if embedded code blocks break the regex.
2. **Anchoring** (`anchorFinding` in `findings.go`): the one rule for whether and where a finding becomes a review thread, shared by validation and `PostReview` so a finding is never counted as new without a thread:
   - no file, or a file not in the PR: dropped;
   - a line within 20 lines of an *added* line in the PR diff: kept, posted inline on that added line;
   - a line further than that: dropped (hallucinated line or scope creep);
   - no line, or a PR file with no added lines (pure deletion, binary or mode-only change): kept, posted as a file-level comment.
3. **Actionable filter**: Removes findings where `actionable: false`.
4. **Status tagging**: Tags all findings as `"new"` if this is an incremental review.

Incremental reviews then apply two history filters (`findings.go`), in Go, after the LLM:

5. **Late-finding gate** (`FilterLateFindings`): a non-blocking finding (suggestion or nitpick, below `blockingSeverity`) that sits more than 5 lines from anything in the incremental diff is about code a previous review already saw, so it's dropped. Each review samples the touched files afresh; without this gate a PR keeps surfacing one more suggestion about old code per push and never converges. Blocking findings (warning and above) in old code still pass — the same threshold that fails the commit status. Skipped when the review fell back to the full PR diff.
6. **Known-duplicate filter** (`FilterKnownDuplicates`): drops a finding that restates a thread the PR already has (open, or answered and acked) — same file, within 15 lines, and either the same `id` or titles with ≥ 50% word overlap. The prompt's Known Issues list asks the model not to repeat these, but it still rewords and re-raises them, most often after a rebase forces a full re-review.

Finally, for every review:

7. **Open questions** (`SplitOpenQuestions`): findings the model flagged `needs_verification: true` — their validity hinges on code, callers or external behavior it could not see in the diff, files and docs — move from `result.Findings` to `result.Questions`. They are not posted as threads, not counted in the status block or `NewFindings`, do not affect the commit status, and are not persisted to local state. They are rendered in a collapsed "Open questions" section of the review body (GitHub) or after the findings (local terminal/markdown; `questions` in JSON). The prompt's uncertainty rule asks for the flag together with severity capped at suggestion and the assumption stated; without it, "Verify …" findings each cost the author a reply cycle.

### 8. Publish results

**GitHub PR** (`--post`): Every cycle emits exactly one top-level CodeCanary review, decided by an edit-vs-post rule. `FetchLatestCodecanaryReview` reads the commit SHA from the most recent CodeCanary review's hidden marker:

- **Same SHA** (reply-only run, or a duplicate `synchronize` webhook on the same HEAD): the existing body is updated in place with `UpdateReviewBody`. Only the status block between the `<!-- codecanary:status -->` markers is swapped — inline comments and prior findings text are untouched.
- **Different or no SHA** (new commits, or first review on the PR): a fresh review is posted. The body variant depends on the cycle outcome — findings review, all-clear, activity summary (no new findings but cycle activity to surface), or clean review. All variants carry the same status block, the open-questions section when there are any, and the baseline SHA marker. Older CodeCanary reviews are minimized (collapsed) before posting.

In a findings review (`PostReview`, payload built by the pure `buildReviewPosts`), every finding gets a thread: line-anchored findings are inline comments in the review's `comments[]`, and file-level findings are POSTed right after the review to `/pulls/{n}/comments` with `subject_type: "file"` (the create-review `comments[]` does not accept `subject_type`). Both carry the same `<!-- codecanary:finding {...} -->` marker, so `LoadPreviousFindings`, triage and `codecanary findings` see file-level threads like any other. GitHub reports no line for them; `FetchReviewThreads` falls back to the line stored in the marker. A failed file-level post fails the run rather than leaving a counted finding without a thread. GitHub wraps each standalone comment in its own empty-bodied review; those carry no `codecanary:review` marker, so baseline-SHA lookup, edit-in-place and minimization ignore them.

**Update notice.** A freshly posted review (any variant; not in-place edits) may end with one or two small-print lines when the repo's CodeCanary install has fallen behind (`UpdateCheck` in `update_notice.go`, passed as `notes` to the body builders):

- *Workflow outdated*: the repo's workflow file — found the same way `codecanary mode` finds it — carries an older `# codecanary-workflow: v<N>` marker than the template embedded in the binary (`setup.TemplateVersion()`), or no marker at all. Markers are compared instead of file contents so customized copies (secret name, action ref, extra steps) are not flagged; the template's marker is bumped whenever it changes, enforced by a fingerprint test in `internal/setup/workflow_test.go`. No workflow file found means no note.
- *Binary outdated*: the running binary is a stable release older than the latest stable release (`selfupdate.LatestRelease`, a direct fetch bounded at 3s — the home-dir cache used by the interactive CLI notice is skipped in CI). Typically means `codecanary_version` is pinned. Canary (`vX.Y.Z-SNAPSHOT-<sha>`) and `dev` builds are never checked: canary is built from `main` after the last release, so it is not behind it even when its version string sorts lower.

Both checks are best-effort: a failed fetch or unreadable file logs a warning and produces no note; they never fail a review. Local mode has no such note — the CLI already prints an upgrade hint in interactive terminals.

The status block lists non-zero counts for: new findings, resolved by code, file removed, dismissed by author, acknowledged by author, rebutted by author, still unresolved. The block renders nothing when all counts are zero, so clean reviews remain copy-exact.

With `resolve_accepted_replies`, an accepted reply (dismissed/acknowledged/rebutted) instead gets a "Reply accepted — resolving" reply carrying the ack marker, and the thread is resolved. A reply triage evaluates and does not accept gets one answer (`AnswerRejectedReplies`) with the evaluator's reason — the reply prompt asks for one in that mode — marked `<!-- codecanary:reply-rejected -->`; `hasNewHumanReply` treats that marker like an ack, so the same reply is not answered twice, while the finding stays open and blocking until a new reply or a code change settles it.

Per-thread ack replies for dismissed/acknowledged/rebutted resolutions are posted earlier in the pipeline (`HandleResolutions`). Dedup is reason-agnostic: if the thread already carries *any* `<!-- codecanary:ack:... -->` marker, no further ack reply is posted. Reasons can shift across triage runs (LLM non-determinism), and all three convey the same outcome ("keeping open"), so one ack per thread is enough. Reply-only runs skip `SaveState` so the empty findings slice doesn't overwrite persisted state.

`codecanary findings` applies the same marker to filter deferrals out of its default output: threads with any `codecanary:ack:*` reply are treated as handled and omitted alongside GitHub-resolved threads. Pass `--include-resolved` to see them. This keeps the codecanary-fix skill from re-prompting on findings the operator already deferred.

Every finding comment's first visible line starts with `[blocking]` or `[non-blocking]` (`blockingLabel`), so a script can grep it; the header parsers (`FindingIDFromThread`, `severityFromThreadBody`) read old and new headers alike. Every freshly posted top-level review ends with a cost line (`renderCostNote`): tier, review model, input/output tokens and cost of the run's model calls.

After the review is posted (or updated in place), `GithubPlatform.Publish` also POSTs the review commit status (named by `status_context`, default `CodeCanary / review`) on the reviewed SHA via `PostReviewCommitStatus`. The in-place edit path posts it even when the body is unchanged, so a reply run picks up threads resolved since. A reply-only run never posts a new top-level review for a head no review has run on (under `review_on: push`): that head's review is queued behind it. A reply-only run that finds no unresolved threads on the reviewed head sets the status to `success`. State is `failure` while any *blocking* finding — severity `warning` or above (`blockingSeverity` in `findings.go`) — is new this cycle or still open with no classification, and `success` otherwise. Suggestions and nitpicks stay on the PR without failing the check, so they never cost the author another push. Description is always `blocking: N, non-blocking: M` (`statusCounts`), where M counts the open non-blocking findings; a skipped push, a stopped fix or a head past a tier's round limit (`review limit reached (N rounds)`, posted by `publishRoundLimit` from the re-checked threads) appends its suffix after a `;`. `codecanary signoff` applies the same rule through `CommitStatusForFindings`. Teams that add `CodeCanary / review` as a required status check in branch protection get auto-gating: merges are blocked until a review run posts a green status on HEAD. Status posting failures are logged as warnings and do not abort Publish — the review itself has already landed. The local `codecanary signoff` command posts a status under the same context, so a team can rely on a single required check that either the bot (pr-loop) or a local reviewer (local-loop) satisfies.

In GitHub Actions, `HandleResolutions` may set `resolve_threads` (see Resolving on GitHub above), and Publish also sets two step outputs, which the action re-exports and the workflow's fix job is gated on: `findings`, the findings this review leaves for the author (new ones plus earlier threads neither resolved nor classified this cycle and not acknowledged before, `openFindingCount`), and `fix`, the repo's `fix.enabled` (`GithubPlatform.FixOnCI`, set by `LoadRules` from the base branch's config).

**Local**: Prints the formatted result to stdout. Format depends on context: terminal (colored, human-readable), markdown, or JSON.

**Coverage note** (both platforms): when `ReviewResult.Coverage` is non-empty, the output lists the files the review saw only partially — reviewed from the diff only, or diff truncated. Excluded files (ignored/binary) are left out of the note, since configuration excludes them on every review and listing them would put the note on every review; they remain in the JSON `coverage` field. On GitHub it is a collapsed `<details>` block (`renderCoverageNote`) in every top-level review body (findings, clean, all-clear, activity); in the terminal it is a dim footer; in JSON it is the `coverage` field. Nothing is rendered when no file was cut short.

### 9. Save state

**GitHub PR** (`--post`): No-op. State is stored in the review threads themselves (the embedded JSON marker contains the SHA and findings).

**Local**: Writes `~/.codecanary/repos/<owner>/<repo>/state/<branch>.json` with the current HEAD SHA, branch name, and combined findings (still-open + new). If a legacy `~/.codecanary/state/<branch>.json` exists from a pre-migration run, it is removed after the new file lands. This enables incremental reviews on the next run.

### 10. Report usage

**GitHub PR** (`--post`): Writes token counts and cost to `GITHUB_ENV` for downstream workflow steps, and appends a per-phase markdown table (phase, model, input/output tokens, cost) to `GITHUB_STEP_SUMMARY` so the run's cost is visible on the Actions job page without opening the logs. Both are no-ops outside GitHub Actions, and the step summary is skipped when the report has no calls.

**Local**: Prints a usage summary table to stderr (model, tokens, cost, duration) if running in a terminal.

### 11. Exit status

With `--fail-on <severity>`, `Run()` returns a `FailOnSeverityError` when any finding is at or above that severity in the canonical order (`critical`, `bug`, `warning`, `suggestion`, `nitpick`), making the CLI exit non-zero so CI can gate on review results. The check runs *after* publishing, saving state and reporting usage, so a failing threshold never costs the PR its comments or its telemetry. The flag value is validated up front against `review.ValidateSeverity`, which reads the same `severityLevels` slice that config validation uses.

When a run fails for any other reason (provider error, budget, a git or GitHub API error), `Run()` calls `platform.ReportFailure` before returning the error. **GitHub** posts a short PR comment saying the commit was not reviewed (or, for a reply-only run, that the latest replies were not processed), with `failureSummary`'s one-line cause and a link to the workflow run. It does not touch the commit status: the `error` status is the run status's (above), set by the pipeline before `ReportFailure` runs. The comment goes through `UpsertNotice` with a `<!-- codecanary:review-notice <kind> <sha> -->` key: one comment per head, edited when a re-run on that head fails again, so it shows the latest cause. A later success does not remove it, so it says that the latest review and the review status show the current result. Without it, the only trace of a failed run on the PR was the status line; the author had to open the Actions tab to learn why. The full error stays in the workflow logs. **Local** does nothing: the error is already printed. Not reported: a `FailOnSeverityError` (that review finished and was published), a failure after publishing (the review is on the PR, so "not reviewed" would be false), and a dry run.

### 12. Telemetry

If telemetry is enabled (opt-in), fires an anonymous event with aggregate stats: provider, platform, finding counts by severity, token counts, cost, and duration. No code content is sent.

## Key Design Decisions

**Single pipeline, two platforms.** `Run()` never branches on "am I on GitHub?" The `ReviewPlatform` interface absorbs all environment differences. Adding a new platform (e.g. GitLab) means implementing the interface, not forking the pipeline.

**Two diffs for triage.** The incremental diff (changes since last review) decides whether to skip evaluation. The full PR diff (all changes) provides context for evaluation. This prevents the "triage horizon" bug where fixes committed before the triage baseline become invisible.

**Rebase-aware incremental diff.** `<previousSHA>..HEAD` breaks after a rebase or force-push: the old SHA is often absent from the shallow CI clone (so the run fell back to a full re-review that re-raised already-discussed issues), and when present the range drags in every base-branch change to PR files. Comparing the per-file PR patch before and after the rebase isolates what the author actually changed, and lets a no-op rebase cost nothing.

**Two-level triage evaluation.** Same-file evaluations (`TriageCodeChanged`) start with a file-scoped diff (level 1) to reduce noise — the full PR diff can drown out the relevant fix with changes from unrelated files. If level 1 finds no fix, a widened-scope fallback (level 2) sends the full PR diff to catch cross-file fixes. Cross-file evaluations (`TriageCrossFileChange`) go straight to the full diff. The file snippet (current code state) is presented first in all evaluation prompts, so the LLM checks whether the issue still exists before analyzing the diff.

**Per-thread evaluation.** Each unresolved thread gets its own LLM call with tailored context, rather than one bulk prompt. This allows fine-grained classification, parallel execution, and per-thread budget control.

**Anti-ping-pong.** The incremental prompt includes recently resolved findings so the LLM doesn't re-raise similar issues. Non-code resolutions (dismissed, acknowledged, rebutted) keep threads open for re-triage on future pushes, but post ack replies to avoid duplicate acknowledgments.

**Sticky ack across pushes.** Once the bot has recorded a deferral on a thread, subsequent pushes preserve that classification (via `TriagePreviouslyAcked`) until the author adds a new reply. Without this, the next push would re-triage the thread as `TriageCodeChanged` (when the file was touched) or `TriageSkip` (when it wasn't), and the resolution reason would evaporate from the summary — flipping `Acknowledged by author: N` to `Still unresolved: N` and failing the commit status check on a thread the operator already deferred.

**The PR checkout is untrusted input to the Claude CLI.** Under `pull_request_target` the CLI runs inside the PR head with a provider secret in its environment, so nothing in that checkout may configure it: project settings, hooks and `.mcp.json` are excluded on every call, not just when tools are on. Reviewer tool use is opt-in and limited to read-only file tools confined to the repo root, because the anchoring guards control where a finding lands but not what its text quotes.

**One run per PR at a time, nothing dropped.** The edit-vs-post rule in Publish assumes no two runs on the same PR publish at once. The workflow template enforces that with a job-level `concurrency` group per PR (`codecanary-pr-<n>`, `cancel-in-progress: false`, `queue: max`). It is job-level so runs whose job is skipped by `if:` (the bot's own ack replies, non-reply comments) never join the group, and `queue: max` lets several runs wait instead of GitHub's default of one pending run per group, where each newly queued run cancels the pending one. With the old workflow-level group, a human reply (running) followed by a push (pending) followed by the bot's ack reply cancelled the push review, so HEAD was never reviewed.

**Bounded prompt size, no post-build fitting.** Size is bounded up front in `prepareReview`, before the prompt is built: `max_file_size` and `max_total_size` cap full file contents (files over them are reviewed from the diff only), and `max_diff_size` caps the diff (`capDiff` trims the largest file diffs first). There is no token estimation or trimming after the prompt is built. Files reviewed partially are listed in the review's coverage note.

**Finding validation.** All findings are validated against the PR diff regardless of what diff the LLM prompt contained. Line proximity checks (within 20 lines of an added line) catch hallucinated line numbers and prevent scope creep from rebase noise. Validation and posting share `anchorFinding`, so what is counted is exactly what gets a thread.

## The CI fix cycle

With `fix.enabled: true` in `.codecanary/config.yml`, a review that leaves findings open is followed by a fix in CI: `codecanary fix <pr>` (`RunFix` in `fix.go`), run by the workflow's `fix` job. The cycle is platform-agnostic like `Run()`: it talks to the pull request through the `FixPlatform` interface, which `GithubPlatform` implements (`fix_github.go`).

1. **Preconditions.** No-op unless `fix.enabled`. Never on a fork PR (`FixTarget.SameRepo`). When the PR head has moved past the reviewed commit (`--reviewed-sha`, the event's head SHA), the cycle does nothing: the newer head gets its own review, and its own fix. The checkout must be at the PR head and clean.
2. **Findings.** `FetchPRFindings` — the same open, un-acknowledged threads `codecanary findings` returns. None → done.
3. **Loop limits**, from the PR's commit messages, no stored state (`countFixCommits`, `fix_git.go`). A fix commit carries a `CodeCanary-Fix: <reviewed sha>` trailer. `max_per_push` (default 2) caps the run of fix commits since the last commit without the trailer, so a push of the author's resets it; `max_per_pr` (default 5) caps fix commits over the PR's life. At a limit no model runs: one PR comment lists the open findings and the reason ("stopped after N fixes since your last push" / "on this PR"), and the `CodeCanary / review` status on the head is re-posted with the open threads' usual state (`openThreadsStatus`, the rule a skipped push uses) and "; stopped after N fixes" appended.
4. **Fix model.** One call to the fix provider: `fix.provider` (default `provider`), `fix.model` (default the provider's `FixCapability.DefaultModel`), effort `medium`, built with `ModelConfig.EditFiles`. Only a provider whose factory registers a `FixCapability` can be one (see *Fix providers* below); its `Preflight` runs first, and a failure there is a setup error. The prompt (`BuildFixPrompt`) carries the findings, the project's review context and rules, and the codecanary-fix skill's triage guidance: test each finding against the project's conventions, refute what is wrong for this repo with the reason, don't wave findings away, don't fix twice what is already fixed. The model answers with a JSON array, one disposition per finding: `applied`, `refuted` (with the reason), or `skipped` (valid, but for the author to decide). `ParseFixDispositions` maps anything missing or malformed to `skipped`.
5. **Commit and push.** Changes to protected paths are reverted in Go as well. When no finding is claimed `applied`, every edit is discarded; when at least one is, every remaining edit is committed, since a fix may legitimately touch files its finding doesn't name and edits can't be tied to findings reliably. The prompt asks the model not to edit for a finding it refutes or skips. With `fix.format_command` set, it runs next on the changed files that still exist, appended as arguments (`formatFixChanges`, `fix_format.go`). It is checkout code in a job holding the app token, so it runs only in bubblewrap (`bwrapCommand`): bwrap itself and the command start with only `PATH`, `USER`, `LANG`, `LC_ALL` and `TZ` (bwrap's init process keeps its starting environment, readable from inside); user, PID, IPC and UTS namespaces with a fresh `/proc`; system directories and the home directory read-only, `$RUNNER_TEMP` hidden, a fresh `HOME` on the sandbox's own `/tmp`; the checkout writable and its `.git` read-only, so nothing planted outside the checkout (a git hook or config, a binary in `~/.cargo/bin`) runs after it. The network stays shared for toolchain installs. Afterwards every change outside the files it was given, or to `protectedWritePaths`, is reverted. A failing command (its output goes to the job log) or a missing sandbox is a warning: the fix commits what it has, and the repository's CI stays the proof. Then one commit: author the PR author (GitHub name, `<id>+<login>@users.noreply.github.com`), committer `codecanary-bot[bot]`, message `CodeCanary: fix N findings` listing the fix refs, the `CodeCanary-Fix` trailer and the fix provider's `CoAuthorTrailer` when it has one (`Co-authored-by: Claude <noreply@anthropic.com>` for claude, none for codex); hooks and signing off. It is pushed fast-forward-only to the head branch with the app's installation token (`GH_TOKEN`) passed as an HTTP header, never written to `.git/config`. A push with that token, unlike one with `GITHUB_TOKEN`, triggers workflows, so CI and the next (incremental) review run on the fix, and if findings remain, the next fix. If the branch moved mid-fix, the push is rejected and the failure notice says so (the push that moved it starts a fresh review and fix) instead of presenting a dead end; the notice's reason line leads with git's `! [rejected]` line, not the `To <url>` line.
6. **Refutations** (posted before the push, so the review it triggers reads them). Each `refuted` finding gets a reply on its thread: `<!-- codecanary:fix-reply -->` plus the reason with every tag escaped, so a model-written reason can't forge an ack marker. Triage reads these replies as the author's (see `isAuthorReply`), and the workflow runs reply evaluation for them, so a refutation is evaluated even when nothing was pushed.
7. **Left open** (`settleLeftOpen`). Each `skipped` finding — and, when nothing was committed, each `applied` one whose edit left no change — gets a reply on its thread with the reason, tagged `<!-- codecanary:fix-left-open <head sha> -->`. That marker is not the fix-reply marker: the workflow runs nothing for it and triage ignores it, so the finding simply waits for the author. A thread that already carries the marker for this head (`PRFinding.LeftOpenOn`) gets no second reply. When the cycle ended without a commit (and without a failed push, which has its own notice), no review follows, so the loop has stopped: one PR comment, keyed by a hidden `codecanary:fix-notice left-open <head sha>` marker, lists the findings left open with their reasons and points at `/codecanary-fix`. A re-run on the same head edits that comment (`FixPlatform.UpsertNotice`) instead of posting another.

**Never red.** Every failure after the preconditions — provider error or rate limit, unreadable answer, rejected push — posts one PR comment per head (deduplicated by a hidden `codecanary:fix-notice` marker) pointing at `/codecanary-fix`, and the command exits 0. Setup errors exit 0 too, as a workflow warning; the workflow step also has `continue-on-error`.

**Fix providers.** The fix is provider-agnostic in `fix.go`: a provider can fix when its `ProviderFactory` sets `Fix` (`FixCapability`: default model, co-author trailer, preflight), and edits files when constructed with `ModelConfig.EditFiles`. Two do:

- `claude` (`provider_claude.go`): the Claude CLI with `Read,Grep,Glob,Edit,Write` — no Bash, no network — under the reviewer's confinement (`--restricted`, `--permission-mode dontAsk`, project settings/hooks/MCP ignored, read deny rules). Edit and Write are pre-approved in the working directory and denied on `protectedWritePaths` (`.git`, `.github`, `.codecanary`, `.codecanary.yml`, `.claude`, `.mcp.json`, `.codex`, `.agents`). `claude_args` are not passed to it. Preflight: the CLI is on PATH.
- `codex` (`provider_codex.go`, `FixOnly`: never a review provider): `codex exec --json` with the prompt on stdin. Codex reads by running commands, so it has a shell; every command and `apply_patch` edit runs in Codex's OS sandbox under a permission profile generated per run (`codexFilesystemRules`, `configOverrides`): reads limited to `:minimal` plus the repository, `/tmp` and `$TMPDIR` denied with a private temp dir instead (the run's dirs live under `$RUNNER_TEMP` or the user cache dir, never the temp dir: bwrap can't reopen a path inside a deny), home credential stores denied, writes to the repository only with `.git`/`.env*` denied and `protectedWritePaths` read-only, network off, approvals `never`. A fresh `CODEX_HOME` holds only the API key (`codex login --with-api-key`, denied to commands); the CLI's environment is `allowedEnvKeys` only. User config, rules, the checkout's `.codex/` layers (project marked untrusted) and `AGENTS.md` are not loaded, `--strict-config` fails on unrecognised settings, and features acting outside the sandbox (apps, browser/computer use, sub-agents, plugins, hooks, web search) are off. The binary runs by its resolved path, and its install root is readable, because the sandbox helper re-executes it. Preflight: the CLI is on PATH and the sandbox can start (`bwrap` on Linux, `sandbox-exec` on macOS; other platforms refused). Usage comes from `turn.completed` events; `error` events are retries and fatal only when no answer follows; `turn.failed` is a `ProviderError`. `max_budget_usd` isn't enforced for it.

The API providers have no `Fix` capability: fixing with them would need a tool loop in codecanary (see `docs/configuration.md`, *Fixing findings in CI*).

**Validation.** `fix.enabled` requires `review_on: push` — under `ready` a fix push would never be reviewed — and a fix provider that can edit files (`fix.provider`, or `provider` when unset); `fix.model` goes through that provider's `Validate`. A `FixOnly` provider is rejected as `provider`.

**Workflow.** The `fix` job `needs: review` and runs only for `pull_request_target` events from the same repository when the review reported `fix == 'true'` and `findings > 0`. It checks out the head without persisted credentials and runs the action with `mode: fix`, which installs bubblewrap on Linux (`scripts/setup-bwrap.sh`; where AppArmor restricts unprivileged user namespaces, as on Ubuntu 24.04 runners, it loads a profile letting `/usr/bin/bwrap` alone create them) and whose fix step gets only the provider secret and the app token. The action's provider detection asks `codecanary fix --print-provider` in fix mode and installs that provider's CLI (Claude Code or Codex). The fix step's secret is `CODECANARY_FIX_PROVIDER_SECRET` when set, else `CODECANARY_PROVIDER_SECRET` (template v4). A repository-wide concurrency group (`codecanary-fix-<repo>`, `cancel-in-progress: false`, `queue: max`) runs one fix at a time, so bursts queue on the fix provider's shared account instead of running in parallel.

`codecanary mode --output json` reports the setting as `fix_on_ci`. `codecanary findings --output json` reports a stop on the current head as `fix_stop` (`kind` `limit`, `failed` or `left-open`, the human-visible `reason`, the notice's `comment_url`), read back from the bot's notice for that head or, failing that, the status suffix (`FetchFixStop`). The codecanary-fix skill takes over locally on it. A notice for an earlier head doesn't count: a push starts over.

## The codecanary-fix loop

The `codecanary-fix` Claude skill wraps the review pipeline in a triage-and-apply loop that, by default, does not ask the operator to confirm individual findings (confirmation is opt-in, see below). The skill calls `codecanary mode --output json` once at startup; the CLI returns one of three modes based on whether an open PR exists for the current branch and whether a CodeCanary workflow file is detected under `.github/workflows/`:

| Mode | PR | Workflow | Findings source | Cycle finalization |
|---|---|---|---|---|
| `pr-loop` | yes | yes | `codecanary findings --watch` (bot posts on every push) | Depends on `fix_on_ci` (from `codecanary mode`). `true`: the CI fix job applies and pushes; the skill waits (`findings --watch`, `checks --watch`), pulls the bot's commits, and takes over (one commit + one push) only when `fix_stop` is reported. `false`: the skill commits + pushes; bot re-runs |
| `local-loop-git` | yes | no | `codecanary review` (local engine) | commit on PR branch, **no push**; operator is asked at session end whether to push accumulated commits |
| `local-loop-nogit` | no | — | `codecanary review` (local engine) | no commits, no pushes; fixes applied in place |

Workflow detection is a textual scan for a non-commented `uses: alansikora/codecanary...` step in any workflow file on the current branch. All three modes share the same triage UX: the skill renders a Markdown table of its own dispositions (`apply`, `refute`, `already fixed`) and acts on them; by default it never asks the operator to approve individual findings. The bot's ack layer (`<!-- codecanary:ack:* -->` markers) handles deferral persistence in `pr-loop`, where every skipped finding gets a `codecanary reply` on its thread; local modes use an in-memory `DEFERRED_FIX_REFS` set in the skill so refuted findings don't re-surface within a session. `pr-loop` failures (GHA broken, `conclusion: failure`) never silently fall back to a local mode — the skill reports them and stops.

In `pr-loop`, who applies the fixes depends on `fix_on_ci`, a field of `codecanary mode --output json` that mirrors `fix.enabled` in `.codecanary/config.yml` (a missing field means false). With `fix_on_ci`, the workflow's fix job (`codecanary fix`) commits the fixes as the PR author and pushes, and the push triggers the next review, so the skill does not fix: it waits for the review of the head (`codecanary findings --watch`) and the PR's required checks (`codecanary checks --watch`), `git pull --ff-only`s the bot's commits, and repeats. It declares the review clean when the findings are empty, the conclusion is healthy and the checks pass; it stops when checks fail or the bot neither pushes nor stops over two rounds of waiting. It takes over locally only when the bot stopped on the head: `codecanary findings --output json` carries `fix_stop` (`kind` `limit`, `failed` or `left-open`, `reason`, `comment_url`; derived from the bot's notice comments for that head or the `stopped after N fixes` suffix of the `CodeCanary / review` status, see `FetchFixStop`), or the status description or a bot comment says so. The open findings are then triaged and applied like any local cycle, in one commit and one push; that push resets the bot's fix count and the loop resumes waiting. Without `fix_on_ci`, the skill applies, commits and pushes each cycle itself. `review_on: ready` is a legacy value: pushes to a ready PR are not reviewed under it, so the loop ends after one cycle of fixes.

Confirmation is opt-in. `codecanary mode` reports `confirm_fixes` from the operator's `.codecanary/review.local.yml` (`review.ConfirmFixes`; an unparseable file fails `mode` rather than reading as false, and the key is rejected in the committed `review.yml`). An invocation of `/codecanary-fix confirm` or `/codecanary-fix auto` overrides it for one run. With it on, the triage table becomes a recommendation: the skill asks (`AskUserQuestion`) whether to apply the recommended fixes, choose rows individually, skip them all or stop, and edits nothing before the answer. Declined findings are skipped findings: a `codecanary reply` on the thread in `pr-loop` (carrying the operator's reason when they gave one), `DEFERRED_FIX_REFS` in local modes. It gates only fixes the skill makes — local modes, `pr-loop` without `fix_on_ci`, and a take-over after `fix_stop`. The CI fix job never asks; while it is fixing, the skill only waits. The review itself never reads the key.

The same `mode` payload also carries update status, since the skill runs the CLI as a subprocess and never sees the stderr "new version available" notice: `version` (running binary), `latest_version` / `update_available` (from the 24h cached version check, `selfupdate.CheckCached`; skipped in CI, never blocks on the network), and `skill` (`path`, `installed`, `stale`) comparing the copy at the default `install-skill` location (`~/.claude/skills/codecanary-fix/SKILL.md`) against the skill embedded in the binary. Copies elsewhere (`--dest`, project-mode `.claude/skills/`) are not inspected. The skill prints a one-line notice under the mode line when either is out of date, and never runs `upgrade` or `install-skill` itself.
