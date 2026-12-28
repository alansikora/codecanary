package review

import (
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"gopkg.in/yaml.v3"
)

// isValidURL checks that a string looks like an HTTP(S) URL.
func isValidURL(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://")
}

type ReviewConfig struct {
	Version      int           `yaml:"version"`
	Rules        []Rule        `yaml:"-"`
	Context      string        `yaml:"-"`
	Ignore       []string      `yaml:"-"`
	MaxFileSize  int           `yaml:"max_file_size"`   // per-file content limit in bytes (default 100KB)
	MaxTotalSize int           `yaml:"max_total_size"`  // total file content limit in bytes (default 500KB)
	MaxDiffSize  int           `yaml:"max_diff_size"`   // diff size limit in bytes for the review prompt (default 300KB)
	MaxBudgetUSD float64       `yaml:"max_budget_usd"`  // per-invocation spending limit in USD (default 0 = unlimited)
	TimeoutMins  int           `yaml:"timeout_minutes"` // per-invocation timeout in minutes (0 = the provider default: 10 for claude, 5 for the API providers)
	ReviewModel  string        `yaml:"review_model"`    // model for main review (required)
	TriageModel  string        `yaml:"triage_model"`    // model for thread re-evaluation (required)
	AdvisorModel string        `yaml:"advisor_model"`   // optional advisor model for mid-generation strategic guidance (anthropic & claude providers only)
	Provider     string        `yaml:"provider"`        // "anthropic", "openai", "openrouter", or "claude"
	APIBase      string        `yaml:"api_base"`        // override base URL (openai provider only)
	APIKeyEnv    string        `yaml:"api_key_env"`     // env var name for API key (default depends on provider)
	ClaudeArgs   []string      `yaml:"claude_args"`     // extra args passed to the Claude CLI binary (claude provider only)
	ClaudePath   ClaudeCommand `yaml:"claude_path"`     // the Claude CLI, or a program and its leading arguments (default: "claude")
	// ClaudeReviewTools, when non-empty, enables the listed tools for the
	// review model (claude provider only): a comma-separated list of tool
	// names passed to the Claude CLI's `--tools` flag (e.g. "Read,Grep,Glob").
	// Empty (the default) preserves the historical single-shot behaviour with
	// `--tools ""`. Only Read, Grep and Glob are accepted — see
	// claudeReadOnlyTools; the CLI's "default" is rejected because it enables
	// write and exec tools too. The provider confines those tools to the
	// repository root (see claudeToolUseArgs in provider_claude.go). They let
	// the reviewer verify hypotheses (is this helper defined elsewhere? do the
	// callers still match?) without writing, executing or reaching the network.
	// Triage stays single-shot regardless — only the review-model invocation
	// gets tools.
	ClaudeReviewTools string `yaml:"claude_review_tools"`
	// ClaudeReviewExec lets the local reviewer run commands (claude provider
	// only), inside Claude Code's sandbox, in a throwaway clone of the tree
	// under review. Off by default, and honoured only on a local review from
	// a config the caller trusts; see ClaudeExecConfig.
	ClaudeReviewExec *ClaudeExecConfig `yaml:"claude_review_exec"`
	Evaluation       *EvaluationConfig `yaml:"evaluation"`
	// ReviewOn picks which pull request events review in GitHub mode: "push"
	// (the default, also "") reviews every push; "ready" reviews when the PR
	// opens, reopens or turns ready for review, and skips pushes to a PR that
	// is already ready (move it to draft and back to ready for a new review).
	// Thread replies are evaluated either way.
	ReviewOn string `yaml:"review_on"`
	// Fix configures the CI fix job (`codecanary fix`), which applies or
	// refutes a review's findings and pushes the result. Nil or
	// enabled: false (the default) leaves the fix to the developer.
	Fix *FixConfig `yaml:"fix"`
	// StatusContext names the commit status the review posts (default
	// DefaultStatusContext).
	StatusContext string `yaml:"status_context"`
	// Tiers maps a PR label to how PRs carrying it are reviewed; DefaultTier
	// applies to a PR with no tier label or more than one. See policy.go.
	Tiers       map[string]TierConfig `yaml:"tiers"`
	DefaultTier string                `yaml:"default_tier"`
	// Intent reviews the diff against the PR body's intent section.
	Intent *IntentConfig `yaml:"intent"`
	// ContextFiles loads extra rule files when changed files match a path.
	ContextFiles []ContextFilesRule `yaml:"context_files"`
	// ResolveAcceptedReplies resolves a thread when triage accepts the
	// author's reply (dismissed, acknowledged, rebutted) instead of keeping
	// it open, and answers a reply it does not accept once.
	ResolveAcceptedReplies bool `yaml:"resolve_accepted_replies"`
}

// ClaudeCommand is claude_path: the program that runs the Claude CLI, then
// arguments placed before everything codecanary passes it. In YAML it is a
// string (the program alone, never split on spaces, since a path may hold
// them) or a list (the program, then its leading arguments), so a launcher
// that picks an account or profile can stand in for the CLI:
// [my-launcher, work-profile]. Empty means "claude" on PATH.
type ClaudeCommand []string

// UnmarshalYAML reads claude_path in either form. An empty string is unset,
// as before; an empty list or an empty element is an error.
func (c *ClaudeCommand) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		var s string
		if err := n.Decode(&s); err != nil {
			return err
		}
		*c = nil
		if s != "" {
			*c = ClaudeCommand{s}
		}
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := n.Decode(&list); err != nil {
			return err
		}
		if len(list) == 0 {
			return fmt.Errorf("claude_path is an empty list; give the program first, then its arguments, e.g. [my-launcher, work-profile]")
		}
		for i, arg := range list {
			if strings.TrimSpace(arg) == "" {
				return fmt.Errorf("claude_path[%d] is empty", i)
			}
		}
		*c = list
		return nil
	default:
		return fmt.Errorf("line %d: claude_path must be a path or a list of a program and its arguments", n.Line)
	}
}

