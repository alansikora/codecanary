package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alansikora/codecanary/internal/credentials"
)

// cliModelAliases are the Claude CLI's model aliases; each follows the
// latest model of its family.
var cliModelAliases = map[string]bool{"haiku": true, "sonnet": true, "opus": true, "fable": true}

// cliModelIDRe matches a full Claude model ID (claude-sonnet-5-5,
// claude-haiku-4-5-20251001). A pattern instead of a list, so a new model
// doesn't need a codecanary release; the CLI rejects IDs that don't exist.
// It still keeps out flag-shaped values and other vendors' IDs.
var cliModelIDRe = regexp.MustCompile(`^claude-[a-z0-9]+(-[a-z0-9]+)*$`)

func init() {
	providers["claude"] = ProviderFactory{
		New:      newClaudeCLIProvider,
		Validate: validateClaude,
		// No pricing entries — the Claude CLI reports cost directly.
		SuggestedReviewModel: "sonnet",
		SuggestedTriageModel: "haiku",
		AppRequirement: &AppRequirement{
			Name:       "Claude",
			AppSlug:    "claude",
			InstallURL: "https://github.com/apps/claude/installations/new",
		},
		OAuthConfig: &OAuthConfig{
			ClientID:     "9d1c250a-e61b-44d9-88ed-5944d1962f5e",
			AuthorizeURL: "https://claude.ai/oauth/authorize",
			TokenURL:     "https://platform.claude.com/v1/oauth/token",
			Scope:        "user:inference",
		},
		Fix: &FixCapability{
			DefaultModel:    "opus",
			CoAuthorTrailer: "Co-authored-by: Claude <noreply@anthropic.com>",
			Preflight:       claudeFixPreflight,
		},
	}
}

// claudeFixPreflight checks that the Claude CLI the fix runs is on PATH.
func claudeFixPreflight(mc *ModelConfig) error {
	path := mc.ClaudePath.orDefault()[0]
	if _, err := exec.LookPath(path); err != nil {
		return fmt.Errorf("claude binary %q not found: %w", path, err)
	}
	return nil
}

func validateClaude(mc *ModelConfig) error {
	if mc.Model != "" && !cliModelAliases[mc.Model] && !cliModelIDRe.MatchString(mc.Model) {
		return fmt.Errorf("invalid model %q for claude provider (use an alias — haiku, sonnet, opus, fable — or a full model ID such as claude-sonnet-5-5)", mc.Model)
	}
	return nil
}

// claudeCLIProvider implements ModelProvider using the Claude CLI binary.
// Requires the `claude` binary in PATH and an OAuth token.
type claudeCLIProvider struct {
	model        string
	advisorModel string // optional advisor model — enables the Claude CLI server-side advisor tool via --settings and the experimental env gate
	env          []string
	extraArgs    []string // from ClaudeArgs; appended after all managed flags
	binaryPath   string   // resolved Claude CLI binary path; never empty
	// leadArgs are the arguments a list-form claude_path puts after the
	// program, before everything else on the command line (see argv).
	leadArgs []string
	// reviewTools, when non-empty, replaces the default `--tools ""` arg with
	// `--tools <reviewTools>` so the LLM can use Read/Grep/Glob to verify
	// hypotheses during a single Run call, and switches on the confinement in
	// claudeToolUseArgs. Empty preserves the historical single-shot behaviour.
	// See ReviewConfig.ClaudeReviewTools.
	reviewTools string
	// workDir is the directory the CLI runs in when reviewTools is set: the
	// repository root, which is the only working directory the file tools may
	// read. Empty when tools are off (the CLI inherits codecanary's cwd).
	workDir string
	// writable marks the fix model: reviewTools then includes Edit and Write,
	// which claudeSettings pre-approves inside workDir, outside
	// protectedWritePaths. See enableFixTools.
	writable bool
	// effort is the CLI's --effort level; empty leaves the CLI default.
	effort string
	// stallAfter overrides claudeStallAfter; tests shorten it.
	stallAfter time.Duration
	// exec, when set, lets the reviewer run commands (claude_review_exec):
	// each Run clones execTree from workDir's repository into a throwaway
	// workspace and runs the CLI there under a generated sandbox. See
	// enableExec and provider_claude_exec.go. execErr, when set, is why
	// execution was asked for but can't be had; Run returns it.
	exec     *ClaudeExecConfig
	execTree string
	execErr  error
	// execRun is the workspace of the run in progress, set on the copy of
	// the provider that one Run works with (runExec); nil otherwise.
	execRun *claudeExecWorkspace
	// execNoticeOnce prints execNotice before the first call with execution
	// on; copies of the provider share it, so a review prints it once.
	execNoticeOnce *sync.Once
	// deniedEnv are the variables denied to sandboxed commands in that run.
	deniedEnv []string
}

