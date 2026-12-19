# Contributing to CodeCanary

## Build

```sh
go build ./cmd/review    # builds codecanary
```

Version is set via ldflags: `-X main.version=v{version}`

## Lint

```sh
golangci-lint run ./...
```

All code must pass `golangci-lint` with default linters plus the `gofmt` formatter (configured in `.golangci.yml`). Run before committing; `golangci-lint fmt ./...` fixes formatting.

## Test

```sh
go test ./... && go vet ./...
```

Tests exist for config, findings, formatting, and triage. Be careful with refactors.

CI runs the tests on `ubuntu-latest` (after `scripts/setup-bwrap.sh`), so a test that passes on macOS can still fail in CI. This is most common with sandbox (bubblewrap) tests and anything that checks for `/tmp`: on macOS, `t.TempDir()` isn't under `/tmp`. For user-facing messages, assert the whole rendered string rather than a substring.

## Running the end-to-end check

`scripts/e2e-local-gate.sh` walks the local review as a pre-push gate with a real model: it makes a fixture repository, clones it (so `origin` is a local path), plants one wrong line in an uncommitted change, and checks that the review finds it, that `codecanary refuse` records a refusal, that after the fix the next round is clean and approves the tree, and that `codecanary approved` exits 0 for the committed tree and 1 for another. It calls the model a few times, so it is not part of `go test` or CI: run it by hand before a release that touches the local flow.

```sh
scripts/e2e-local-gate.sh                                   # builds ./cmd/review, models default to haiku
CODECANARY_BIN=./codecanary E2E_REVIEW_MODEL=sonnet scripts/e2e-local-gate.sh
```

It needs `git`, `claude` (logged in) and `python3` (to read the JSON). Every `codecanary` call runs under `env -i` with a PATH of links to `git`, `claude` and a few tools (never `gh`), a fresh HOME and `CLAUDE_CONFIG_DIR` passed through. When the Claude CLI's login is not reachable that way (on macOS it can live in the keychain, which a fresh HOME hides: the review fails with "Not logged in"), set `E2E_REAL_HOME=1`. It prints one PASS/FAIL line per assertion and the reviewed tree hash, exits non-zero on any failure (printing the raw output of the failing step), and removes its temp directories unless `E2E_KEEP=1`. Model answers vary, so it asserts on counts, flags and exit codes, never on wording.

`scripts/e2e-local-exec.sh` walks `claude_review_exec` (the reviewer running commands in Claude Code's sandbox) the same way, with the same inputs: with a trusted `-c` config the reviewer runs the fixture's code in a throwaway clone and quotes a value only running it gives; the key in the repository's own config is dropped with its warning and no call gets Bash; with the key off every call is tool-less and runs in the checkout; on macOS an unavailable sandbox (the CLI run inside another one) fails the review with its message. The `claude` on its tool PATH is a wrapper that logs each call's directory and argv, so the assertions read what codecanary passed. Its last step runs the real-sandbox Go tests (below); `E2E_SKIP_GO_TESTS=1` skips them. Run it on macOS, or on Linux or WSL2 with bubblewrap and socat installed, before a release that touches the claude provider or the local flow.

```sh
E2E_REAL_HOME=1 scripts/e2e-local-exec.sh
```

The real-sandbox tests (`provider_claude_sandbox_test.go`) run the real Claude CLI with the generated sandbox and a planted `probe.sh` that checks a write inside and outside the clone, a canary file in a hidden folder, a host off the allowlist and a registry on it, `gh auth status`, `op whoami`, `git push`, the commands' environment, and on macOS asks the Keychain for an item that does not exist. They cost a model call each and need a logged-in `claude`, so they are skipped, with a message saying so, unless asked for:

```sh
CODECANARY_SANDBOX_TESTS=1 go test ./internal/review/ -run Sandbox_ -v -count=1   # CODECANARY_SANDBOX_MODEL=haiku by default
```

## Architecture

### Core principle: adapters keep the engine agnostic

The review engine (`runner.go`) depends only on two interfaces — `ModelProvider` and `ReviewPlatform`. All environment and provider specifics live behind adapters. There is a single `Run()` function — not separate paths for GitHub vs. local.

### Provider layer — `ModelProvider` interface

Abstracts LLM invocations. The core engine calls `provider.Run(ctx, prompt, opts)` and gets back text + usage metadata.

**Implementations**: `anthropic`, `openai`, `openrouter`, `claude` (CLI wrapper).

**Selection**: factory registry in `provider.go` — `NewProviderForRole(mc, env)` returns the right implementation based on `mc.Provider`.

### Platform layer — `ReviewPlatform` interface

Abstracts environment-specific operations: loading previous findings, publishing results, saving state, resolving threads, reporting usage, reporting a failed run.

**Implementations**: `GithubPlatform` (posts to PRs, reads threads via API), `LocalPlatform` (prints to terminal, persists state to `~/.codecanary/state/`).

## Adding a new LLM provider

Create `internal/review/provider_<name>.go`. Your file does two things: implements `ModelProvider` and registers the factory via `init()`.

### 1. Register a `ProviderFactory`

```go
func init() {
    providers["myprovider"] = ProviderFactory{
        New:      newMyProvider,
        Validate: validateMyProvider,
        Pricing: []PricingEntry{
            // More specific substrings first — first match wins.
            {"my-model-large", modelPricing{InputPerMTok: 3, OutputPerMTok: 15, CacheWritePerMTok: 3.75, CacheReadPerMTok: 0.30}},
            {"my-model-small", modelPricing{InputPerMTok: 1, OutputPerMTok: 5, CacheWritePerMTok: 1.25, CacheReadPerMTok: 0.10}},
        },
        SuggestedReviewModel: "my-model-large",
        SuggestedTriageModel: "my-model-small",
    }
}
```

- `Pricing` entries use substring matching against model names. If your provider reports cost directly (like the Claude CLI), omit pricing entries.
- `Validate` runs during config validation. Use it to enforce constraints (e.g., `api_base` format, allowed model names).

### 2. Implement `ModelProvider`

```go
type ModelProvider interface {
    Run(ctx context.Context, prompt string, opts RunOpts) (*providerResult, error)
}
```

`Run` receives the full prompt and returns a `providerResult` with the response text and a `CallUsage` struct (input/output/cache tokens, cost, duration). See `provider_openai.go` for a minimal example.

If your provider uses an OpenAI-compatible chat completions API, reuse the shared `doChat` helper and types from `provider_compat.go`.

### 3. Run tests

```sh
go test ./... && go vet ./...
```

## Adding a new platform

Implement the `ReviewPlatform` interface and wire it in the CLI. See `platform_github.go` and `platform_local.go` for reference.

## Key dependencies

- `spf13/cobra` — CLI framework
- `charmbracelet/huh` — terminal form builder (setup wizard)
- `zalando/go-keyring` — OS keychain (with file-based fallback)
- `bmatcuk/doublestar` — glob pattern matching for ignore rules
- `gopkg.in/yaml.v3` — config parsing