// orDefault returns c, or the Claude CLI on PATH when c is unset. The first
// element of the result is the program to run.
func (c ClaudeCommand) orDefault() ClaudeCommand {
	if len(c) == 0 {
		return ClaudeCommand{"claude"}
	}
	return c
}

// ClaudeExecConfig is the `claude_review_exec:` block of config.yml. With
// Enabled the reviewer gets Bash next to Read, Grep and Glob, so it can prove
// a finding by running the code. The claude provider runs it in a throwaway
// clone of the reviewed tree, under a sandbox it generates for every run
// (see provider_claude_exec.go); where that sandbox can't start, the review
// fails. It is never honoured from an auto-discovered repository config
// (dropUntrustedKeys), under --post or the GitHub Action (GithubPlatform's
// LoadRules) or in the fix job (RunFix): see dropExec.
type ClaudeExecConfig struct {
	Enabled bool `yaml:"enabled"`
	// AllowedDomains extends the built-in package registry allowlist the
	// sandbox lets commands reach (claudeExecRegistries). Each entry is a
	// host, *.host for its subdomains, or 127.0.0.1:<port> for one port on
	// this machine.
	AllowedDomains []string `yaml:"allowed_domains"`
}

// ExecEnabled reports whether claude_review_exec is on.
func (c *ReviewConfig) ExecEnabled() bool {
	return c != nil && c.ClaudeReviewExec.On()
}

// On reports whether e is set and enabled.
func (e *ClaudeExecConfig) On() bool {
	return e != nil && e.Enabled
}

// dropExec turns claude_review_exec off, saying why, when it is on. The
// GitHub platform and the fix job call it: neither ever runs commands,
// whatever the config says.
func (c *ReviewConfig) dropExec(where string) {
	if !c.ExecEnabled() {
		return
	}
	c.ClaudeReviewExec = nil
	Stderrf(ansiYellow, "Warning: claude_review_exec ignored — %s never runs commands; it is for local reviews only.\n", where)
}

// validClaudeExecDomain matches a sandbox allowlist entry for a remote host:
// a host name, or *. followed by one (no scheme, port, path or other
// wildcard). It also matches addresses written with dots and digits, which
// claudeExecDomainProblem refuses first.
var validClaudeExecDomain = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// claudeExecLoopbackEntry matches 127.0.0.1 with a port, in its one accepted
// spelling (no leading zero); isClaudeExecLoopback checks the port's range.
var claudeExecLoopbackEntry = regexp.MustCompile(`^127\.0\.0\.1:([1-9][0-9]{0,4})$`)

// isClaudeExecLoopback reports whether an allowed_domains entry is
// 127.0.0.1:<port>, the only way to open something on this machine. The port
// is required: the sandbox reads 127.0.0.1 alone as every local port.
func isClaudeExecLoopback(d string) bool {
	m := claudeExecLoopbackEntry.FindStringSubmatch(d)
	if m == nil {
		return false
	}
	port, err := strconv.Atoi(m[1])
	return err == nil && port <= 65535
}

// claudeExecIPv4Host matches a host that URL parsers read as an IPv4 address:
// one whose last label is a number, decimal, octal or hexadecimal. It covers
// the short and odd spellings of loopback (127.1, 0177.0.0.1, 0x7f.1,
// 2130706433) that net.ParseIP doesn't take.
var claudeExecIPv4Host = regexp.MustCompile(`(^|\.)([0-9]+|0x[0-9a-f]*)$`)

// claudeExecLocalNames are names, and parents of names, that resolve to this
// machine: localhost, its mDNS name (<computer>.local) and what Docker
// Desktop writes to /etc/hosts. Any other name that resolves to loopback is
// left to the sandbox, which refuses the connection (checked against v2.1.356
// on macOS).
var claudeExecLocalNames = []string{"localhost", "localdomain", "local", "docker.internal"}

// isClaudeExecAddress reports whether an allowed_domains entry is an IP
// address in any spelling, or a name for this machine, with or without a
// port or a leading "*.".
func isClaudeExecAddress(d string) bool {
	d = strings.ToLower(strings.TrimPrefix(d, "*."))
	if strings.HasPrefix(d, "[") || net.ParseIP(d) != nil {
		return true
	}
	host, _, _ := strings.Cut(d, ":")
	host = strings.TrimSuffix(host, ".")
	if claudeExecIPv4Host.MatchString(host) {
		return true
	}
	return slices.ContainsFunc(claudeExecLocalNames, func(n string) bool {
		return host == n || strings.HasSuffix(host, "."+n)
	})
}

// claudeExecDomainProblem says what is wrong with an allowed_domains entry
// and what to write instead, "" when it is valid.
func claudeExecDomainProblem(d string) string {
	host, _, hasPort := strings.Cut(d, ":")
	switch {
	case isClaudeExecLoopback(d):
		return ""
	case isClaudeExecAddress(d):
		return "is an IP address or a name for this machine; to open one port on this machine use 127.0.0.1 with that port (1 to 65535), such as 127.0.0.1:8080; for anything else use a host name"
	case hasPort && validClaudeExecDomain.MatchString(host):
		return fmt.Sprintf("has a port, which only 127.0.0.1 takes; use %s", host)
	case !validClaudeExecDomain.MatchString(d):
		return "is not a host name; use a host such as registry.example.com, *.example.com for its subdomains, or 127.0.0.1:8080 for one port on this machine"
	}
	return ""
}

// validateExec checks claude_review_exec. Its allowed_domains are checked
// even while it is off, so a typo surfaces before someone turns it on.
func (c *ReviewConfig) validateExec() error {
	e := c.ClaudeReviewExec
	if e == nil {
		return nil
	}
	for _, d := range e.AllowedDomains {
		if problem := claudeExecDomainProblem(d); problem != "" {
			return fmt.Errorf("claude_review_exec.allowed_domains: %q %s", d, problem)
		}
	}
	return nil
}