// claudeAdvisorEnableEnvVar is the Claude CLI env var that opts into the
// experimental advisor tool. Surfaced as a constant so the implementation and
// tests stay aligned with the name baked into the claude binary.
const claudeAdvisorEnableEnvVar = "CLAUDE_CODE_ENABLE_EXPERIMENTAL_ADVISOR_TOOL"

// claudeOAuthEnvVar is the environment variable the Claude CLI reads for OAuth tokens.
const claudeOAuthEnvVar = "CLAUDE_CODE_OAUTH_TOKEN"

func newClaudeCLIProvider(mc *ModelConfig, env []string) ModelProvider {
	command := mc.ClaudePath.orDefault()
	// Map CODECANARY_PROVIDER_SECRET → CLAUDE_CODE_OAUTH_TOKEN so the Claude CLI
	// can authenticate using the OAuth token obtained during `codecanary setup`.
	env = scrubClaudeEnv(injectClaudeOAuthToken(env))
	if mc.AdvisorModel != "" {
		env = injectClaudeAdvisorGate(env)
	}
	p := &claudeCLIProvider{
		model:        mc.Model,
		advisorModel: mc.AdvisorModel,
		env:          env,
		extraArgs:    mc.ClaudeArgs,
		binaryPath:   command[0],
		leadArgs:     command[1:],
		effort:       mc.Effort,
	}
	switch {
	case mc.EditFiles:
		// The fix never runs commands, whatever else mc says.
		p.enableFixTools(gitRepoRoot())
	case mc.ClaudeReviewExec.On():
		p.enableExec(mc.ClaudeReviewExec, mc.WorkspaceTree, gitRepoRoot())
	case mc.ClaudeReviewTools != "":
		p.enableReviewTools(mc.ClaudeReviewTools, gitRepoRoot())
	}
	return p
}

// claudeFixTools are the tools the fix model gets: the reviewer's read-only
// file tools plus Edit and Write. Never Bash or a network tool — the fix runs
// on the PR head with the provider secret in its environment, so the code it
// reads is untrusted input, exactly as for the reviewer.
const claudeFixTools = "Read,Grep,Glob,Edit,Write"

// enableFixTools turns on the fix model's tools, under the same confinement
// as the reviewer's (enableReviewTools) and failing closed the same way. With
// tools refused, Run still works but the model can't edit; the fix then finds
// no changes and commits nothing.
func (p *claudeCLIProvider) enableFixTools(repoRoot string) {
	p.enableReviewTools(claudeFixTools, repoRoot)
	p.writable = p.reviewTools != ""
}

// enableReviewTools turns on reviewer tool use, confined to repoRoot. It fails
// closed: when the confinement root is unknown, or a user --settings in
// claude_args would displace the generated deny rules (Validate rejects that
// combination, so this is a second line), the review stays tool-less.
func (p *claudeCLIProvider) enableReviewTools(tools, repoRoot string) {
	switch {
	case repoRoot == "":
		Stderrf(ansiYellow, "Warning: claude_review_tools ignored — not inside a git repository, so there is no root to confine file reads to.\n")
	case hasFlag(p.extraArgs, "--settings"):
		Stderrf(ansiYellow, "Warning: claude_review_tools ignored — --settings in claude_args would replace the deny rules that confine file reads.\n")
	default:
		p.reviewTools = tools
		p.workDir = repoRoot
		p.binaryPath = absIfRelativePath(p.binaryPath)
	}
}

// enableExec turns on command execution for the reviewer (claude_review_exec):
// the file tools plus Bash, confined as enableReviewTools confines them, with
// the sandbox claudeExecSandbox describes on top. It fails closed the other
// way from enableReviewTools: what can't be set up safely becomes execErr,
// and the review fails instead of running without the sandbox or without the
// commands the config asked for.
func (p *claudeCLIProvider) enableExec(cfg *ClaudeExecConfig, tree, repoRoot string) {
	switch {
	case repoRoot == "":
		p.execErr = errClaudeExecUnusable("not inside a git repository, so there is no tree to clone")
	case tree == "":
		p.execErr = errClaudeExecUnusable("this review has no working-tree snapshot to clone (commands run only on a local review)")
	case hasFlag(p.extraArgs, "--settings"):
		p.execErr = errClaudeExecUnusable("--settings in claude_args would replace the generated sandbox settings")
	default:
		p.reviewTools = claudeExecTools
		p.workDir = repoRoot
		p.binaryPath = absIfRelativePath(p.binaryPath)
		p.exec = cfg
		p.execTree = tree
		p.execNoticeOnce = new(sync.Once)
	}
}

