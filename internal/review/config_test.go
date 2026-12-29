package review

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEffectiveTimeout_Default(t *testing.T) {
	cfg := &ReviewConfig{}
	if got := cfg.EffectiveTimeout(); got != 0 {
		t.Errorf("EffectiveTimeout() = %v, want 0 (provider chooses default)", got)
	}
}

func TestEffectiveTimeout_NilConfig(t *testing.T) {
	var cfg *ReviewConfig
	if got := cfg.EffectiveTimeout(); got != 0 {
		t.Errorf("EffectiveTimeout() on nil = %v, want 0 (provider chooses default)", got)
	}
}

func TestEffectiveTimeout_Custom(t *testing.T) {
	cfg := &ReviewConfig{TimeoutMins: 10}
	if got := cfg.EffectiveTimeout(); got != 10*time.Minute {
		t.Errorf("EffectiveTimeout() = %v, want 10m", got)
	}
}

func TestEffectiveMaxFileSize_Default(t *testing.T) {
	cfg := &ReviewConfig{}
	if got := cfg.EffectiveMaxFileSize(); got != 100*1024 {
		t.Errorf("EffectiveMaxFileSize() = %d, want %d", got, 100*1024)
	}
}

func TestEffectiveMaxFileSize_Custom(t *testing.T) {
	cfg := &ReviewConfig{MaxFileSize: 50000}
	if got := cfg.EffectiveMaxFileSize(); got != 50000 {
		t.Errorf("EffectiveMaxFileSize() = %d, want 50000", got)
	}
}

func TestEffectiveMaxTotalSize_Default(t *testing.T) {
	cfg := &ReviewConfig{}
	if got := cfg.EffectiveMaxTotalSize(); got != 500*1024 {
		t.Errorf("EffectiveMaxTotalSize() = %d, want %d", got, 500*1024)
	}
}

func TestEffectiveMaxTotalSize_Custom(t *testing.T) {
	cfg := &ReviewConfig{MaxTotalSize: 200000}
	if got := cfg.EffectiveMaxTotalSize(); got != 200000 {
		t.Errorf("EffectiveMaxTotalSize() = %d, want 200000", got)
	}
}

func TestValidate_ReviewModelRequired(t *testing.T) {
	cfg := &ReviewConfig{Provider: "anthropic", TriageModel: "claude-haiku-4-5-20251001"}
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for missing review_model")
	}
}

func TestValidate_TriageModelRequired(t *testing.T) {
	cfg := &ReviewConfig{Provider: "anthropic", ReviewModel: "claude-sonnet-4-6"}
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for missing triage_model")
	}
}

func TestValidate_ProviderRequired(t *testing.T) {
	cfg := &ReviewConfig{}
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for missing provider")
	}
}

func TestValidate_InvalidProvider(t *testing.T) {
	cfg := &ReviewConfig{Provider: "gemini"}
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for invalid provider")
	}
}

func TestValidate_InvalidModelForClaude(t *testing.T) {
	cfg := &ReviewConfig{Provider: "claude", ReviewModel: "gpt-4", TriageModel: "haiku"}
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for invalid review_model on claude provider")
	}
	cfg = &ReviewConfig{Provider: "claude", ReviewModel: "sonnet", TriageModel: "invalid"}
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for invalid triage_model on claude provider")
	}
}