// FixConfig is the `fix:` block of config.yml. See docs/review-flow.md
// ("The CI fix cycle") for how the limits are counted.
type FixConfig struct {
	Enabled bool `yaml:"enabled"`
	// Provider runs the fix; it must be one that can edit files (claude,
	// codex). Defaults to the review provider, so a repo can review with one
	// provider and fix with another.
	Provider string `yaml:"provider"`
	// Model is the fix provider's model (default: the provider's fix
	// default — opus for claude, the CLI's own default for codex).
	Model string `yaml:"model"`
	// MaxPerPush caps the fix commits since the last commit that is not a
	// CodeCanary fix, so a human push resets it (default 2).
	MaxPerPush int `yaml:"max_per_push"`
	// MaxPerPR caps the fix commits over the pull request's life (default 5).
	MaxPerPR int `yaml:"max_per_pr"`
	// FormatCommand runs on the files the fix changed, appended as
	// arguments, before the fix commits (e.g. [bin/format, --fix]). It runs
	// in a sandbox; see formatFixChanges.
	FormatCommand []string `yaml:"format_command"`
}

// Fix defaults.
const (
	defaultFixMaxPerPush = 2
	defaultFixMaxPerPR   = 5
)

// FixEnabled reports whether the CI fix job should run for this repo.
func (c *ReviewConfig) FixEnabled() bool {
	return c != nil && c.Fix != nil && c.Fix.Enabled
}

// EffectiveFixProvider returns fix.provider, defaulting to the review
// provider.
func (c *ReviewConfig) EffectiveFixProvider() string {
	if c == nil {
		return ""
	}
	if c.Fix != nil && c.Fix.Provider != "" {
		return c.Fix.Provider
	}
	return c.Provider
}

// EffectiveFixModel returns fix.model, defaulting to the fix provider's
// DefaultModel (empty: the provider picks).
func (c *ReviewConfig) EffectiveFixModel() string {
	if c != nil && c.Fix != nil && c.Fix.Model != "" {
		return c.Fix.Model
	}
	if fc := fixCapability(c.EffectiveFixProvider()); fc != nil {
		return fc.DefaultModel
	}
	return ""
}

// FixFormatCommand returns fix.format_command, nil when unset.
func (c *ReviewConfig) FixFormatCommand() []string {
	if c == nil || c.Fix == nil {
		return nil
	}
	return c.Fix.FormatCommand
}

// EffectiveFixLimits returns fix.max_per_push and fix.max_per_pr, with
// their defaults for unset (zero) values.
func (c *ReviewConfig) EffectiveFixLimits() (perPush, perPR int) {
	perPush, perPR = defaultFixMaxPerPush, defaultFixMaxPerPR
	if c != nil && c.Fix != nil {
		if c.Fix.MaxPerPush > 0 {
			perPush = c.Fix.MaxPerPush
		}
		if c.Fix.MaxPerPR > 0 {
			perPR = c.Fix.MaxPerPR
		}
	}
	return perPush, perPR
}

// Valid ReviewOn values.
const (
	ReviewOnPush  = "push"
	ReviewOnReady = "ready"
)

// ModelConfig holds the provider and model settings needed to construct a
// single ModelProvider instance. Used internally to build review and triage
// providers from the flat ReviewConfig fields.
type ModelConfig struct {
	Provider     string
	Model        string
	AdvisorModel string // optional advisor model; when set, enables the server-side advisor tool (anthropic & claude providers only)
	APIBase      string
	APIKeyEnv    string
	ClaudeArgs   []string      // forwarded to claudeCLIProvider; ignored by other providers
	ClaudePath   ClaudeCommand // forwarded to claudeCLIProvider; empty means "claude"
	// ClaudeReviewTools, when non-empty, replaces the default `--tools ""`
	// argument the claude provider uses to disable built-in tools. Set only on
	// the review provider (not triage). See ReviewConfig.ClaudeReviewTools.
	ClaudeReviewTools string
	// EditFiles builds the fix provider: the model may read and edit files in
	// the repository root, under the provider's confinement (see
	// FixCapability). Set only by RunFix, on a provider with a Fix capability.
	EditFiles bool
	// ClaudeReviewExec, when on, lets the review model run commands under the
	// claude provider's sandbox, in a throwaway clone of WorkspaceTree. Set
	// only on the review provider (not triage, never the fix). See
	// ReviewConfig.ClaudeReviewExec.
	ClaudeReviewExec *ClaudeExecConfig
	// WorkspaceTree is the git tree object of the change under review, when
	// the platform reviews a working-tree snapshot (local reviews); empty
	// otherwise. A provider that runs the reviewer in a copy of the change
	// checks out this tree.
	WorkspaceTree string
	// Effort is the model's reasoning effort (the Claude CLI's --effort,
	// Codex's model_reasoning_effort); empty leaves the provider default.
	Effort string
}

// EvaluationConfig holds per-evaluation-type settings for re-evaluation prompts.
type EvaluationConfig struct {
	CodeChange EvalTypeConfig `yaml:"code_change"`
	Reply      EvalTypeConfig `yaml:"reply"`
}

// EvalTypeConfig holds settings for a specific evaluation type.
type EvalTypeConfig struct {
	Context string `yaml:"context"`
}

// EffectiveMaxFileSize returns the per-file size limit, defaulting to 100KB.
func (c *ReviewConfig) EffectiveMaxFileSize() int {
	if c != nil && c.MaxFileSize > 0 {
		return c.MaxFileSize
	}
	return 100 * 1024
}