// absIfRelativePath makes a relative path that names a file (contains a
// separator, like ./bin/claude) absolute against the current directory, so it
// still resolves once the CLI runs from the repo root. A bare command name
// ("claude") is left for PATH lookup, which doesn't depend on the directory.
func absIfRelativePath(path string) string {
	if filepath.IsAbs(path) || !strings.ContainsRune(path, filepath.Separator) {
		return path
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// claudeScrubbedEnvKeys are credentials the Claude CLI subprocess never needs.
// The CLI authenticates with CLAUDE_CODE_OAUTH_TOKEN (injected from
// CODECANARY_PROVIDER_SECRET above), so the original secret is a duplicate,
// and GitHub tokens are only used by codecanary itself. Keeping them out of
// the child's environment means nothing the CLI runs or reads can echo them.
var claudeScrubbedEnvKeys = map[string]bool{
	credentials.EnvVar:        true,
	"GITHUB_TOKEN":            true,
	"GH_TOKEN":                true,
	"CODECANARY_GITHUB_TOKEN": true,
}

// scrubClaudeEnv returns a copy of env without claudeScrubbedEnvKeys. It never
// mutates the caller's slice, which is shared with the triage provider.
func scrubClaudeEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if claudeScrubbedEnvKeys[key] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// injectClaudeAdvisorGate sets CLAUDE_CODE_ENABLE_EXPERIMENTAL_ADVISOR_TOOL=1
// so the Claude CLI activates its server-side advisor tool. Preserves any
// caller-provided value for the same variable.
func injectClaudeAdvisorGate(env []string) []string {
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if key == claudeAdvisorEnableEnvVar {
			return env
		}
	}
	return append(env, claudeAdvisorEnableEnvVar+"=1")
}

// hasFlag reports whether args contains the given flag in either `--name` or
// `--name=value` form. Used to avoid stomping on user-provided values in
// claude_args.
func hasFlag(args []string, flag string) bool {
	prefix := flag + "="
	for _, a := range args {
		if a == flag || strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

// injectClaudeOAuthToken copies CODECANARY_PROVIDER_SECRET into
// CLAUDE_CODE_OAUTH_TOKEN when the latter is not already set.
func injectClaudeOAuthToken(env []string) []string {
	var secret string
	hasOAuth := false
	for _, e := range env {
		key, val, _ := strings.Cut(e, "=")
		if key == claudeOAuthEnvVar {
			hasOAuth = true
			break
		}
		if key == credentials.EnvVar {
			secret = val
		}
	}
	if !hasOAuth && secret != "" {
		env = append(env, claudeOAuthEnvVar+"="+secret)
	}
	return env
}

// claudeIsolationArgs keep the CLI from loading Claude Code configuration out
// of the directory it runs in. In CI that directory is the PR head checkout,
// so a PR could otherwise ship a .claude/settings.json (hooks that run shell
// commands, an env block, apiKeyHelper, permission rules) or a .mcp.json whose
// servers `claude -p` connects without asking — all with the provider secret
// in the environment, and regardless of --tools. Per the Claude Code docs:
//   - --setting-sources user: read neither the project's settings files nor
//     its .mcp.json (https://code.claude.com/docs/en/permissions#what-runs-before-you-trust-a-folder)
//   - --strict-mcp-config: only MCP servers from --mcp-config (none unless the
//     operator passes one via claude_args) (https://code.claude.com/docs/en/cli-reference)
//
// Hooks are also turned off via "disableAllHooks" in the generated --settings
// (see claudeSettings), which outranks every settings file but managed policy.
var claudeIsolationArgs = []string{"--setting-sources", "user", "--strict-mcp-config"}

// claudeReviewDenyRules are Read deny rules applied when the reviewer has file
// tools. Read rules cover Read, Grep, Glob and LSP, and a deny matches when
// either the requested path or the file a symlink resolves to matches, so a
// symlink committed in the PR cannot point the reviewer at these. They back up
// the working-directory confinement (claudeToolUseArgs) for the locations an
// injected prompt would go after: runner/process state, CLI and tool
// credentials, and the checkout's own git metadata and dotenv files.
// Deliberately not "~/**": on GitHub-hosted runners the checkout itself lives
// under $HOME (/home/runner/work/...), and deny always wins over allow.
var claudeReviewDenyRules = []string{
	"Read(//proc/**)",
	"Read(//sys/**)",
	"Read(//dev/**)",
	"Read(//etc/**)",
	"Read(//private/etc/**)",
	"Read(~/.claude/**)",
	"Read(~/.claude.json)",
	"Read(~/.codecanary/**)",
	"Read(~/.config/**)",
	"Read(~/.ssh/**)",
	"Read(~/.aws/**)",
	"Read(~/.gnupg/**)",
	"Read(~/.docker/**)",
	"Read(~/.kube/**)",
	"Read(~/.netrc)",
	"Read(~/.npmrc)",
	"Read(~/.git-credentials)",
	"Read(~/.gitconfig)",
	"Read(~/Library/**)",
	"Read(.git/**)",
	"Read(.env)",
	"Read(.env.*)",
}

// claudeWriteRules are the permission rules added for the fix model. Under
// --permission-mode dontAsk an edit that isn't pre-approved is denied, so
// Edit and Write are allowed outright — --restricted keeps them inside the
// working directory — and denied on protectedWritePaths, which the fix must
// never change. Edit rules cover every file-editing tool, and deny wins over
// allow. Read stays denied on claudeReviewDenyRules as for the reviewer.
func claudeWriteRules() (allow, deny []string) {
	allow = []string{"Edit", "Write"}
	for _, p := range protectedWritePaths {
		deny = append(deny, "Edit("+p+")")
	}
	return allow, deny
}

// claudeToolUseArgs confine the file tools when claude_review_tools is set:
//   - --restricted: confines the built-in file tools to the working
//     directories, loads only managed settings and --settings, refuses
//     bypassPermissions, and removes command and WebFetch tools unless named
//     in --tools (Claude Code v2.1.248+; older CLIs reject the flag, so the
//     review fails instead of running unconfined).
//   - --permission-mode dontAsk: anything that would prompt — such as a read
//     outside the working directories — is denied rather than auto-approved.
//     Pinned explicitly because a `-p` run's built-in default can be auto
//     mode, where out-of-directory reads run without a prompt.
//
// https://code.claude.com/docs/en/cli-reference,
// https://code.claude.com/docs/en/permission-modes#which-mode-a-session-starts-in
var claudeToolUseArgs = []string{"--restricted", "--permission-mode", "dontAsk"}

// claudeSettings builds the --settings JSON. Hooks are always disabled; with
// tools on, it also adds blockReadsOutsideWorkingDirectories (file tools refuse
// reads outside the working directories in every permission mode) and
// claudeReviewDenyRules. https://code.claude.com/docs/en/settings-reference
func (p *claudeCLIProvider) claudeSettings() map[string]any {
	settings := map[string]any{"disableAllHooks": true}
	if p.advisorModel != "" {
		settings["advisorModel"] = p.advisorModel
	}
	if p.reviewTools != "" {
		permissions := map[string]any{
			"blockReadsOutsideWorkingDirectories": true,
			"deny":                                claudeReviewDenyRules,
		}
		if p.writable {
			allow, deny := claudeWriteRules()
			permissions["allow"] = allow
			permissions["deny"] = append(slices.Clone(claudeReviewDenyRules), deny...)
		}
		if p.execRun != nil {
			permissions["allow"] = []string{"Bash"}
			permissions["deny"] = slices.Concat(claudeExecReviewDenyRules(),
				claudeExecReadDenyRules(p.execRun.hidden(lookupEnvVar(p.env, "CLAUDE_CONFIG_DIR"))),
				claudeExecDenyRules)
			settings["sandbox"] = claudeExecSandbox(p.execRun, lookupEnvVar(p.env, "CLAUDE_CONFIG_DIR"), claudeExecDomains(p.exec.AllowedDomains), p.deniedEnv)
		}
		settings["permissions"] = permissions
	}
	return settings
}

// buildArgs assembles the argv passed to the Claude CLI for a single Run call.
// Extracted from Run() so tests can verify managed-flag behaviour (the
// `--tools` allowlist and the isolation/confinement flags) without exec'ing
// the binary.
func (p *claudeCLIProvider) buildArgs(opts RunOpts) []string {
	// `--tools ""` disables all built-in tools (Bash, Read, Edit, etc.),
	// making the CLI a single-shot prompt-in/text-out call. When the caller
	// configured `claude_review_tools` (review-model only), pass that
	// allowlist through instead so the LLM can verify hypotheses (e.g.
	// `Read,Grep,Glob`) before emitting findings.
	// stream-json (which --print requires --verbose for) reports the CLI's API
	// retries as events, and --include-partial-messages adds an event per
	// streamed chunk, so a silent CLI is a stalled one; see claudeStream.
	args := []string{"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--no-session-persistence", "--tools", p.reviewTools}
	args = append(args, claudeIsolationArgs...)
	if p.reviewTools != "" {
		args = append(args, claudeToolUseArgs...)
	}
	if p.model != "" {
		args = append(args, "--model", p.model)
	}
	if p.effort != "" {
		args = append(args, "--effort", p.effort)
	}
	if p.execRun != nil {
		args = append(args, "--append-system-prompt", claudeExecSystemPrompt(p.exec.AllowedDomains))
	}
	if opts.MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", fmt.Sprintf("%.2f", opts.MaxBudgetUSD))
	}
	if hasFlag(p.extraArgs, "--settings") {
		// Only reachable without tools (enableReviewTools refuses otherwise).
		// The operator's settings replace ours; project hooks still stay out
		// via --setting-sources.
		if p.advisorModel != "" {
			Stderrf(ansiYellow, "Warning: advisor_model is ignored because --settings is set via claude_args — merge advisorModel into your settings JSON to use both.\n")
		}
	} else if data, err := json.Marshal(p.claudeSettings()); err == nil {
		// Inline JSON so we do not need a temp file.
		args = append(args, "--settings", string(data))
	}
	args = append(args, p.extraArgs...)
	return args
}

// argv is the command line after the program: claude_path's leading
// arguments, then buildArgs. claude_args stay last, inside buildArgs.
func (p *claudeCLIProvider) argv(opts RunOpts) []string {
	return slices.Concat(p.leadArgs, p.buildArgs(opts))
}

// claudeDefaultTimeout bounds a Claude CLI call when timeout_minutes is unset.
const claudeDefaultTimeout = 10 * time.Minute

// claudeStderrTail caps how much of the CLI's stderr is kept for error
// messages; the end is what explains a failure.
const claudeStderrTail = 4096

// claudeStallAfter is how long the CLI may go without a stream event before
// the call counts as stalled. While the model writes, events arrive several
// times a second; the longest normal silence is the wait for the first one.
// A stalled call is otherwise only ended by the timeout, minutes later.
const claudeStallAfter = 2 * time.Minute

func (p *claudeCLIProvider) Run(ctx context.Context, prompt string, opts RunOpts) (*providerResult, error) {
	if p.execErr != nil {
		return nil, p.execErr
	}
	if p.exec != nil {
		return p.runExec(ctx, prompt, opts)
	}
	return p.run(ctx, prompt, opts)
}

// runExec runs the call in a fresh throwaway clone of the reviewed tree,
// removed when the call ends, failed or not. It works on a copy of the
// provider, so calls that run at the same time each get their own clone.
func (p *claudeCLIProvider) runExec(ctx context.Context, prompt string, opts RunOpts) (*providerResult, error) {
	p.execNoticeOnce.Do(func() { Stderrf(ansiYellow, "%s", p.execNotice()) })
	ws, err := newReviewWorkspace(p.workDir, p.execTree)
	if err != nil {
		return nil, errClaudeExecUnusable(err.Error())
	}
	defer func() {
		if err := ws.Remove(); err != nil {
			Stderrf(ansiYellow, "Warning: could not remove the reviewer's throwaway clone %s: %v\n", ws.Dir, err)
		}
	}()
	return p.inWorkspace(ws).run(ctx, prompt, opts)
}

// inWorkspace returns a copy of the provider set up to run in ws: the CLI
// runs in the clone, with the environment and sandbox settings for it.
func (p *claudeCLIProvider) inWorkspace(ws *reviewWorkspace) *claudeCLIProvider {
	run := *p
	run.execRun = &claudeExecWorkspace{ws: ws, home: claudeHome(p.env), source: p.workDir}
	run.env, run.deniedEnv = claudeExecEnv(p.env, ws)
	run.workDir = ws.Clone
	return &run
}

// run is Run for one configured provider: the call, and one retry after a
// stall.
func (p *claudeCLIProvider) run(ctx context.Context, prompt string, opts RunOpts) (*providerResult, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = claudeDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stallAfter := p.stallAfter
	if stallAfter <= 0 {
		stallAfter = claudeStallAfter
	}

	// A stall before any tool ran left nothing behind, so the call is run
	// again, once. A second stall in a row is reported.
	res, stream, err := p.runOnce(ctx, prompt, opts, timeout, stallAfter)
	if stream.stalledOut && !stream.toolUsed && ctx.Err() == nil {
		Stderrf(ansiYellow, "Claude CLI sent nothing for %s %s — stopped it, retrying once.\n", stallAfter, stream.stallPoint())
		res, stream, err = p.runOnce(ctx, prompt, opts, timeout, stallAfter)
		if stream.stalledOut {
			err = stream.stalledError(stallAfter, true)
		}
	}
	return res, err
}

// runOnce runs the CLI once. ctx carries the call's overall timeout, which
// spans the retry; timeout is only for the message.
func (p *claudeCLIProvider) runOnce(ctx context.Context, prompt string, opts RunOpts, timeout, stallAfter time.Duration) (*providerResult, *claudeStream, error) {
	// abort stops the CLI early: on an API error not worth waiting out, or
	// when it stalls.
	abortCtx, abort := context.WithCancel(ctx)
	defer abort()

	if p.exec != nil && p.execRun == nil {
		// Only runExec's copy may run with execution on: it holds the sandbox.
		return nil, &claudeStream{}, errClaudeExecUnusable("no sandbox workspace was set up for this call")
	}
	cmd := exec.CommandContext(abortCtx, p.binaryPath, p.argv(opts)...)
	cmd.Env = p.env
	cmd.Dir = p.workDir // "" inherits codecanary's cwd
	cmd.Stdin = strings.NewReader(prompt)
	// Stdout and Stderr are writers, not pipes we read, so exec copies them
	// inside Wait, and WaitDelay bounds that copy: a child the CLI started
	// can hold the pipes open after the CLI is killed, and that must not turn
	// a timeout into a hang.
	cmd.WaitDelay = 5 * time.Second
	stream := &claudeStream{model: p.modelLabel(), abort: abort, watchSandbox: p.execRun != nil}
	stream.watch(stallAfter)
	cmd.Stdout = stream
	stderr := &tailBuffer{max: claudeStderrTail}
	cmd.Stderr = stderr
	err := cmd.Run()
	stream.flush()
	stream.idle.Stop()
	if stream.stalled.Load() {
		if stream.result != nil && !stream.result.IsError {
			// The CLI finished the call, then hung on its way out.
			return claudeProviderResult(stream.result), stream, nil
		}
		if stream.result == nil {
			stream.stalledOut = true
			stream.stderr = stderr.String()
			return nil, stream, stream.stalledError(stallAfter, false)
		}
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// The CLI exited 0; only a child it left behind held the pipes open.
		// What the CLI wrote is complete.
		err = nil
	}

	if stream.rejected != nil {
		return nil, stream, stream.rejectedError(p.modelLabel())
	}
	if stream.sandboxFailed != "" {
		return nil, stream, errClaudeSandboxUnavailable(stream.sandboxFailed)
	}
	if p.execRun != nil && err != nil && stream.result == nil {
		// failIfUnavailable: the CLI exits at startup, before any command.
		if detail := claudeSandboxFailure(stderr.String() + "\n" + stream.other.String()); detail != "" {
			return nil, stream, errClaudeSandboxUnavailable(detail)
		}
	}
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		return nil, stream, stream.timeoutError(timeout, stderr.String())
	}
	if stream.result != nil {
		if stream.result.IsError {
			return nil, stream, classifyProviderError("claude", stream.result.APIErrorStatus, stream.result.Result, string(stream.resultRaw))
		}
		if err == nil {
			return claudeProviderResult(stream.result), stream, nil
		}
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, stream, fmt.Errorf("claude failed: %s\n%s", stderr.String(), stream.other.String())
		}
		return nil, stream, fmt.Errorf("running claude: %w", err)
	}
	// No result event: treat the CLI's output as plain text.
	return &providerResult{Text: stream.other.String()}, stream, nil
}