func TestValidate_AnyModelForAnthropic(t *testing.T) {
	cfg := &ReviewConfig{Provider: "anthropic", ReviewModel: "claude-opus-4-6", TriageModel: "anything"}
	if err := cfg.Validate(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestValidate_ClaudeArgsBlockedReserved(t *testing.T) {
	reserved := []string{"--print", "--output-format", "--no-session-persistence", "--model", "--max-budget-usd", "--tools"}
	for _, arg := range reserved {
		cfg := &ReviewConfig{Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku", ClaudeArgs: []string{arg}}
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected error for reserved arg %q", arg)
		}
		cfg2 := &ReviewConfig{Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku", ClaudeArgs: []string{arg + "=somevalue"}}
		if err := cfg2.Validate(); err == nil {
			t.Errorf("expected error for reserved arg %q (=value form)", arg)
		}
	}
}

func TestValidate_ClaudeArgsAllowed(t *testing.T) {
	cfg := &ReviewConfig{
		Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku",
		ClaudeArgs: []string{"--mcp-config=/path/to/config.json"},
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestValidate_ClaudeArgsPositionalRejected(t *testing.T) {
	cfg := &ReviewConfig{
		Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku",
		ClaudeArgs: []string{"--mcp-config", "/path/to/config.json"},
	}
	if err := cfg.Validate(); err == nil {
		t.Error("expected error for positional arg in claude_args")
	}
}

func TestValidate_ClaudeArgsNonClaudeProvider(t *testing.T) {
	cfg := &ReviewConfig{
		Provider: "anthropic", ReviewModel: "claude-sonnet-4-6", TriageModel: "claude-haiku-4-5-20251001",
		ClaudeArgs: []string{"--mcp-config", "/path/to/config.json"},
	}
	// Should not error — only warns to stderr.
	if err := cfg.Validate(); err != nil {
		t.Errorf("unexpected error for non-claude provider with claude_args: %v", err)
	}
}

func TestValidate_ClaudeReviewToolsClaude(t *testing.T) {
	cfg := &ReviewConfig{
		Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku",
		ClaudeReviewTools: "Read,Grep,Glob",
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

// The reviewer runs under pull_request_target with untrusted PR code on
// disk, so claude_review_tools must not be able to grant it write or exec
// reach — nor be silently misread as a flag.
func TestValidate_ClaudeReviewToolsRejectsUnsafeValues(t *testing.T) {
	cases := []struct {
		name  string
		tools string
		want  string
	}{
		{"write tool", "Read,Write", "not an allowed reviewer tool"},
		{"exec tool", "Bash", "not an allowed reviewer tool"},
		{"cli default enables everything", "default", "not an allowed reviewer tool"},
		// Network tools would give an injected prompt an exfiltration channel.
		{"web fetch", "Read,WebFetch", "not an allowed reviewer tool"},
		{"web search", "WebSearch", "not an allowed reviewer tool"},
		{"lsp spawns language servers", "LSP", "not an allowed reviewer tool"},
		{"notebook edit", "NotebookEdit", "not an allowed reviewer tool"},
		{"case matters", "read", "not an allowed reviewer tool"},
		{"flag-shaped value", "--tools=Bash", "is a flag, not a tool name"},
		{"empty entry", "Read,,Grep", "empty tool name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &ReviewConfig{
				Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku",
				ClaudeReviewTools: tc.tools,
			}
			err := cfg.Validate()
			if err == nil {
				t.Fatalf("expected claude_review_tools=%q to be rejected", tc.tools)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestValidate_ClaudeReviewToolsAcceptsReadOnlySet(t *testing.T) {
	cfg := &ReviewConfig{
		Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku",
		ClaudeReviewTools: "Read, Grep ,Glob",
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("read-only tool list should validate (whitespace tolerated): %v", err)
	}
	if got := NormalizeClaudeReviewTools(cfg.ClaudeReviewTools); got != "Read,Grep,Glob" {
		t.Errorf("NormalizeClaudeReviewTools = %q, want %q", got, "Read,Grep,Glob")
	}
}

// --setting-sources and --strict-mcp-config keep a PR's own .claude/ and
// .mcp.json from loading on every claude invocation, so claude_args may not
// override them — with or without claude_review_tools.
func TestValidate_ClaudeArgsIsolationFlagsReserved(t *testing.T) {
	for _, arg := range []string{"--setting-sources=user,project,local", "--strict-mcp-config"} {
		cfg := &ReviewConfig{
			Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku",
			ClaudeArgs: []string{arg},
		}
		err := cfg.Validate()
		if err == nil || !strings.Contains(err.Error(), "managed by codecanary") {
			t.Errorf("claude_args %q: want reserved-flag error, got %v", arg, err)
		}
	}
}

// Flags that would widen or replace the reviewer's file confinement are
// rejected only when tool use is on; without tools they stay usable (e.g.
// --settings, --allowedTools for operator-supplied MCP servers).
func TestValidate_ClaudeReviewToolsConflictingArgs(t *testing.T) {
	for _, arg := range []string{
		"--add-dir=/",
		"--allowedTools=Read(//**)",
		"--allowed-tools=Read",
		`--settings={"permissions":{}}`,
		"--permission-mode=bypassPermissions",
		"--permission-prompt-tool=mcp__x__y",
		"--dangerously-skip-permissions",
		"--allow-dangerously-skip-permissions",
	} {
		withTools := &ReviewConfig{
			Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku",
			ClaudeReviewTools: "Read,Grep,Glob",
			ClaudeArgs:        []string{arg},
		}
		err := withTools.Validate()
		if err == nil || !strings.Contains(err.Error(), "cannot be combined with claude_review_tools") {
			t.Errorf("claude_args %q with tools: want conflict error, got %v", arg, err)
		}
		withoutTools := &ReviewConfig{
			Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku",
			ClaudeArgs: []string{arg},
		}
		if err := withoutTools.Validate(); err != nil {
			t.Errorf("claude_args %q without tools: unexpected error %v", arg, err)
		}
	}
}

func TestValidate_ClaudeReviewToolsNonClaudeProvider(t *testing.T) {
	cfg := &ReviewConfig{
		Provider: "anthropic", ReviewModel: "claude-sonnet-4-6", TriageModel: "claude-haiku-4-5-20251001",
		ClaudeReviewTools: "Read,Grep,Glob",
	}
	// Should not error — only warns to stderr (claude-only setting).
	if err := cfg.Validate(); err != nil {
		t.Errorf("unexpected error for non-claude provider with claude_review_tools: %v", err)
	}
}

func TestValidate_ClaudePathNonClaudeProvider(t *testing.T) {
	cfg := &ReviewConfig{
		Provider: "anthropic", ReviewModel: "claude-sonnet-4-6", TriageModel: "claude-haiku-4-5-20251001",
		ClaudePath: ClaudeCommand{"/usr/local/bin/claude-beta"},
	}
	// Should not error — only warns to stderr.
	if err := cfg.Validate(); err != nil {
		t.Errorf("unexpected error for non-claude provider with claude_path: %v", err)
	}
}

func TestValidate_ClaudePathCustom(t *testing.T) {
	cfg := &ReviewConfig{
		Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku",
		ClaudePath: ClaudeCommand{"/usr/local/bin/claude-beta"},
	}
	if err := cfg.Validate(); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestValidate_ValidCLIModels(t *testing.T) {
	for _, m := range []string{"haiku", "sonnet", "opus"} {
		cfg := &ReviewConfig{Provider: "claude", ReviewModel: m, TriageModel: m}
		if err := cfg.Validate(); err != nil {
			t.Errorf("unexpected error for model %q: %v", m, err)
		}
	}
}

func TestValidate_ValidProviders(t *testing.T) {
	models := map[string][2]string{
		"anthropic":  {"claude-sonnet-4-6", "claude-haiku-4-5-20251001"},
		"openai":     {"gpt-5.4", "gpt-5.4-mini"},
		"openrouter": {"anthropic/claude-sonnet-4-6", "anthropic/claude-haiku-4-5-20251001"},
		"claude":     {"sonnet", "haiku"},
	}
	for _, p := range []string{"anthropic", "openai", "openrouter", "claude"} {
		m := models[p]
		cfg := &ReviewConfig{Provider: p, ReviewModel: m[0], TriageModel: m[1]}
		if err := cfg.Validate(); err != nil {
			t.Errorf("unexpected error for provider %q: %v", p, err)
		}
	}
}

func TestLoadConfig_BothModels(t *testing.T) {
	// Verify the ModelConfig type exists and can be constructed from ReviewConfig fields.
	cfg := &ReviewConfig{
		Provider:    "anthropic",
		ReviewModel: "claude-sonnet-4-6",
		TriageModel: "claude-haiku-4-5-20251001",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}

	mc := &ModelConfig{
		Provider: cfg.Provider,
		Model:    cfg.ReviewModel,
		APIBase:  cfg.APIBase,
	}
	if mc.Model != "claude-sonnet-4-6" {
		t.Errorf("ModelConfig.Model = %q, want %q", mc.Model, "claude-sonnet-4-6")
	}
}

func TestLoadConfig_WithReviewPolicy(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".codecanary")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("creating config dir: %v", err)
	}

	configYAML := `version: 1
provider: anthropic
review_model: claude-sonnet-4-6
triage_model: claude-haiku-4-5-20251001
`
	if err := os.WriteFile(filepath.Join(configDir, "config.yml"), []byte(configYAML), 0644); err != nil {
		t.Fatalf("writing config.yml: %v", err)
	}

	reviewYAML := `rules:
  - id: test-rule
    description: "Test rule"
    severity: warning
context: |
  Test project context.
ignore:
  - "dist/**"
`
	if err := os.WriteFile(filepath.Join(configDir, "review.yml"), []byte(reviewYAML), 0644); err != nil {
		t.Fatalf("writing review.yml: %v", err)
	}

	cfg, err := LoadConfig(filepath.Join(configDir, "config.yml"))
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if len(cfg.Rules) != 1 || cfg.Rules[0].ID != "test-rule" {
		t.Errorf("expected 1 rule with id 'test-rule', got %v", cfg.Rules)
	}
	if !strings.Contains(cfg.Context, "Test project") {
		t.Errorf("expected context from review.yml, got %q", cfg.Context)
	}
	if len(cfg.Ignore) != 1 || cfg.Ignore[0] != "dist/**" {
		t.Errorf("expected ignore from review.yml, got %v", cfg.Ignore)
	}
}

func TestLoadConfig_WithoutReviewPolicy(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".codecanary")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("creating config dir: %v", err)
	}

	configYAML := `version: 1
provider: anthropic
review_model: claude-sonnet-4-6
triage_model: claude-haiku-4-5-20251001
`
	if err := os.WriteFile(filepath.Join(configDir, "config.yml"), []byte(configYAML), 0644); err != nil {
		t.Fatalf("writing config.yml: %v", err)
	}

	cfg, err := LoadConfig(filepath.Join(configDir, "config.yml"))
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if len(cfg.Rules) != 0 {
		t.Errorf("expected no rules, got %v", cfg.Rules)
	}
}

func TestLoadConfig_ConfigYmlIgnoresReviewFields(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".codecanary")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("creating config dir: %v", err)
	}

	// config.yml with rules/context — should be ignored
	configYAML := `version: 1
provider: anthropic
review_model: claude-sonnet-4-6
triage_model: claude-haiku-4-5-20251001
context: "should be ignored"
rules:
  - id: ignored-rule
    description: "Should be ignored"
    severity: bug
`
	if err := os.WriteFile(filepath.Join(configDir, "config.yml"), []byte(configYAML), 0644); err != nil {
		t.Fatalf("writing config.yml: %v", err)
	}

	cfg, err := LoadConfig(filepath.Join(configDir, "config.yml"))
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if len(cfg.Rules) != 0 {
		t.Errorf("expected rules in config.yml to be ignored, got %v", cfg.Rules)
	}
	if cfg.Context != "" {
		t.Errorf("expected context in config.yml to be ignored, got %q", cfg.Context)
	}
}

func TestLoadConfig_WithReviewLocalPolicy(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".codecanary")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("creating config dir: %v", err)
	}

	configYAML := `version: 1
provider: anthropic
review_model: claude-sonnet-4-6
triage_model: claude-haiku-4-5-20251001
`
	reviewYAML := `rules:
  - id: team-rule
    description: "Team rule"
    severity: warning
context: |
  Team context.
ignore:
  - "dist/**"
`
	localYAML := `rules:
  - id: personal-rule
    description: "Personal rule"
    severity: nitpick
context: |
  Personal context.
ignore:
  - "docs/**"
`
	if err := os.WriteFile(filepath.Join(configDir, "config.yml"), []byte(configYAML), 0644); err != nil {
		t.Fatalf("writing config.yml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "review.yml"), []byte(reviewYAML), 0644); err != nil {
		t.Fatalf("writing review.yml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "review.local.yml"), []byte(localYAML), 0644); err != nil {
		t.Fatalf("writing review.local.yml: %v", err)
	}

	cfg, err := LoadConfig(filepath.Join(configDir, "config.yml"))
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	// Rules: should contain both team and personal rules, in order.
	if len(cfg.Rules) != 2 {
		t.Fatalf("expected 2 rules, got %d: %v", len(cfg.Rules), cfg.Rules)
	}
	if cfg.Rules[0].ID != "team-rule" {
		t.Errorf("expected first rule to be 'team-rule', got %q", cfg.Rules[0].ID)
	}
	if cfg.Rules[1].ID != "personal-rule" {
		t.Errorf("expected second rule to be 'personal-rule', got %q", cfg.Rules[1].ID)
	}

	// Context: should contain both contexts.
	if !strings.Contains(cfg.Context, "Team context") {
		t.Errorf("expected context to contain 'Team context', got %q", cfg.Context)
	}
	if !strings.Contains(cfg.Context, "Personal context") {
		t.Errorf("expected context to contain 'Personal context', got %q", cfg.Context)
	}

	// Ignore: should contain both patterns.
	if len(cfg.Ignore) != 2 {
		t.Fatalf("expected 2 ignore patterns, got %d: %v", len(cfg.Ignore), cfg.Ignore)
	}
	if cfg.Ignore[0] != "dist/**" {
		t.Errorf("expected first ignore to be 'dist/**', got %q", cfg.Ignore[0])
	}
	if cfg.Ignore[1] != "docs/**" {
		t.Errorf("expected second ignore to be 'docs/**', got %q", cfg.Ignore[1])
	}
}

func TestLoadConfig_WithReviewLocalPolicyOnly(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".codecanary")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("creating config dir: %v", err)
	}

	configYAML := `version: 1
provider: anthropic
review_model: claude-sonnet-4-6
triage_model: claude-haiku-4-5-20251001
`
	localYAML := `rules:
  - id: local-only-rule
    description: "Local only"
    severity: suggestion
context: |
  Local only context.
ignore:
  - "tmp/**"
`
	if err := os.WriteFile(filepath.Join(configDir, "config.yml"), []byte(configYAML), 0644); err != nil {
		t.Fatalf("writing config.yml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "review.local.yml"), []byte(localYAML), 0644); err != nil {
		t.Fatalf("writing review.local.yml: %v", err)
	}

	cfg, err := LoadConfig(filepath.Join(configDir, "config.yml"))
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if len(cfg.Rules) != 1 || cfg.Rules[0].ID != "local-only-rule" {
		t.Errorf("expected 1 rule 'local-only-rule', got %v", cfg.Rules)
	}
	if !strings.Contains(cfg.Context, "Local only context") {
		t.Errorf("expected context from review.local.yml, got %q", cfg.Context)
	}
	if len(cfg.Ignore) != 1 || cfg.Ignore[0] != "tmp/**" {
		t.Errorf("expected ignore from review.local.yml, got %v", cfg.Ignore)
	}
}

func TestLoadConfig_ReviewLocalPolicyEmptyFields(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".codecanary")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("creating config dir: %v", err)
	}

	configYAML := `version: 1
provider: anthropic
review_model: claude-sonnet-4-6
triage_model: claude-haiku-4-5-20251001
`
	reviewYAML := `rules:
  - id: team-rule
    description: "Team rule"
    severity: warning
context: |
  Team context.
ignore:
  - "dist/**"
`
	// Empty local policy — should not change anything.
	localYAML := `# empty local overrides
`
	if err := os.WriteFile(filepath.Join(configDir, "config.yml"), []byte(configYAML), 0644); err != nil {
		t.Fatalf("writing config.yml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "review.yml"), []byte(reviewYAML), 0644); err != nil {
		t.Fatalf("writing review.yml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "review.local.yml"), []byte(localYAML), 0644); err != nil {
		t.Fatalf("writing review.local.yml: %v", err)
	}

	cfg, err := LoadConfig(filepath.Join(configDir, "config.yml"))
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if len(cfg.Rules) != 1 || cfg.Rules[0].ID != "team-rule" {
		t.Errorf("expected original rules unchanged, got %v", cfg.Rules)
	}
	if !strings.Contains(cfg.Context, "Team context") {
		t.Errorf("expected original context unchanged, got %q", cfg.Context)
	}
	if len(cfg.Ignore) != 1 || cfg.Ignore[0] != "dist/**" {
		t.Errorf("expected original ignore unchanged, got %v", cfg.Ignore)
	}
}

func TestMergeLocalPolicy(t *testing.T) {
	t.Run("BothNil", func(t *testing.T) {
		if got := mergeLocalPolicy(nil, nil); got != nil {
			t.Errorf("expected nil, got %v", got)
		}
	})

	t.Run("NilBase", func(t *testing.T) {
		local := &ReviewPolicy{Context: "local", Rules: []Rule{{ID: "r1"}}, Ignore: []string{"a"}}
		got := mergeLocalPolicy(nil, local)
		if got != local {
			t.Errorf("expected local policy returned as-is")
		}
	})

	t.Run("NilLocal", func(t *testing.T) {
		base := &ReviewPolicy{Context: "base", Rules: []Rule{{ID: "r1"}}, Ignore: []string{"a"}}
		got := mergeLocalPolicy(base, nil)
		if got != base {
			t.Errorf("expected base policy returned as-is")
		}
	})

	t.Run("BothPresent", func(t *testing.T) {
		base := &ReviewPolicy{
			Context: "base context\n",
			Rules:   []Rule{{ID: "base-rule"}},
			Ignore:  []string{"base-ignore"},
		}
		local := &ReviewPolicy{
			Context: "local context\n",
			Rules:   []Rule{{ID: "local-rule"}},
			Ignore:  []string{"local-ignore"},
		}
		got := mergeLocalPolicy(base, local)
		if !strings.Contains(got.Context, "base context") || !strings.Contains(got.Context, "local context") {
			t.Errorf("expected merged context, got %q", got.Context)
		}
		if len(got.Rules) != 2 || got.Rules[0].ID != "base-rule" || got.Rules[1].ID != "local-rule" {
			t.Errorf("expected merged rules [base-rule, local-rule], got %v", got.Rules)
		}
		if len(got.Ignore) != 2 || got.Ignore[0] != "base-ignore" || got.Ignore[1] != "local-ignore" {
			t.Errorf("expected merged ignore [base-ignore, local-ignore], got %v", got.Ignore)
		}
	})
}

func TestRuleAppliesToFiles(t *testing.T) {
	tests := []struct {
		name  string
		rule  Rule
		files []string
		want  bool
	}{
		{
			name:  "no paths means applies to anything",
			rule:  Rule{ID: "r"},
			files: []string{"anything.go"},
			want:  true,
		},
		{
			name:  "paths match one file",
			rule:  Rule{ID: "r", Paths: []string{"apps/**/*.rb"}},
			files: []string{"apps/exchange-api/app/services/foo.rb"},
			want:  true,
		},
		{
			name:  "paths do not match any file",
			rule:  Rule{ID: "r", Paths: []string{"**/*.css"}},
			files: []string{"apps/exchange-api/app/services/foo.rb"},
			want:  false,
		},
		{
			name:  "exclude path wins over include",
			rule:  Rule{ID: "r", Paths: []string{"apps/**/*.rb"}, ExcludePaths: []string{"**/test/**"}},
			files: []string{"apps/exchange-api/test/services/foo.rb"},
			want:  false,
		},
		{
			name:  "excludes filter per file; one surviving file is enough",
			rule:  Rule{ID: "r", Paths: []string{"apps/**/*.rb"}, ExcludePaths: []string{"**/test/**"}},
			files: []string{"apps/exchange-api/test/services/foo.rb", "apps/exchange-api/app/services/foo.rb"},
			want:  true,
		},
		{
			// Matches FilterRules's defensive behavior: when the file set
			// is unknown, keep path-scoped rules rather than silently
			// dropping them.
			name:  "empty files list keeps path-scoped rule (defensive)",
			rule:  Rule{ID: "r", Paths: []string{"apps/**/*.rb"}},
			files: nil,
			want:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.rule.AppliesToFiles(tt.files); got != tt.want {
				t.Errorf("AppliesToFiles(%v) = %v, want %v", tt.files, got, tt.want)
			}
		})
	}
}

func TestFilterRulesPreservesOrder(t *testing.T) {
	rules := []Rule{
		{ID: "a", Paths: []string{"apps/**/*.rb"}},
		{ID: "b", Paths: []string{"**/*.css"}},
		{ID: "c"}, // no paths — applies to anything
		{ID: "d", Paths: []string{"apps/**/*.rb"}, ExcludePaths: []string{"**/test/**"}},
	}
	files := []string{"apps/exchange-api/app/services/foo.rb"}

	got := FilterRules(rules, files)
	gotIDs := make([]string, len(got))
	for i, r := range got {
		gotIDs[i] = r.ID
	}
	want := []string{"a", "c", "d"}
	if !reflect.DeepEqual(gotIDs, want) {
		t.Errorf("FilterRules order = %v, want %v", gotIDs, want)
	}
}

func TestFilterRulesNoFilesReturnsAll(t *testing.T) {
	// Defensive: when the file list is empty, FilterRules returns the
	// input unchanged. The caller is in an unknown state (e.g. very
	// early pipeline), and silently dropping all path-scoped rules
	// could cause a soft-fail that's hard to debug.
	rules := []Rule{
		{ID: "a", Paths: []string{"apps/**/*.rb"}},
		{ID: "b"},
	}
	got := FilterRules(rules, nil)
	if len(got) != 2 {
		t.Errorf("FilterRules(_, nil) dropped rules: got %v, want input unchanged", got)
	}
}

func TestParseRepoSlugURL(t *testing.T) {
	cases := []struct {
		name    string
		url     string
		want    string
		wantErr bool
	}{
		{"https", "https://github.com/alansikora/codecanary.git", "alansikora/codecanary", false},
		{"https no .git", "https://github.com/alansikora/codecanary", "alansikora/codecanary", false},
		{"ssh scheme", "ssh://git@github.com/alansikora/codecanary.git", "alansikora/codecanary", false},
		{"scp style", "git@github.com:alansikora/codecanary.git", "alansikora/codecanary", false},
		{"dashes and dots", "git@github.com:acme-corp/my.repo.git", "acme-corp/my.repo", false},
		{"https with port", "https://git.example.com:8443/foo/bar.git", "foo/bar", false},
		{"missing repo", "git@github.com:alansikora", "", true},
		{"empty owner", "https://github.com//codecanary.git", "", true},
		{"unsafe chars", "git@github.com:foo/bar$bad.git", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseRepoSlugURL(tc.url)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseRepoSlugURL(%q) = %q, want error", tc.url, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRepoSlugURL(%q) unexpected error: %v", tc.url, err)
			}
			if got != tc.want {
				t.Errorf("parseRepoSlugURL(%q) = %q, want %q", tc.url, got, tc.want)
			}
		})
	}
}