// EffectiveMaxTotalSize returns the total file content limit, defaulting to 500KB.
func (c *ReviewConfig) EffectiveMaxTotalSize() int {
	if c != nil && c.MaxTotalSize > 0 {
		return c.MaxTotalSize
	}
	return 500 * 1024
}

// EffectiveMaxDiffSize returns the diff size limit for the review prompt,
// defaulting to 300KB. Together with max_total_size this keeps the prompt
// within a typical 200K-token context window.
func (c *ReviewConfig) EffectiveMaxDiffSize() int {
	if c != nil && c.MaxDiffSize > 0 {
		return c.MaxDiffSize
	}
	return 300 * 1024
}

// EffectiveTimeout returns the per-invocation timeout. Returns 0 when
// timeout_minutes is not explicitly set, letting the provider choose its own
// default (e.g. 10m for the Claude CLI, 5m for direct API calls).
func (c *ReviewConfig) EffectiveTimeout() time.Duration {
	if c != nil && c.TimeoutMins > 0 {
		return time.Duration(c.TimeoutMins) * time.Minute
	}
	return 0
}

type Rule struct {
	ID           string   `yaml:"id"`
	Description  string   `yaml:"description"`
	Severity     string   `yaml:"severity"` // One of: critical, bug, warning, suggestion, nitpick
	Paths        []string `yaml:"paths"`
	ExcludePaths []string `yaml:"exclude_paths"`
}

// AppliesToFiles reports whether the rule should be enforced on a review
// covering the given file set. A rule with no Paths applies to any file. A
// rule with Paths applies when at least one file matches any include glob
// and no file-narrowing is needed — ExcludePaths only filter out files that
// would otherwise match. The check short-circuits on the first matching
// file, so the cost is O(files × patterns) in the worst case and usually
// much less. Returns true only when at least one included file survives the
// exclude filter.
//
// An empty file list is treated as "unknown" and returns true — matching the
// defensive behavior of FilterRules. Silently dropping path-scoped rules in
// the unknown case could cause a soft-fail that's hard to debug.
func (r Rule) AppliesToFiles(files []string) bool {
	if len(r.Paths) == 0 {
		return true
	}
	if len(files) == 0 {
		return true
	}
	for _, f := range files {
		if !matchesAny(f, r.Paths) {
			continue
		}
		if matchesAny(f, r.ExcludePaths) {
			continue
		}
		return true
	}
	return false
}

// FilterRules returns the rules applicable to the given file set. Preserves
// input order so severity-sorted configs render predictably.
func FilterRules(rules []Rule, files []string) []Rule {
	if len(files) == 0 {
		return rules
	}
	out := make([]Rule, 0, len(rules))
	for _, r := range rules {
		if r.AppliesToFiles(files) {
			out = append(out, r)
		}
	}
	return out
}

// matchesAny reports whether path matches any of the glob patterns.
// Patterns must be written in full-path form using doublestar globs — e.g.
// `**/*.rb` to match any `.rb` file at any depth, or `app/**/*.rb` to scope
// to a subtree. Bare-filename patterns like `*.rb` only match files at the
// repo root; users who want "any .rb file" should write `**/*.rb`.
//
// Intentionally stricter than matchesIgnore (github.go): rule path-scoping
// demands unambiguous matching, since a basename fallback can silently
// expand a path-scoped pattern to unrelated directories.
func matchesAny(path string, patterns []string) bool {
	for _, pat := range patterns {
		if matched, _ := doublestar.Match(pat, path); matched {
			return true
		}
	}
	return false
}

// validSeverities is the set of allowed severity values for rules,
// derived from the canonical severityLevels slice in formatter.go.
var validSeverities = func() map[string]bool {
	m := make(map[string]bool, len(severityLevels))
	for _, s := range severityLevels {
		m[s] = true
	}
	return m
}()