// modelLabel names the model in messages; empty means the CLI's default.
func (p *claudeCLIProvider) modelLabel() string {
	if p.model == "" {
		return "the default model"
	}
	return p.model
}

func claudeProviderResult(resp *claudeJSONResponse) *providerResult {
	// Note: the Claude CLI result does not expose stop_reason, so we cannot
	// detect truncation here. The CLI manages its own output limits.
	result := &providerResult{
		Text: resp.Result,
		Usage: CallUsage{
			Model:             resp.firstModel(),
			InputTokens:       resp.Usage.InputTokens,
			OutputTokens:      resp.Usage.OutputTokens,
			CacheReadTokens:   resp.Usage.CacheReadInputTokens,
			CacheCreateTokens: resp.Usage.CacheCreationInputTokens,
			CostUSD:           resp.CostUSD,
			DurationMS:        resp.DurationMS,
		},
		DurationMS: resp.DurationMS,
	}
	for model, mu := range resp.ModelUsage {
		result.ModelUsages = append(result.ModelUsages, CallUsage{
			Model:             model,
			InputTokens:       mu.InputTokens,
			OutputTokens:      mu.OutputTokens,
			CacheReadTokens:   mu.CacheReadInputTokens,
			CacheCreateTokens: mu.CacheCreationInputTokens,
			CostUSD:           mu.CostUSD,
		})
	}
	return result
}