func TestValidate_Fix(t *testing.T) {
	base := func(reviewOn, provider string, fix *FixConfig) *ReviewConfig {
		model := "sonnet"
		if provider != "claude" {
			model = "claude-sonnet-4-6"
		}
		return &ReviewConfig{Provider: provider, ReviewModel: model, TriageModel: model, ReviewOn: reviewOn, Fix: fix}
	}
	tests := []struct {
		name    string
		cfg     *ReviewConfig
		wantErr string
	}{
		{"no fix block", base("", "claude", nil), ""},
		{"enabled, review_on unset (push)", base("", "claude", &FixConfig{Enabled: true}), ""},
		{"enabled, review_on push", base("push", "claude", &FixConfig{Enabled: true, Model: "opus", MaxPerPush: 3, MaxPerPR: 8}), ""},
		{"enabled, full model ID", base("push", "claude", &FixConfig{Enabled: true, Model: "claude-opus-5-5"}), ""},
		{"enabled under review_on ready", base("ready", "claude", &FixConfig{Enabled: true}), "requires review_on: push"},
		{"disabled under review_on ready", base("ready", "claude", &FixConfig{}), ""},
		{"enabled with an API provider", base("push", "anthropic", &FixConfig{Enabled: true}), "can't edit files"},
		{"API review, claude fix", base("push", "anthropic", &FixConfig{Enabled: true, Provider: "claude", Model: "opus"}), ""},
		{"grok review, codex fix", base("push", "grok", &FixConfig{Enabled: true, Provider: "codex"}), ""},
		{"codex fix with a model", base("push", "openai", &FixConfig{Enabled: true, Provider: "codex", Model: "gpt-5.5"}), ""},
		{"codex fix with a flag-shaped model", base("push", "openai", &FixConfig{Enabled: true, Provider: "codex", Model: "--yolo"}), "fix.model"},
		{"claude fix with another vendor's model", base("push", "grok", &FixConfig{Enabled: true, Provider: "claude", Model: "gpt-5"}), "fix.model"},
		{"fix.provider that can't edit", base("push", "claude", &FixConfig{Enabled: true, Provider: "grok"}), `fix.provider "grok" can't edit files`},
		{"unknown fix.provider", base("push", "claude", &FixConfig{Enabled: true, Provider: "aider"}), "invalid fix.provider"},
		{"codex as the review provider", base("push", "codex", nil), "can only run the fix"},
		{"enabled with a bad model", base("push", "claude", &FixConfig{Enabled: true, Model: "gpt-5"}), "fix.model"},
		{"negative max_per_push", base("push", "claude", &FixConfig{MaxPerPush: -1}), "fix.max_per_push"},
		{"negative max_per_pr", base("push", "claude", &FixConfig{Enabled: true, MaxPerPR: -1}), "fix.max_per_pr"},
		{"format_command", base("push", "claude", &FixConfig{Enabled: true, FormatCommand: []string{"bin/format", "--fix"}}), ""},
		{"format_command with an empty argument", base("push", "claude", &FixConfig{Enabled: true, FormatCommand: []string{"bin/format", " "}}), "fix.format_command[1]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.Validate()
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("expected an error containing %q", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestFixDefaults(t *testing.T) {
	var unset *ReviewConfig
	if unset.FixEnabled() {
		t.Error("nil config: fix enabled")
	}
	cfg := &ReviewConfig{Provider: "claude", Fix: &FixConfig{Enabled: true}}
	if !cfg.FixEnabled() || cfg.EffectiveFixProvider() != "claude" || cfg.EffectiveFixModel() != "opus" {
		t.Errorf("enabled=%t provider=%q model=%q, want true claude opus", cfg.FixEnabled(), cfg.EffectiveFixProvider(), cfg.EffectiveFixModel())
	}
	// fix.provider overrides the review provider; codex keeps its CLI's default model.
	split := &ReviewConfig{Provider: "grok", Fix: &FixConfig{Enabled: true, Provider: "codex"}}
	if split.EffectiveFixProvider() != "codex" || split.EffectiveFixModel() != "" {
		t.Errorf("split: provider=%q model=%q, want codex and the CLI default", split.EffectiveFixProvider(), split.EffectiveFixModel())
	}
	if cfg.FixFormatCommand() != nil {
		t.Errorf("format_command = %v, want none", cfg.FixFormatCommand())
	}
	if perPush, perPR := cfg.EffectiveFixLimits(); perPush != 2 || perPR != 5 {
		t.Errorf("default limits = %d, %d; want 2, 5", perPush, perPR)
	}
	cfg.Fix = &FixConfig{Model: "sonnet", MaxPerPush: 1, MaxPerPR: 9}
	if perPush, perPR := cfg.EffectiveFixLimits(); perPush != 1 || perPR != 9 || cfg.EffectiveFixModel() != "sonnet" {
		t.Errorf("configured = %d, %d, %q; want 1, 9, sonnet", perPush, perPR, cfg.EffectiveFixModel())
	}
}

// The fix: block parses from YAML as the README documents it.
func TestLoadConfig_FixBlock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	body := "version: 1\nprovider: claude\nreview_model: sonnet\ntriage_model: haiku\nreview_on: push\nfix:\n  enabled: true\n  model: opus\n  max_per_push: 3\n  max_per_pr: 6\n  format_command: [bin/format, --fix]\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.FixEnabled() || cfg.EffectiveFixProvider() != "claude" || cfg.Fix.Model != "opus" || cfg.Fix.MaxPerPush != 3 || cfg.Fix.MaxPerPR != 6 || strings.Join(cfg.FixFormatCommand(), " ") != "bin/format --fix" {
		t.Errorf("fix block = %+v", cfg.Fix)
	}
}

// fix.provider splits the fix from the review provider.
func TestLoadConfig_FixProvider(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	body := "version: 1\nprovider: grok\nreview_model: grok-4.20-0309-non-reasoning\ntriage_model: grok-4-1-fast-non-reasoning\nfix:\n  enabled: true\n  provider: codex\n  model: gpt-5.5\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Provider != "grok" || cfg.EffectiveFixProvider() != "codex" || cfg.EffectiveFixModel() != "gpt-5.5" {
		t.Errorf("provider=%q fix provider=%q fix model=%q", cfg.Provider, cfg.EffectiveFixProvider(), cfg.EffectiveFixModel())
	}
}

// confirm_fixes is read from review.local.yml only; in the committed
// review.yml it is rejected rather than silently ignored.
func TestConfirmFixes(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".codecanary")
	if err := os.MkdirAll(configDir, 0755); err != nil {
		t.Fatalf("creating config dir: %v", err)
	}
	t.Chdir(dir)

	if got, err := ConfirmFixes(); err != nil || got {
		t.Fatalf("no review.local.yml: ConfirmFixes() = %t, %v; want false, nil", got, err)
	}

	if err := os.WriteFile(filepath.Join(configDir, "review.local.yml"), []byte("confirm_fixes: true\n"), 0644); err != nil {
		t.Fatalf("writing review.local.yml: %v", err)
	}
	if got, err := ConfirmFixes(); err != nil || !got {
		t.Fatalf("confirm_fixes: true: ConfirmFixes() = %t, %v; want true, nil", got, err)
	}

	configYAML := `version: 1
provider: anthropic
review_model: claude-sonnet-4-6
triage_model: claude-haiku-4-5-20251001
`
	configPath := filepath.Join(configDir, "config.yml")
	if err := os.WriteFile(configPath, []byte(configYAML), 0644); err != nil {
		t.Fatalf("writing config.yml: %v", err)
	}
	if _, err := LoadConfig(configPath); err != nil {
		t.Fatalf("confirm_fixes in review.local.yml: LoadConfig failed: %v", err)
	}

	if err := os.WriteFile(filepath.Join(configDir, "review.yml"), []byte("confirm_fixes: true\n"), 0644); err != nil {
		t.Fatalf("writing review.yml: %v", err)
	}
	if _, err := LoadConfig(configPath); err == nil || !strings.Contains(err.Error(), "review.local.yml") {
		t.Fatalf("confirm_fixes in review.yml: LoadConfig error = %v, want one pointing to review.local.yml", err)
	}
}