// Validate checks that config field values are within expected ranges.
func (c *ReviewConfig) Validate() error {
	if c.Version != 0 && c.Version != 1 {
		return fmt.Errorf("unsupported config version: %d", c.Version)
	}
	if c.MaxFileSize < 0 {
		return fmt.Errorf("max_file_size must be non-negative, got %d", c.MaxFileSize)
	}
	if c.MaxTotalSize < 0 {
		return fmt.Errorf("max_total_size must be non-negative, got %d", c.MaxTotalSize)
	}
	if c.MaxDiffSize < 0 {
		return fmt.Errorf("max_diff_size must be non-negative, got %d", c.MaxDiffSize)
	}
	if c.TimeoutMins < 0 {
		return fmt.Errorf("timeout_minutes must be non-negative, got %d", c.TimeoutMins)
	}
	if c.MaxBudgetUSD < 0 {
		return fmt.Errorf("max_budget_usd must be non-negative, got %f", c.MaxBudgetUSD)
	}
	if c.ReviewOn != "" && c.ReviewOn != ReviewOnPush && c.ReviewOn != ReviewOnReady {
		return fmt.Errorf("invalid review_on %q (valid: %s, %s)", c.ReviewOn, ReviewOnPush, ReviewOnReady)
	}
	if c.Provider == "" {
		return fmt.Errorf("provider is required (valid: %s)", strings.Join(reviewProviderNames(), ", "))
	}
	if c.ReviewModel == "" {
		return fmt.Errorf("review_model is required — set the model used for code review")
	}
	if c.TriageModel == "" {
		return fmt.Errorf("triage_model is required — set the model used for thread re-evaluation")
	}
	pf, ok := providers[c.Provider]
	if !ok {
		return fmt.Errorf("invalid provider %q (valid: %s)", c.Provider, strings.Join(reviewProviderNames(), ", "))
	}
	if pf.FixOnly {
		return fmt.Errorf("provider %q can only run the fix — set it as fix.provider and review with one of: %s", c.Provider, strings.Join(reviewProviderNames(), ", "))
	}
	if pf.Validate != nil {
		mc := &ModelConfig{Provider: c.Provider, Model: c.ReviewModel, APIBase: c.APIBase, APIKeyEnv: c.APIKeyEnv}
		if err := pf.Validate(mc); err != nil {
			return err
		}
		// Also validate the triage model.
		triageMC := &ModelConfig{Provider: c.Provider, Model: c.TriageModel, APIBase: c.APIBase, APIKeyEnv: c.APIKeyEnv}
		if err := pf.Validate(triageMC); err != nil {
			return err
		}
	}
	if c.AdvisorModel != "" {
		if c.Provider != "anthropic" && c.Provider != "claude" {
			return fmt.Errorf("advisor_model is only supported by the anthropic and claude providers, not %q", c.Provider)
		}
		if err := validateAdvisorPairing(c.ReviewModel, c.AdvisorModel); err != nil {
			return err
		}
	}
	if c.Provider == "claude" {
		for _, arg := range c.ClaudeArgs {
			if !strings.HasPrefix(arg, "-") {
				return fmt.Errorf("claude_args: %q is not a flag; use --flag=value form to avoid positional argument injection", arg)
			}
			name := arg
			if i := strings.IndexByte(arg, '='); i >= 0 {
				name = arg[:i]
			}
			if claudeReservedArgs[name] {
				return fmt.Errorf("claude_args: %q is managed by codecanary and cannot be overridden", arg)
			}
			if c.ClaudeReviewTools != "" && claudeToolUseConflictingArgs[name] {
				return fmt.Errorf("claude_args: %q cannot be combined with claude_review_tools — codecanary generates the permission settings that confine the reviewer's file access", arg)
			}
			if c.ExecEnabled() && (claudeToolUseConflictingArgs[name] || name == "--append-system-prompt" || name == "--append-system-prompt-file") {
				return fmt.Errorf("claude_args: %q cannot be combined with claude_review_exec — codecanary generates the sandbox and permission settings that confine the commands the reviewer runs", arg)
			}
		}
		if err := validateClaudeReviewTools(c.ClaudeReviewTools); err != nil {
			return err
		}
	} else if fixesWithClaude := c.FixEnabled() && c.EffectiveFixProvider() == "claude"; len(c.ClaudeArgs) > 0 || (len(c.ClaudePath) > 0 && !fixesWithClaude) {
		// claude_path still locates the Claude CLI when it runs the fix.
		Stderrf(ansiYellow, "Warning: claude_args and claude_path are ignored for provider %q\n", c.Provider)
	}
	if c.ClaudeReviewTools != "" && c.Provider != "claude" {
		Stderrf(ansiYellow, "Warning: claude_review_tools is ignored for provider %q (claude provider only)\n", c.Provider)
	}
	if err := c.validateExec(); err != nil {
		return err
	}
	if c.ExecEnabled() && c.Provider != "claude" {
		Stderrf(ansiYellow, "Warning: claude_review_exec is ignored for provider %q (claude provider only)\n", c.Provider)
	}
	if err := c.validateFix(); err != nil {
		return err
	}
	if err := c.validatePolicy(); err != nil {
		return err
	}
	for i, r := range c.Rules {
		if r.Severity != "" && !validSeverities[r.Severity] {
			return fmt.Errorf("rule %d (%q): invalid severity %q", i, r.ID, r.Severity)
		}
	}
	return nil
}

// validateFix checks the fix: block. The limits are checked even while the
// fix is disabled, so a typo surfaces before someone turns it on.
func (c *ReviewConfig) validateFix() error {
	if c.Fix == nil {
		return nil
	}
	if c.Fix.MaxPerPush < 0 {
		return fmt.Errorf("fix.max_per_push must be non-negative, got %d", c.Fix.MaxPerPush)
	}
	if c.Fix.MaxPerPR < 0 {
		return fmt.Errorf("fix.max_per_pr must be non-negative, got %d", c.Fix.MaxPerPR)
	}
	for i, arg := range c.Fix.FormatCommand {
		if strings.TrimSpace(arg) == "" {
			return fmt.Errorf("fix.format_command[%d] is empty", i)
		}
	}
	if !c.Fix.Enabled {
		return nil
	}
	// Under review_on: ready a push to a ready PR is not reviewed, so a fix
	// commit would never get the review that checks it.
	if c.ReviewOn != "" && c.ReviewOn != ReviewOnPush {
		return fmt.Errorf("fix.enabled requires review_on: %s — under review_on: %s a fix push would never be reviewed", ReviewOnPush, c.ReviewOn)
	}
	// The fix edits files, which only a provider with a Fix capability can do.
	name := c.EffectiveFixProvider()
	pf, ok := providers[name]
	switch {
	case !ok:
		return fmt.Errorf("invalid fix.provider %q (valid: %s)", name, strings.Join(fixProviderNames(), ", "))
	case pf.Fix == nil && c.Fix.Provider == "":
		return fmt.Errorf("fix.enabled: provider %q can't edit files — set fix.provider to one that can (%s)", name, strings.Join(fixProviderNames(), ", "))
	case pf.Fix == nil:
		return fmt.Errorf("fix.provider %q can't edit files (valid: %s)", name, strings.Join(fixProviderNames(), ", "))
	}
	if pf.Validate != nil {
		if err := pf.Validate(&ModelConfig{Provider: name, Model: c.Fix.Model}); err != nil {
			return fmt.Errorf("fix.model: %w", err)
		}
	}
	return nil
}

// ReviewPolicy holds review-behavior fields that can live in a separate
// review.yml file alongside config.yml. When review.yml exists, its
// values override the corresponding fields in config.yml.
type ReviewPolicy struct {
	Rules   []Rule   `yaml:"rules"`
	Context string   `yaml:"context"`
	Ignore  []string `yaml:"ignore"`
	// ConfirmFixes turns on per-finding confirmation in the codecanary-fix
	// skill: it shows its triage and asks which findings to apply instead of
	// acting on its own judgment. Valid only in review.local.yml — it is the
	// preference of whoever runs the skill, not a team policy, and the
	// review itself never reads it. Reported by `codecanary mode`.
	ConfirmFixes bool `yaml:"confirm_fixes"`
}