// claudeStreamEvent is the part of a stream-json line the provider reads:
// the event type, and for system/api_retry the error the CLI is retrying.
type claudeStreamEvent struct {
	Type         string `json:"type"`
	Subtype      string `json:"subtype"`
	Attempt      int    `json:"attempt"`
	MaxRetries   int    `json:"max_retries"`
	RetryDelayMS int    `json:"retry_delay_ms"`
	ErrorStatus  *int   `json:"error_status"`
	Error        string `json:"error"`
	Status       string `json:"status"` // system/status: what the CLI is doing
	Event        *struct {
		Type string `json:"type"`
	} `json:"event"` // stream_event: the API's streaming event
	Message *struct {
		// Content is a list of blocks, or a plain string; see countBlocks.
		Content json.RawMessage `json:"content"`
	} `json:"message"` // assistant and user messages
}

// label names the event for messages, e.g. "system/status requesting".
func (e *claudeStreamEvent) label() string {
	l := e.Type
	if e.Subtype != "" {
		l += "/" + e.Subtype
	}
	if e.Event != nil && e.Event.Type != "" {
		l += "/" + e.Event.Type
	}
	if e.Status != "" {
		l += " " + e.Status
	}
	return l
}

// countBlocks counts the message's content blocks of type typ: tool_use in
// an assistant message, tool_result in a user one. Content that isn't a
// list of blocks has none.
func (e *claudeStreamEvent) countBlocks(typ string) int {
	if e.Message == nil {
		return 0
	}
	var blocks []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) != nil {
		return 0
	}
	n := 0
	for _, b := range blocks {
		if b.Type == typ {
			n++
		}
	}
	return n
}

// describe renders an api_retry event's error, e.g. "429 rate_limit".
func (e *claudeStreamEvent) describe() string {
	what := e.Error
	if what == "" {
		what = "connection error"
	}
	if e.ErrorStatus != nil {
		return fmt.Sprintf("%d %s", *e.ErrorStatus, what)
	}
	return what
}

// claudeStream takes the CLI's stream-json output as its stdout and keeps
// what the provider needs from it. The CLI retries failed API calls on its
// own and, in --print mode, says nothing about it outside the stream: each
// retry is a system/api_retry event, which is logged here so a slow call
// shows why. A 429 stops the CLI through abort. The CLI's backoff on a 429
// adds up to more than any review timeout, and on a subscription a 429 means
// the plan's limit for that model is used up — it won't clear by waiting.
// The API providers fail on a 429 too.
//
// It also watches for a stall (see claudeStallAfter): every event restarts
// the idle timer, and when it runs out the CLI is stopped. A retry event
// adds its backoff to the wait. A tool the model runs can take minutes with
// no events, so the timer is off from a tool call to its result.
//
// exec writes to it from one goroutine; read its fields after Wait returns.
type claudeStream struct {
	model string // for messages, see modelLabel
	abort func() // stops the CLI

	stallAfter   time.Duration
	idle         *time.Timer // nil when not watching
	stalled      atomic.Bool // set by idle when it runs out
	started      time.Time
	lastEvent    string    // label of the latest event
	lastEventAt  time.Time // when it arrived
	toolsRunning int       // tool calls not yet answered by a result
	toolUsed     bool      // a tool was called, so the call can't just be rerun
	stalledOut   bool      // the CLI was stopped for a stall, with no result
	stderr       string    // the CLI's stderr tail, kept on a stall

	result    *claudeJSONResponse // the final result event, if one arrived
	resultRaw []byte
	lastRetry *claudeStreamEvent // the latest api_retry event
	rejected  *claudeStreamEvent // the 429 that made us stop the CLI
	other     bytes.Buffer       // lines that aren't stream events
	partial   []byte             // an incomplete last line

	// watchSandbox, set when the reviewer runs commands, stops the CLI on
	// the first tool result that says the sandbox is unavailable, and
	// sandboxFailed keeps that line: the review must not go on without it.
	watchSandbox  bool
	sandboxFailed string
}