// ConfirmFixes reports confirm_fixes from the repo's review.local.yml,
// found by walking up from the current directory. False when there is no
// such file.
func ConfirmFixes() (bool, error) {
	policy, err := findRepoPolicyFile("review.local.yml", "")
	if err != nil || policy == nil {
		return false, err
	}
	return policy.ConfirmFixes, nil
}

// claudeReadOnlyTools are the Claude CLI tools the reviewer may be granted.
// The reviewer runs under `pull_request_target` with the PR's own head checked
// out and a provider secret in its environment, so the PR content is untrusted
// input that can try to steer the model. Only local, read-only file tools are
// allowed, and the provider confines them to the repository root (see
// claudeToolUseArgs). Tools that write or execute (Bash, Edit, Write, ...) would
// let PR content act on the runner; network tools (WebFetch, WebSearch) would
// give an injected prompt a channel to send what it read off the runner, so
// they are excluded too.
var claudeReadOnlyTools = map[string]bool{
	"Read": true,
	"Grep": true,
	"Glob": true,
}

// parseClaudeReviewTools splits claude_review_tools into its tool names,
// rejecting flag-shaped values (which would be passed as the `--tools`
// argument and silently misinterpreted) and tools that can write or execute —
// including the CLI's "default", which enables all of them. Empty is valid and
// preserves the single-shot `--tools ""` behaviour.
//
// This is the single place that knows the field's format: Validate calls it to
// reject bad config, and NormalizeClaudeReviewTools calls it to produce the
// value actually handed to the CLI.
func parseClaudeReviewTools(tools string) ([]string, error) {
	if strings.TrimSpace(tools) == "" {
		return nil, nil
	}
	allowed := slices.Sorted(maps.Keys(claudeReadOnlyTools))
	parts := strings.Split(tools, ",")
	out := make([]string, 0, len(parts))
	for _, name := range parts {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("claude_review_tools: empty tool name in %q; use a comma-separated list like \"Read,Grep,Glob\"", tools)
		}
		if strings.HasPrefix(name, "-") {
			return nil, fmt.Errorf("claude_review_tools: %q is a flag, not a tool name; the value is passed as the argument to --tools", name)
		}
		if !claudeReadOnlyTools[name] {
			return nil, fmt.Errorf("claude_review_tools: %q is not an allowed reviewer tool; the reviewer runs against untrusted PR code, so only the read-only local file tools %s are allowed", name, strings.Join(allowed, ", "))
		}
		out = append(out, name)
	}
	return out, nil
}

func validateClaudeReviewTools(tools string) error {
	_, err := parseClaudeReviewTools(tools)
	return err
}

// NormalizeClaudeReviewTools returns the canonical `--tools` argument for a
// validated claude_review_tools value: tool names with surrounding whitespace
// stripped. Returns "" for an empty or invalid value, which the Claude provider
// reads as "no tools" — the safe direction, and unreachable in practice because
// Validate rejects invalid values before the provider is built.
func NormalizeClaudeReviewTools(tools string) string {
	parsed, err := parseClaudeReviewTools(tools)
	if err != nil {
		return ""
	}
	return strings.Join(parsed, ",")
}

// claudeReservedArgs are flags codecanary always controls; users cannot override them via claude_args.
// --setting-sources and --strict-mcp-config are reserved because the provider
// relies on them to keep a checked-out PR's own Claude Code configuration
// (hooks, env, MCP servers, permission rules) from loading — see
// claudeIsolationArgs in provider_claude.go.
var claudeReservedArgs = map[string]bool{
	"--print":                  true,
	"--output-format":          true,
	"--no-session-persistence": true,
	"--model":                  true,
	"--max-budget-usd":         true,
	"--tools":                  true,
	"--setting-sources":        true,
	"--strict-mcp-config":      true,
}

// claudeToolUseConflictingArgs are claude_args that are fine for a tool-less
// review but would loosen or replace the confinement codecanary applies when
// claude_review_tools is set: extra working directories, pre-approved tool
// rules, a different permission mode, or a user --settings that would displace
// the generated deny rules.
var claudeToolUseConflictingArgs = map[string]bool{
	"--add-dir":                            true,
	"--allowedTools":                       true,
	"--allowed-tools":                      true,
	"--settings":                           true,
	"--permission-mode":                    true,
	"--permission-prompt-tool":             true,
	"--dangerously-skip-permissions":       true,
	"--allow-dangerously-skip-permissions": true,
}