// Write handles each complete line and keeps the rest for the next write.
func (s *claudeStream) Write(p []byte) (int, error) {
	s.partial = append(s.partial, p...)
	for {
		i := bytes.IndexByte(s.partial, '\n')
		if i < 0 {
			break
		}
		s.handleLine(bytes.TrimSpace(s.partial[:i]))
		s.partial = s.partial[i+1:]
	}
	return len(p), nil
}

// watch starts the idle timer.
func (s *claudeStream) watch(after time.Duration) {
	s.stallAfter = after
	s.started = time.Now()
	s.idle = time.AfterFunc(after, func() {
		s.stalled.Store(true)
		s.abort()
	})
}

// sawEvent restarts the idle timer, or stops it while a tool runs. extra
// lengthens the wait, for a retry's backoff.
func (s *claudeStream) sawEvent(ev *claudeStreamEvent, extra time.Duration) {
	s.lastEvent = ev.label()
	s.lastEventAt = time.Now()
	// Counted, not flagged: the model can call several tools at once, and
	// the first result must not restart the timer while another still runs.
	switch ev.Type {
	case "assistant":
		if n := ev.countBlocks("tool_use"); n > 0 {
			s.toolUsed = true
			s.toolsRunning += n
		}
	case "user":
		s.toolsRunning = max(0, s.toolsRunning-ev.countBlocks("tool_result"))
	}
	if s.idle == nil {
		return
	}
	if s.toolsRunning > 0 {
		s.idle.Stop()
		return
	}
	s.idle.Reset(s.stallAfter + extra)
}

// stallPoint says where the CLI went quiet, for messages.
func (s *claudeStream) stallPoint() string {
	if s.lastEvent == "" {
		return "(it sent no events at all)"
	}
	return fmt.Sprintf("(last event: %s, %s into the call)", s.lastEvent, s.lastEventAt.Sub(s.started).Round(time.Second))
}

// stalledError says the CLI stalled and, when it said why, why. It reads
// "timed out" so the status line files it as a timeout.
func (s *claudeStream) stalledError(after time.Duration, retried bool) error {
	msg := fmt.Sprintf("claude timed out: the CLI sent nothing for %s %s", after, s.stallPoint())
	if retried {
		msg += ", on the retry too"
	}
	if s.lastRetry != nil {
		msg += fmt.Sprintf("; it was retrying an API error (%s, retry %d/%d)", s.lastRetry.describe(), s.lastRetry.Attempt, s.lastRetry.MaxRetries)
	}
	if stderr := strings.TrimSpace(s.stderr); stderr != "" {
		msg += "\nclaude stderr:\n" + stderr
	}
	return errors.New(msg)
}

// flush handles a last line that had no newline.
func (s *claudeStream) flush() {
	s.handleLine(bytes.TrimSpace(s.partial))
	s.partial = nil
}

func (s *claudeStream) handleLine(line []byte) {
	if len(line) == 0 {
		return
	}
	var ev claudeStreamEvent
	if line[0] != '{' || json.Unmarshal(line, &ev) != nil || ev.Type == "" {
		s.other.Write(line)
		s.other.WriteByte('\n')
		return
	}
	var extra time.Duration
	if ev.Type == "system" && ev.Subtype == "api_retry" {
		extra = time.Duration(ev.RetryDelayMS) * time.Millisecond
	}
	s.sawEvent(&ev, extra)
	if s.watchSandbox && ev.Type == "user" && s.sandboxFailed == "" {
		for _, text := range ev.toolResultErrors() {
			if detail := claudeSandboxFailure(text); detail != "" {
				s.sandboxFailed = detail
				s.abort()
				return
			}
		}
	}
	switch {
	case ev.Type == "result":
		var resp claudeJSONResponse
		if json.Unmarshal(line, &resp) == nil {
			s.result = &resp
			s.resultRaw = line
		}
	case ev.Type == "system" && ev.Subtype == "api_retry":
		s.lastRetry = &ev
		if ev.ErrorStatus != nil && *ev.ErrorStatus == 429 {
			if s.rejected == nil {
				s.rejected = &ev
				Stderrf(ansiYellow, "Claude API returned %s for %s — stopping the CLI instead of waiting out its retries.\n", ev.describe(), s.model)
				s.abort()
			}
			return
		}
		Stderrf(ansiYellow, "Claude API error (%s) for %s — CLI retry %d/%d in %s.\n",
			ev.describe(), s.model, ev.Attempt, ev.MaxRetries, (time.Duration(ev.RetryDelayMS) * time.Millisecond).Round(100*time.Millisecond))
	}
}

func (s *claudeStream) rejectedError(model string) error {
	msg := fmt.Sprintf("the API returned %s for %s; stopped the CLI instead of waiting out its retries", s.rejected.describe(), model)
	return classifyProviderError("claude", 429, msg, "")
}

// timeoutError says the call timed out and, when the CLI said why, why.
func (s *claudeStream) timeoutError(timeout time.Duration, stderr string) error {
	msg := fmt.Sprintf("claude timed out after %s", timeout)
	if s.lastRetry != nil {
		msg += fmt.Sprintf("; the CLI was retrying an API error (%s, retry %d/%d)", s.lastRetry.describe(), s.lastRetry.Attempt, s.lastRetry.MaxRetries)
	}
	if stderr = strings.TrimSpace(stderr); stderr != "" {
		msg += "\nclaude stderr:\n" + stderr
	}
	return errors.New(msg)
}

// tailBuffer is an io.Writer that keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.buf) }