// safeSlugSegment matches valid owner/repo name characters (GitHub-compatible).
var safeSlugSegment = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`)

// RepoSlug returns "owner/repo" derived from the git remote origin URL
// of the current working directory. Supports HTTPS, SSH, and SCP-style URLs.
func RepoSlug() (string, error) {
	out, err := exec.Command("git", "remote", "get-url", "origin").Output()
	if err != nil {
		return "", fmt.Errorf("could not detect git remote: %w (are you in a git repo with an origin remote?)", err)
	}
	return parseRepoSlugURL(strings.TrimSpace(string(out)))
}

// parseRepoSlugURL extracts "owner/repo" from a git remote URL. Split out
// from RepoSlug so it's unit-testable without needing a real git repo.
func parseRepoSlugURL(url string) (string, error) {
	// SCP-style (no ://): git@github.com:owner/repo.git
	if !strings.Contains(url, "://") {
		if i := strings.Index(url, ":"); i >= 0 {
			url = url[i+1:]
		}
	} else {
		// HTTPS/SSH: strip scheme + host, keep path
		url = url[strings.Index(url, "://")+3:]
		if k := strings.Index(url, "/"); k >= 0 {
			url = url[k+1:]
		}
	}
	url = strings.TrimSuffix(url, ".git")

	parts := strings.SplitN(url, "/", 3)
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("could not parse owner/repo from remote origin")
	}
	owner, repo := parts[0], parts[1]
	if !safeSlugSegment.MatchString(owner) || !safeSlugSegment.MatchString(repo) {
		return "", fmt.Errorf("unsafe characters in repo slug %q/%q", owner, repo)
	}
	return owner + "/" + repo, nil
}

// LocalConfigPath returns the path to the per-repo local config at
// ~/.codecanary/repos/<owner>/<repo>/config.yml. Each repo gets its
// own config so different repos can use different providers/models.
func LocalConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("could not determine home directory: %w", err)
	}
	slug, err := RepoSlug()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".codecanary", "repos", slug, "config.yml"), nil
}

// findPolicyFile looks for a review policy file by name. It first checks
// the directory of the given config path (covers the case where config
// is in .codecanary/), then walks up from cwd looking for
// .codecanary/<filename> (covers the case where config is in ~/.codecanary/).
// Returns nil (no error) if the file is not found.
func findPolicyFile(configPath, filename string, walkRepo bool) (*ReviewPolicy, error) {
	// Try adjacent to the config file first.
	adjacent := filepath.Join(filepath.Dir(configPath), filename)
	if policy, err := loadReviewPolicyFile(adjacent); policy != nil || err != nil || !walkRepo {
		return policy, err
	}
	return findRepoPolicyFile(filename, adjacent)
}

// findRepoPolicyFile walks up from cwd looking for .codecanary/<filename>,
// skipping the path in skip (already checked by the caller). Returns nil
// (no error) if the file is not found.
func findRepoPolicyFile(filename, skip string) (*ReviewPolicy, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, nil
	}
	for {
		policyPath := filepath.Join(dir, ".codecanary", filename)
		if policyPath != skip { // avoid re-checking
			if policy, err := loadReviewPolicyFile(policyPath); policy != nil || err != nil {
				return policy, err
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return nil, nil
}

// mergeLocalPolicy appends the local policy fields onto the base policy.
// Context is concatenated (newline-separated), Rules and Ignore are appended.
// If base is nil, the local policy is used as-is and vice versa.
func mergeLocalPolicy(base, local *ReviewPolicy) *ReviewPolicy {
	if local == nil {
		return base
	}
	if base == nil {
		return local
	}
	merged := &ReviewPolicy{}
	merged.Context = base.Context
	if local.Context != "" {
		if merged.Context != "" {
			merged.Context = strings.TrimRight(merged.Context, "\n") + "\n" + local.Context
		} else {
			merged.Context = local.Context
		}
	}

	merged.Rules = make([]Rule, 0, len(base.Rules)+len(local.Rules))
	merged.Rules = append(merged.Rules, base.Rules...)
	merged.Rules = append(merged.Rules, local.Rules...)

	merged.Ignore = make([]string, 0, len(base.Ignore)+len(local.Ignore))
	merged.Ignore = append(merged.Ignore, base.Ignore...)
	merged.Ignore = append(merged.Ignore, local.Ignore...)

	return merged
}

func loadReviewPolicyFile(path string) (*ReviewPolicy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading review policy: %w", err)
	}
	var policy ReviewPolicy
	if err := yaml.Unmarshal(data, &policy); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", filepath.Base(path), err)
	}
	return &policy, nil
}

// LoadConfig reads and parses a review config YAML file from the given path.
// It also discovers the project's review.yml by walking up from cwd; if
// present, its rules, context, and ignore fields override config.yml.
func LoadConfig(path string) (*ReviewConfig, error) {
	return loadConfig(path, true)
}

// loadConfig reads the config at path. Policy files are looked up next to
// it and, when walkRepo is set, in the .codecanary/ directories above the
// current directory. A config read from a copy of the base branch passes
// walkRepo false, so a policy file missing on the base is never filled in
// from the PR's checkout.
func loadConfig(path string, walkRepo bool) (*ReviewConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}

	var cfg ReviewConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config file: %w", err)
	}

	// Merge optional review policy files (rules, context, ignore) from repo.
	// review.local.yml fields are appended on top of review.yml.
	policy, err := findPolicyFile(path, "review.yml", walkRepo)
	if err != nil {
		return nil, err
	}
	localPolicy, err := findPolicyFile(path, "review.local.yml", walkRepo)
	if err != nil {
		return nil, err
	}
	if policy != nil && policy.ConfirmFixes {
		return nil, fmt.Errorf("invalid config: confirm_fixes in review.yml: it is a personal setting for the codecanary-fix skill — set it in review.local.yml")
	}

	merged := mergeLocalPolicy(policy, localPolicy)
	if merged != nil {
		cfg.Rules = merged.Rules
		cfg.Context = merged.Context
		cfg.Ignore = merged.Ignore
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	return &cfg, nil
}

// FindRepoConfig walks up from the current directory looking for the
// repo-level config at .codecanary/config.yml (or legacy .codecanary.yml).
func FindRepoConfig() (string, error) {
	return findRepoConfigWithin("")
}

// findRepoConfigWithin is FindRepoConfig with the walk stopping at root
// (inclusive) when root is not empty. An unbounded walk reaches the home
// directory for a clone under it, and an ancestor's config is not the
// repository's.
func findRepoConfigWithin(root string) (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getting working directory: %w", err)
	}
	realRoot := ""
	if root != "" {
		realRoot, _ = filepath.EvalSymlinks(root)
	}

	for {
		newPath := filepath.Join(dir, ".codecanary", "config.yml")
		if _, err := os.Stat(newPath); err == nil {
			return newPath, nil
		}

		legacyPath := filepath.Join(dir, ".codecanary.yml")
		if _, err := os.Stat(legacyPath); err == nil {
			Stderrf(ansiYellow, "Warning: .codecanary.yml is deprecated — move to .codecanary/config.yml\n")
			return legacyPath, nil
		}

		if realRoot != "" {
			if real, err := filepath.EvalSymlinks(dir); err != nil || real == realRoot {
				break
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	return "", fmt.Errorf("no .codecanary/config.yml found")
}

// dropUntrustedKeys clears the keys of a config found by searching the
// repository (not passed with -c) that choose what the local run executes or
// where it sends the stored provider secret: claude_path and claude_args name
// a program and its command line, api_base and api_key_env point the secret at
// another host or variable, fix.format_command is a command line. A cloned
// third-party repository could otherwise set them just by being reviewed. It
// warns once, naming the keys that were set.
func (c *ReviewConfig) dropUntrustedKeys(path string) {
	var dropped []string
	if len(c.ClaudePath) > 0 {
		dropped = append(dropped, "claude_path")
		c.ClaudePath = nil
	}
	if len(c.ClaudeArgs) > 0 {
		dropped = append(dropped, "claude_args")
		c.ClaudeArgs = nil
	}
	if c.APIBase != "" {
		dropped = append(dropped, "api_base")
		c.APIBase = ""
	}
	if c.APIKeyEnv != "" {
		dropped = append(dropped, "api_key_env")
		c.APIKeyEnv = ""
	}
	if c.Fix != nil && len(c.Fix.FormatCommand) > 0 {
		dropped = append(dropped, "fix.format_command")
		c.Fix.FormatCommand = nil
	}
	if len(dropped) > 0 {
		Stderrf(ansiYellow, "Warning: ignoring %s from the repository config %s; pass -c %s to trust it in full\n", strings.Join(dropped, ", "), path, path)
	}
	// A cloned repository could otherwise turn on running commands for its
	// own review.
	c.dropUntrustedExec("the repository config", path)
}

// dropUntrustedExec turns claude_review_exec off, saying why, when it is on in
// a config the caller did not name: it is honoured only from a file passed
// with -c or the personal per-repo config. what names the kind of config.
func (c *ReviewConfig) dropUntrustedExec(what, path string) {
	if !c.ExecEnabled() {
		return
	}
	c.ClaudeReviewExec = nil
	Stderrf(ansiYellow, "Warning: ignoring claude_review_exec from %s %s: it lets the reviewer run commands, so it is honoured only from a config you trust (passed with -c, or your personal config for the repository); pass -c %s to trust it\n", what, path, path)
}

// configSource says where FindConfig found the config, which decides how far
// it is trusted (see LoadReviewConfig).
type configSource int

const (
	sourceRepoCI       configSource = iota // GitHub Actions: the repository's config
	sourcePersonal                         // ~/.codecanary/repos/<owner>/<repo>/config.yml
	sourceRepo                             // the clone's own .codecanary/config.yml, found by searching
	sourceLegacyGlobal                     // ~/.codecanary/config.yml
)

// findLocalRepoConfig returns the config inside the current git work tree.
// Outside a work tree there is none, and the legacy global file is never
// returned, even when the home directory is itself a work tree.
func findLocalRepoConfig() (string, error) {
	root := gitRepoRoot()
	if root == "" {
		return "", fmt.Errorf("not in a git work tree")
	}
	path, err := findRepoConfigWithin(root)
	if err != nil {
		return "", err
	}
	if home, herr := os.UserHomeDir(); herr == nil {
		a, e1 := filepath.EvalSymlinks(path)
		b, e2 := filepath.EvalSymlinks(filepath.Join(home, ".codecanary", "config.yml"))
		if e1 == nil && e2 == nil && a == b {
			return "", fmt.Errorf("the legacy global config is not a repository config")
		}
	}
	return path, nil
}

// FindConfig returns the config path for the current environment.
// In GitHub Actions it returns the repo-level .codecanary/config.yml.
// Otherwise, in order:
//  1. the personal per-repo config ~/.codecanary/repos/<owner>/<repo>/config.yml
//     (skipped when the repo has no owner/repo-shaped origin);
//  2. the repository's own .codecanary/config.yml (or legacy .codecanary.yml),
//     looked up no further than the git work tree's root;
//  3. the legacy global ~/.codecanary/config.yml, with a deprecation warning.
func FindConfig() (string, error) {
	path, _, err := findConfigSource()
	return path, err
}

// findConfigSource is FindConfig that also reports where the config came from.
func findConfigSource() (string, configSource, error) {
	if os.Getenv("GITHUB_ACTIONS") != "" {
		path, err := FindRepoConfig()
		return path, sourceRepoCI, err
	}

	localPath, localErr := LocalConfigPath()
	if localErr == nil {
		if _, err := os.Stat(localPath); err == nil {
			return localPath, sourcePersonal, nil
		}
	}

	if repoPath, err := findLocalRepoConfig(); err == nil {
		Stderrf(ansiCyan, "Using repository config %s\n", repoPath)
		return repoPath, sourceRepo, nil
	}

	if home, err := os.UserHomeDir(); err == nil {
		legacyPath := filepath.Join(home, ".codecanary", "config.yml")
		if _, err := os.Stat(legacyPath); err == nil {
			Stderrf(ansiYellow, "Warning: using legacy global config at %s\n", legacyPath)
			if localErr == nil {
				Stderrf(ansiYellow, "  Run `codecanary setup local` to create a per-repo config at %s\n", localPath)
			}
			return legacyPath, sourceLegacyGlobal, nil
		}
	}

	if localErr != nil {
		return "", 0, fmt.Errorf("no config found: add .codecanary/config.yml to the repository, or run `codecanary setup local` in a clone with a GitHub origin remote")
	}
	return "", 0, fmt.Errorf("no local config found at %s and no .codecanary/config.yml in the repository — run `codecanary setup local`", localPath)
}
