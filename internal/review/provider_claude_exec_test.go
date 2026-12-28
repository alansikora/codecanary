package review

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// ── Key off: the CLI gets exactly what it got before claude_review_exec ──

// These argv are what buildArgs produced before claude_review_exec existed,
// copied from a run of the code on main. They must not move while the key is
// off, whatever else ModelConfig carries.
var (
	wantArgvNoTools = []string{"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--no-session-persistence", "--tools", "", "--setting-sources", "user", "--strict-mcp-config", "--model", "sonnet", "--max-budget-usd", "2.00", "--settings", "{\"disableAllHooks\":true}"}
	wantArgvReview  = []string{"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--no-session-persistence", "--tools", "Read,Grep,Glob", "--setting-sources", "user", "--strict-mcp-config", "--restricted", "--permission-mode", "dontAsk", "--model", "sonnet", "--max-budget-usd", "2.00", "--settings", "{\"disableAllHooks\":true,\"permissions\":{\"blockReadsOutsideWorkingDirectories\":true,\"deny\":[\"Read(//proc/**)\",\"Read(//sys/**)\",\"Read(//dev/**)\",\"Read(//etc/**)\",\"Read(//private/etc/**)\",\"Read(~/.claude/**)\",\"Read(~/.claude.json)\",\"Read(~/.codecanary/**)\",\"Read(~/.config/**)\",\"Read(~/.ssh/**)\",\"Read(~/.aws/**)\",\"Read(~/.gnupg/**)\",\"Read(~/.docker/**)\",\"Read(~/.kube/**)\",\"Read(~/.netrc)\",\"Read(~/.npmrc)\",\"Read(~/.git-credentials)\",\"Read(~/.gitconfig)\",\"Read(~/Library/**)\",\"Read(.git/**)\",\"Read(.env)\",\"Read(.env.*)\"]}}"}
	wantArgvFix     = []string{"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--no-session-persistence", "--tools", "Read,Grep,Glob,Edit,Write", "--setting-sources", "user", "--strict-mcp-config", "--restricted", "--permission-mode", "dontAsk", "--model", "opus", "--effort", "high", "--max-budget-usd", "2.00", "--settings", "{\"disableAllHooks\":true,\"permissions\":{\"allow\":[\"Edit\",\"Write\"],\"blockReadsOutsideWorkingDirectories\":true,\"deny\":[\"Read(//proc/**)\",\"Read(//sys/**)\",\"Read(//dev/**)\",\"Read(//etc/**)\",\"Read(//private/etc/**)\",\"Read(~/.claude/**)\",\"Read(~/.claude.json)\",\"Read(~/.codecanary/**)\",\"Read(~/.config/**)\",\"Read(~/.ssh/**)\",\"Read(~/.aws/**)\",\"Read(~/.gnupg/**)\",\"Read(~/.docker/**)\",\"Read(~/.kube/**)\",\"Read(~/.netrc)\",\"Read(~/.npmrc)\",\"Read(~/.git-credentials)\",\"Read(~/.gitconfig)\",\"Read(~/Library/**)\",\"Read(.git/**)\",\"Read(.env)\",\"Read(.env.*)\",\"Edit(.git/**)\",\"Edit(.github/**)\",\"Edit(.codecanary/**)\",\"Edit(.codecanary.yml)\",\"Edit(.claude/**)\",\"Edit(.mcp.json)\",\"Edit(.codex/**)\",\"Edit(.agents/**)\"]}}"}
)

// keyOff is a ModelConfig field set that carries everything the exec work
// added, with the key off: a disabled block (with domains) and a tree.
func keyOff(mc *ModelConfig) *ModelConfig {
	mc.ClaudeReviewExec = &ClaudeExecConfig{Enabled: false, AllowedDomains: []string{"registry.example.com"}}
	mc.WorkspaceTree = strings.Repeat("a", 40)
	return mc
}

func TestClaudeExecOff_ArgvAndSettingsUnchanged(t *testing.T) {
	env := []string{"PATH=/usr/bin", "HOME=/home/u", "CLAUDE_CODE_OAUTH_TOKEN=tok"}
	none := newClaudeCLIProvider(keyOff(&ModelConfig{Provider: "claude", Model: "sonnet"}), env).(*claudeCLIProvider)
	review := newClaudeCLIProvider(keyOff(&ModelConfig{Provider: "claude", Model: "sonnet"}), env).(*claudeCLIProvider)
	review.enableReviewTools("Read,Grep,Glob", "/repo/root")
	fix := newClaudeCLIProvider(keyOff(&ModelConfig{Provider: "claude", Model: "opus", Effort: "high"}), env).(*claudeCLIProvider)
	fix.enableFixTools("/repo/root")

	cases := []struct {
		name string
		p    *claudeCLIProvider
		want []string
		dir  string
	}{
		{"no tools", none, wantArgvNoTools, ""},
		{"review tools", review, wantArgvReview, "/repo/root"},
		{"fix tools", fix, wantArgvFix, "/repo/root"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.p.buildArgs(RunOpts{MaxBudgetUSD: 2}); !reflect.DeepEqual(got, c.want) {
				t.Errorf("argv changed:\ngot  %#v\nwant %#v", got, c.want)
			}
			if c.p.exec != nil || c.p.execErr != nil || c.p.workDir != c.dir {
				t.Errorf("exec state with the key off: exec=%v err=%v workDir=%q", c.p.exec, c.p.execErr, c.p.workDir)
			}
			if !reflect.DeepEqual(c.p.env, env) {
				t.Errorf("env changed: %q", c.p.env)
			}
		})
	}
}

// ── Key on: tools, prompt, and the generated sandbox ──

// execProvider is a review provider with execution on, prepared for one run
// in a fake workspace, as runExec prepares it.
func execProvider(t *testing.T, env []string, domains []string) *claudeCLIProvider {
	t.Helper()
	p := newClaudeCLIProvider(&ModelConfig{Provider: "claude", Model: "sonnet"}, env).(*claudeCLIProvider)
	p.enableExec(&ClaudeExecConfig{Enabled: true, AllowedDomains: domains}, strings.Repeat("b", 40), "/repo/root")
	if p.execErr != nil {
		t.Fatal(p.execErr)
	}
	return p.inWorkspace(&reviewWorkspace{Dir: "/scratch", Clone: "/scratch/tree", Tmp: "/scratch/tmp"})
}

const wantExecSandbox = `{
  "enabled": true,
  "failIfUnavailable": true,
  "allowUnsandboxedCommands": false,
  "autoAllowBashIfSandboxed": true,
  "filesystem": {
    "allowWrite": ["/scratch/tree", "/scratch/tmp"],
    "denyRead": ["/home/u/.ssh", "/home/u/.aws", "/home/u/.azure", "/home/u/.gnupg", "/home/u/.config", "/home/u/.docker", "/home/u/.kube", "/home/u/.gem", "/home/u/.codecanary",
                 "/home/u/Library/Keychains", "/home/u/Library/Application Support", "/home/u/Library/Cookies", "/home/u/Library/Safari", "/home/u/Library/Mail", "/home/u/Library/Messages",
                 "/home/u/.netrc", "/home/u/.npmrc", "/home/u/.pypirc", "/home/u/.pgpass", "/home/u/.vault-token", "/home/u/.git-credentials", "/home/u/.claude.json",
                 "/home/u/.bash_history", "/home/u/.zsh_history",
                 "/home/u/.cargo/credentials", "/home/u/.cargo/credentials.toml", "/home/u/.gradle/gradle.properties", "/home/u/.m2/settings.xml",
                 "/home/u/.claude", "/repo/root"]
  },
  "network": {
    "allowedDomains": ["registry.npmjs.org", "pypi.org", "files.pythonhosted.org", "proxy.golang.org", "sum.golang.org", "crates.io", "index.crates.io", "static.crates.io", "rubygems.org", "registry.example.com"],
    "strictAllowlist": true
  },
  "credentials": {
    "envVars": [
      {"name": "ANTHROPIC_API_KEY", "mode": "deny"},
      {"name": "ANTHROPIC_AUTH_TOKEN", "mode": "deny"},
      {"name": "CLAUDE_CODE_OAUTH_TOKEN", "mode": "deny"},
      {"name": "CLAUDE_EXTRA_SECRET", "mode": "deny"},
      {"name": "CODECANARY_GITHUB_TOKEN", "mode": "deny"},
      {"name": "CODECANARY_PROVIDER_SECRET", "mode": "deny"},
      {"name": "GH_TOKEN", "mode": "deny"},
      {"name": "GITHUB_TOKEN", "mode": "deny"}
    ]
  }
}`

func TestClaudeExecOn_ArgsAndSandbox(t *testing.T) {
	env := []string{"PATH=/usr/bin", "HOME=/home/u", "CLAUDE_CODE_OAUTH_TOKEN=tok", "CLAUDE_EXTRA_SECRET=s", "CODECANARY_EXTRA_TOKEN=t", "GITHUB_RUN_ID=1", "TMPDIR=/var/tmp"}
	// registry.npmjs.org repeats a built-in entry: listed once.
	p := execProvider(t, env, []string{"registry.example.com", "registry.npmjs.org"})
	args := p.buildArgs(RunOpts{})

	if got := argValue(args, "--tools"); got != "Read,Grep,Glob,Bash" {
		t.Errorf("--tools = %q, want Read,Grep,Glob,Bash", got)
	}
	for _, f := range []string{"--restricted", "--strict-mcp-config"} {
		if !slices.Contains(args, f) {
			t.Errorf("%s missing: %q", f, args)
		}
	}
	if argValue(args, "--permission-mode") != "dontAsk" || argValue(args, "--setting-sources") != "user" {
		t.Errorf("confinement flags changed: %q", args)
	}
	if got := argValue(args, "--append-system-prompt"); got != claudeExecPrompt {
		t.Errorf("--append-system-prompt = %q", got)
	}
	if p.workDir != "/scratch/tree" {
		t.Errorf("workDir = %q, want the clone", p.workDir)
	}

	s := settingsArg(t, args)
	if v, _ := s["disableAllHooks"].(bool); !v {
		t.Error("disableAllHooks must stay on")
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(wantExecSandbox), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s["sandbox"], want) {
		got, _ := json.MarshalIndent(s["sandbox"], "", "  ")
		t.Errorf("sandbox block:\n%s\nwant:\n%s", got, wantExecSandbox)
	}

	perms := s["permissions"].(map[string]any)
	if perms["blockReadsOutsideWorkingDirectories"] != true {
		t.Error("blockReadsOutsideWorkingDirectories must stay on")
	}
	if !reflect.DeepEqual(perms["allow"], []any{"Bash"}) {
		t.Errorf("allow = %v, want [Bash]", perms["allow"])
	}
	var deny []string
	for _, r := range perms["deny"].([]any) {
		deny = append(deny, r.(string))
	}
	for _, r := range claudeReviewDenyRules {
		if slices.Contains(deny, r) == claudeExecReadable[r] {
			t.Errorf("review deny rule %s: in the list = %v, want %v", r, slices.Contains(deny, r), !claudeExecReadable[r])
		}
	}
	for _, r := range []string{"Bash(gh *)", "Bash(op *)", "Bash(git push *)", "Bash(curl *)", "Bash(wget *)", "Bash(ssh *)", "Bash(scp *)", "Bash(security *)",
		"Read(//home/u/.ssh/**)", "Read(//home/u/.cargo/credentials.toml)", "Read(//home/u/Library/Keychains/**)", "Read(//home/u/.claude/**)"} {
		if !slices.Contains(deny, r) {
			t.Errorf("deny rule %s missing from %v", r, deny)
		}
	}
	if slices.ContainsFunc(deny, func(r string) bool { return strings.HasPrefix(r, "Edit") }) {
		t.Errorf("the reviewer must not get write rules: %v", deny)
	}

	// The CLI's environment: credential-looking variables it doesn't log in
	// with are gone; TMPDIR and the caches point into the workspace.
	for _, gone := range []string{"CODECANARY_EXTRA_TOKEN=t", "TMPDIR=/var/tmp"} {
		if slices.Contains(p.env, gone) {
			t.Errorf("%s still in the CLI env", gone)
		}
	}
	for _, kept := range []string{"CLAUDE_CODE_OAUTH_TOKEN=tok", "GITHUB_RUN_ID=1", "TMPDIR=/scratch/tmp", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GOCACHE=/scratch/tmp/go-build"} {
		if !slices.Contains(p.env, kept) {
			t.Errorf("%s missing from the CLI env %q", kept, p.env)
		}
	}
}

// The Claude config directory the CLI uses is the one hidden.
func TestClaudeExecHiddenPaths_ConfigDir(t *testing.T) {
	got := claudeExecHiddenPaths("/home/u", "/opt/claude-config")
	if got[len(got)-1] != "/opt/claude-config" || slices.Contains(got, "/home/u/.claude") {
		t.Errorf("hidden paths = %v", got)
	}
}

// claude_args --settings would replace the sandbox: execution is refused
// and the review fails (Validate rejects the combination first).
func TestClaudeExec_FailsClosed(t *testing.T) {
	cases := map[string]struct {
		root, tree string
		args       []string
		want       string
	}{
		"no repository": {"", strings.Repeat("b", 40), nil, "claude_review_exec: not inside a git repository, so there is no tree to clone, so the review stopped; nothing ran"},
		"no tree":       {"/repo", "", nil, "claude_review_exec: this review has no working-tree snapshot to clone (commands run only on a local review), so the review stopped; nothing ran"},
		"user settings": {"/repo", strings.Repeat("b", 40), []string{"--settings=x.json"}, "claude_review_exec: --settings in claude_args would replace the generated sandbox settings, so the review stopped; nothing ran"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := newClaudeCLIProvider(&ModelConfig{Provider: "claude", ClaudeArgs: c.args}, nil).(*claudeCLIProvider)
			p.enableExec(&ClaudeExecConfig{Enabled: true}, c.tree, c.root)
			if p.reviewTools != "" {
				t.Errorf("tools = %q, want none", p.reviewTools)
			}
			_, err := p.Run(context.Background(), "x", RunOpts{})
			if err == nil || err.Error() != c.want {
				t.Errorf("err = %v, want %q", err, c.want)
			}
		})
	}
}

// The fix provider never gets Bash, even when its ModelConfig asks.
func TestClaudeExec_FixNeverRunsCommands(t *testing.T) {
	mc := &ModelConfig{Provider: "claude", EditFiles: true, ClaudeReviewExec: &ClaudeExecConfig{Enabled: true}, WorkspaceTree: strings.Repeat("c", 40)}
	p := newClaudeCLIProvider(mc, nil).(*claudeCLIProvider)
	if strings.Contains(p.reviewTools, "Bash") || p.exec != nil {
		t.Errorf("fix provider got execution: tools %q", p.reviewTools)
	}
	if _, ok := p.claudeSettings()["sandbox"]; ok {
		t.Error("fix provider got a sandbox block")
	}
}

// A provider built for triage (no exec in its ModelConfig) stays tool-less.
func TestClaudeExec_TriageStaysToolless(t *testing.T) {
	p := newClaudeCLIProvider(&ModelConfig{Provider: "claude", Model: "haiku", WorkspaceTree: strings.Repeat("d", 40)}, nil).(*claudeCLIProvider)
	if !reflect.DeepEqual(p.buildArgs(RunOpts{}), []string{"--print", "--output-format", "stream-json", "--verbose", "--include-partial-messages", "--no-session-persistence", "--tools", "", "--setting-sources", "user", "--strict-mcp-config", "--model", "haiku", "--settings", `{"disableAllHooks":true}`}) {
		t.Errorf("triage argv: %q", p.buildArgs(RunOpts{}))
	}
}

// ── Sandbox unavailable: the review fails, and says so ──

const wantSandboxUnavailable = "claude_review_exec: Claude Code's command sandbox is unavailable here, so the review stopped; no command ran outside the sandbox. " +
	"It runs on macOS, and on Linux and WSL2 with bubblewrap and socat installed (https://code.claude.com/docs/en/sandbox-troubleshooting). " +
	"Turn claude_review_exec off to review without running commands.\nclaude said: "

// execFake is fakeClaude with execution on, run as runExec would: in a fake
// workspace, with the stream watched for sandbox failures.
func execFake(t *testing.T, body string) *claudeCLIProvider {
	t.Helper()
	f := fakeClaude(t, body)
	ws := &reviewWorkspace{Dir: t.TempDir(), Clone: t.TempDir(), Tmp: t.TempDir()}
	f.exec = &ClaudeExecConfig{Enabled: true}
	f.reviewTools = claudeExecTools
	f.execRun = &claudeExecWorkspace{ws: ws, home: t.TempDir()}
	f.workDir = ws.Clone
	return f
}

func TestClaudeExec_SandboxUnavailableAtStartup(t *testing.T) {
	p := execFake(t, `echo 'Error: sandbox required but unavailable: bubblewrap (bwrap) is not installed' >&2
exit 1`)
	_, err := p.run(context.Background(), "x", RunOpts{})
	want := wantSandboxUnavailable + "Error: sandbox required but unavailable: bubblewrap (bwrap) is not installed"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v\nwant %q", err, want)
	}
}

// When the sandbox can't be applied to a command (macOS refuses to nest
// one), the CLI refuses the command rather than run it unconfined, and the
// review stops instead of going on without commands.
func TestClaudeExec_SandboxFailsOnACommand(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "went-on")
	p := execFake(t, `printf '%s\n' '{"type":"system","subtype":"init"}'
printf '%s\n' '{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test"}}]}}'
printf '%s\n' '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"Exit code 71\nsandbox-exec: sandbox_apply: Operation not permitted"}]}}'
sleep 5
touch `+marker+`
echo '{"type":"result","subtype":"success","is_error":false,"result":"[]"}'`)
	_, err := p.run(context.Background(), "x", RunOpts{})
	want := wantSandboxUnavailable + "sandbox-exec: sandbox_apply: Operation not permitted"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v\nwant %q", err, want)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Error("the CLI was left running after the sandbox failed")
	}
}

// A command's own error output that merely mentions a sandbox doesn't stop
// the review.
func TestClaudeSandboxFailure_OnlyKnownMessages(t *testing.T) {
	for _, text := range []string{"FAIL: TestSandbox (0.00s)", "grep: sandbox.go: No such file", "bwrap is not on PATH"} {
		if got := claudeSandboxFailure(text); got != "" {
			t.Errorf("claudeSandboxFailure(%q) = %q, want none", text, got)
		}
	}
}

// ── Throwaway clone ──

func TestReviewWorkspace_HoldsTheReviewedTree(t *testing.T) {
	r := newGateRepo(t, gateConfig)
	r.plantBug()
	r.write("notes/new.txt", "untracked\n")
	r.git("add", "app.go") // staged as well as untracked content
	r.write("app.go", "package app\n\nfunc Add(a, b int) int { return a - b } // sum, edited after staging\n")
	tree, err := WorkingTreeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	refsBefore := r.git("for-each-ref")
	statusBefore := r.git("status", "--porcelain")
	headBefore := r.git("rev-parse", "HEAD")
	t.Setenv("TMPDIR", t.TempDir())

	ws, err := newReviewWorkspace(r.dir, tree)
	if err != nil {
		t.Fatal(err)
	}
	if got := runGit(t, ws.Clone, "rev-parse", "HEAD^{tree}"); got != tree {
		t.Errorf("clone tree = %s, want %s", got, tree)
	}
	if got := runGit(t, ws.Clone, "status", "--porcelain"); got != "" {
		t.Errorf("clone work tree differs from its tree:\n%s", got)
	}
	for name, want := range map[string]string{
		"app.go":        "package app\n\nfunc Add(a, b int) int { return a - b } // sum, edited after staging\n",
		"notes/new.txt": "untracked\n",
	} {
		if b, err := os.ReadFile(filepath.Join(ws.Clone, name)); err != nil || string(b) != want {
			t.Errorf("%s in the clone = %q (%v), want %q", name, b, err, want)
		}
	}
	if got := runGit(t, ws.Clone, "remote"); got != "" {
		t.Errorf("clone remotes = %q, want none", got)
	}
	if info, err := os.Lstat(filepath.Join(ws.Clone, ".git")); err != nil || !info.IsDir() {
		t.Errorf("clone .git is not a directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws.Clone, ".git", "objects", "info", "alternates")); err == nil {
		t.Error("clone shares objects through alternates")
	}
	if info, err := os.Stat(ws.Tmp); err != nil || !info.IsDir() {
		t.Errorf("scratch TMPDIR missing: %v", err)
	}
	if r.git("for-each-ref") != refsBefore || r.git("status", "--porcelain") != statusBefore || r.git("rev-parse", "HEAD") != headBefore {
		t.Error("the user's checkout or refs changed")
	}

	// Commands may leave read-only directories (the Go module cache does).
	ro := filepath.Join(ws.Tmp, "go", "pkg", "mod", "x")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(ro), 0o555); err != nil {
		t.Fatal(err)
	}
	if err := ws.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ws.Dir); !os.IsNotExist(err) {
		t.Errorf("workspace left behind: %v", err)
	}
}

// ── Through Run: a local review with a fake Claude CLI ──

// execClaude writes a fake Claude CLI into dir that records each call (argv,
// working directory) under dir/calls and answers: the review model raises a
// bug when the app.go it can see (in its working directory) subtracts; the
// triage model says the thread is not resolved.
func execClaude(t *testing.T) (bin, calls string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake claude is a shell script")
	}
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	if err := os.Mkdir(calls, 0o755); err != nil {
		t.Fatal(err)
	}
	review, _ := json.Marshal(map[string]any{"type": "result", "is_error": false, "result": "```json\n[" +
		`{"id":"wrong-operator","file":"app.go","line":3,"severity":"bug","title":"Add subtracts","description":"Ran it: Add(2, 3) returned -1.","actionable":true}` + "]\n```"})
	clean, _ := json.Marshal(map[string]any{"type": "result", "is_error": false, "result": "```json\n[]\n```"})
	triage, _ := json.Marshal(map[string]any{"type": "result", "is_error": false, "result": "```json\n{\"resolved\": false}\n```"})
	script := `#!/bin/sh
cat > /dev/null
n=$(ls "` + calls + `" | grep -c 'args$')
f="` + calls + `/$n"
printf '%s\n' "$@" > "$f.args"
pwd -P > "$f.pwd"
model=""
prev=""
for a in "$@"; do
	if [ "$prev" = "--model" ]; then model=$a; fi
	prev=$a
done
if [ "$model" = "haiku" ]; then
	cat <<'EOF'
` + string(triage) + `
EOF
elif grep -q 'a - b' app.go 2>/dev/null; then
	cat <<'EOF'
` + string(review) + `
EOF
else
	cat <<'EOF'
` + string(clean) + `
EOF
fi
`
	bin = filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

// call is one recorded fake CLI call.
type call struct {
	args []string
	dir  string
}

func readCalls(t *testing.T, calls string) []call {
	t.Helper()
	var out []call
	for i := 0; ; i++ {
		args, err := os.ReadFile(filepath.Join(calls, strconv.Itoa(i)+".args"))
		if err != nil {
			return out
		}
		dir, _ := os.ReadFile(filepath.Join(calls, strconv.Itoa(i)+".pwd"))
		out = append(out, call{args: strings.Split(strings.TrimSuffix(string(args), "\n"), "\n"), dir: strings.TrimSpace(string(dir))})
	}
}

const execConfig = "provider: claude\nreview_model: sonnet\ntriage_model: haiku\nclaude_review_exec:\n  enabled: true\n  allowed_domains: [registry.example.com]\n"

// With the key on in a config passed with -c, the review model runs in a
// throwaway clone of the reviewed tree with Bash under the sandbox; triage
// runs tool-less; the clone is gone afterwards and the user's checkout is
// as it was.
func TestRunExec_TrustedConfigRunsInAClone(t *testing.T) {
	r := newGateRepo(t, execConfig)
	bin, calls := execClaude(t)
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	r.plantBug()
	status := r.git("status", "--porcelain")

	run := r.review(func(o *RunOptions) { o.ClaudePath = bin })
	if run.err != nil || len(run.result.Findings) != 1 {
		t.Fatalf("round 1: err %v, findings %+v\n%s", run.err, run.result.Findings, run.stderr)
	}
	// Round 2, after an edit to the file, re-checks the open finding with
	// the triage model.
	r.write("app.go", "package app\n\nfunc Add(a, b int) int { return b + a }\n")
	run = r.review(func(o *RunOptions) { o.ClaudePath = bin })
	if run.err != nil {
		t.Fatalf("round 2: %v\n%s", run.err, run.stderr)
	}

	got := readCalls(t, calls)
	var reviews, triages int
	for _, c := range got {
		switch argValue(c.args, "--model") {
		case "sonnet":
			reviews++
			if argValue(c.args, "--tools") != "Read,Grep,Glob,Bash" {
				t.Errorf("review --tools = %q", argValue(c.args, "--tools"))
			}
			if !strings.HasPrefix(c.dir, scratch) && !strings.HasPrefix(c.dir, mustReal(t, scratch)) {
				t.Errorf("review ran in %s, want a clone under %s", c.dir, scratch)
			}
			if c.dir == mustReal(t, r.dir) {
				t.Error("review ran in the user's checkout")
			}
			var s map[string]any
			if err := json.Unmarshal([]byte(argValue(c.args, "--settings")), &s); err != nil {
				t.Fatal(err)
			}
			sb, _ := s["sandbox"].(map[string]any)
			if sb == nil || sb["failIfUnavailable"] != true {
				t.Errorf("review settings lack the sandbox: %v", s)
			}
		case "haiku":
			triages++
			if argValue(c.args, "--tools") != "" || slices.Contains(c.args, "--append-system-prompt") {
				t.Errorf("triage got tools: %q", c.args)
			}
			if strings.Contains(argValue(c.args, "--settings"), "sandbox") {
				t.Errorf("triage got a sandbox: %s", argValue(c.args, "--settings"))
			}
		}
	}
	if reviews == 0 || triages == 0 {
		t.Fatalf("reviews %d, triages %d: want both", reviews, triages)
	}
	if left, _ := filepath.Glob(filepath.Join(scratch, "codecanary-exec-*")); len(left) != 0 {
		t.Errorf("throwaway clones left behind: %v", left)
	}
	if r.git("status", "--porcelain") != status {
		t.Error("the user's checkout changed")
	}
}

// A failing review run removes its clone too.
func TestRunExec_FailedRunRemovesTheClone(t *testing.T) {
	r := newGateRepo(t, execConfig)
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ncat >/dev/null\necho boom >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	t.Setenv("TMPDIR", scratch)
	r.plantBug()
	pr, err := FetchLocalDiff("main")
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStateStore(r.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = captureOutput(t, func() error {
		return Run(RunOptions{PR: pr, ConfigPath: ".codecanary/config.yml", ClaudePath: bin, Version: "test",
			Platform: &LocalPlatform{Branch: pr.HeadBranch, State: store, OutputFormat: "json", Version: "test"}})
	})
	if err == nil {
		t.Fatal("review succeeded with a failing CLI")
	}
	if left, _ := filepath.Glob(filepath.Join(scratch, "codecanary-exec-*")); len(left) != 0 {
		t.Errorf("throwaway clone left behind after a failed run: %v", left)
	}
}

// From an auto-discovered repository config the key is dropped with a
// warning, and the reviewer gets no Bash.
func TestRunExec_RepositoryConfigIsNotTrusted(t *testing.T) {
	r := newGateRepo(t, execConfig)
	bin, calls := execClaude(t)
	r.plantBug()
	run := r.review(func(o *RunOptions) { o.ClaudePath = bin; o.ConfigPath = "" })
	cwd, _ := os.Getwd()
	found := filepath.Join(cwd, ".codecanary", "config.yml")
	want := "Warning: ignoring claude_review_exec from the repository config " + found +
		": it lets the reviewer run commands, so it is honoured only from a config you trust (passed with -c, or your personal config for the repository); pass -c " + found + " to trust it\n"
	if !strings.Contains(run.stderr, want) {
		t.Errorf("stderr lacks %q:\n%s", want, run.stderr)
	}
	for _, c := range readCalls(t, calls) {
		if strings.Contains(argValue(c.args, "--tools"), "Bash") || strings.Contains(argValue(c.args, "--settings"), "sandbox") {
			t.Errorf("call got execution: %q", c.args)
		}
		if c.dir != mustReal(t, r.dir) {
			t.Errorf("call ran in %s, want the checkout", c.dir)
		}
	}
}

func mustReal(t *testing.T, p string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

// ── Trust: where the key is honoured ──

func TestLoadReviewConfig_ExecTrust(t *testing.T) {
	const cfg = "version: 1\n" + "provider: claude\nreview_model: sonnet\ntriage_model: haiku\nclaude_review_exec:\n  enabled: true\n"
	write := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("passed with -c", func(t *testing.T) {
		dir, _ := configRepo(t, "git@github.com:acme/widgets.git")
		path := filepath.Join(dir, ".codecanary", "config.yml")
		write(t, path)
		c, err := LoadReviewConfig(path)
		if err != nil || !c.ExecEnabled() {
			t.Errorf("exec = %v (%v), want on", c.ExecEnabled(), err)
		}
	})
	t.Run("personal per-repo config", func(t *testing.T) {
		dir, home := configRepo(t, "git@github.com:acme/widgets.git")
		write(t, filepath.Join(home, ".codecanary", "repos", "acme", "widgets", "config.yml"))
		writeFileAt(t, filepath.Join(dir, ".codecanary", "config.yml"))
		c, err := LoadReviewConfig("")
		if err != nil || !c.ExecEnabled() {
			t.Errorf("exec = %v (%v), want on", c.ExecEnabled(), err)
		}
	})
	t.Run("legacy global config", func(t *testing.T) {
		_, home := configRepo(t, "")
		write(t, filepath.Join(home, ".codecanary", "config.yml"))
		legacy := filepath.Join(home, ".codecanary", "config.yml")
		var c *ReviewConfig
		var err error
		out := captureStderr(t, func() { c, err = LoadReviewConfig("") })
		if err != nil || c.ExecEnabled() {
			t.Errorf("exec = %v (%v), want off: one file for every repository names no trusted one", c.ExecEnabled(), err)
		}
		want := "Warning: ignoring claude_review_exec from the legacy global config " + legacy + ": it lets the reviewer run commands, so it is honoured only from a config you trust (passed with -c, or your personal config for the repository); pass -c " + legacy + " to trust it\n"
		if !strings.Contains(out, want) {
			t.Errorf("stderr = %q, want it to hold %q", out, want)
		}
	})
	t.Run("repository config in GitHub Actions", func(t *testing.T) {
		dir, _ := configRepo(t, "git@github.com:acme/widgets.git")
		write(t, filepath.Join(dir, ".codecanary", "config.yml"))
		t.Setenv("GITHUB_ACTIONS", "true")
		var c *ReviewConfig
		var err error
		out := captureStderr(t, func() { c, err = LoadReviewConfig("") })
		if err != nil || c.ExecEnabled() {
			t.Errorf("exec = %v (%v), want off in CI", c.ExecEnabled(), err)
		}
		if !strings.Contains(out, "Warning: ignoring claude_review_exec from the repository config ") {
			t.Errorf("stderr = %q, want the warning", out)
		}
	})
}

// --post and the GitHub Action read the config from the base branch through
// GithubPlatform.LoadRules, which turns execution off, saying why.
func TestGithubLoadRules_DropsExec(t *testing.T) {
	r := newGateRepo(t, execConfig)
	base := r.git("rev-parse", "main")
	var rs *RuleSources
	var err error
	out := captureStderr(t, func() {
		rs, err = (&GithubPlatform{}).LoadRules(&PRData{BaseSHA: base, BaseBranch: "main"}, "")
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Cleanup()
	if rs.Config.ExecEnabled() {
		t.Error("exec survived GitHub rule loading")
	}
	want := "Warning: claude_review_exec ignored — a review posted to GitHub (--post or the GitHub Action) never runs commands; it is for local reviews only.\n"
	if !strings.Contains(out, want) {
		t.Errorf("stderr = %q, want %q", out, want)
	}
}

// The fix job turns it off too, and its model gets no Bash.
func TestRunFix_DropsExec(t *testing.T) {
	dir, bin := fixRepo(t, `printf '%s\n' "$@" > "$CODECANARY_TEST_ARGS"`, fixAnswer)
	argsFile := filepath.Join(t.TempDir(), "args")
	t.Setenv("CODECANARY_TEST_ARGS", argsFile)
	cfgPath := filepath.Join(dir, ".codecanary", "config.yml")
	b, _ := os.ReadFile(cfgPath)
	if err := os.WriteFile(cfgPath, append(b, []byte("claude_review_exec:\n  enabled: true\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "commit", "-qam", "exec on")
	head := runGit(t, dir, "rev-parse", "HEAD")
	p := newFakeFixPlatform(head)
	p.messages = []string{"feat: a", "exec on"}
	var err error
	out := captureStderr(t, func() {
		err = RunFix(FixOptions{ConfigPath: ".codecanary/config.yml", ClaudePath: bin, ReviewedSHA: head, Platform: p})
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "Warning: claude_review_exec ignored — the fix job never runs commands; it is for local reviews only.\n"
	if !strings.Contains(out, want) {
		t.Errorf("stderr = %q, want %q", out, want)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("the fix model did not run: %v", err)
	}
	lines := strings.Split(string(args), "\n")
	if argValue(lines, "--tools") != claudeFixTools || strings.Contains(string(args), "sandbox") || strings.Contains(string(args), "Bash") {
		t.Errorf("fix argv: %q", lines)
	}
}

// A port on this machine reaches the sandbox settings as written, and is the
// only thing about them that changes: in particular no allowLocalBinding,
// which on macOS would open every local port.
func TestClaudeExecOn_LoopbackPort(t *testing.T) {
	env := []string{"PATH=/usr/bin", "HOME=/home/u", "CLAUDE_CODE_OAUTH_TOKEN=tok", "CLAUDE_EXTRA_SECRET=s"}
	args := execProvider(t, env, []string{"registry.example.com", "127.0.0.1:48731", "127.0.0.1:9000", "127.0.0.1:48731"}).buildArgs(RunOpts{})

	var want map[string]any
	if err := json.Unmarshal([]byte(strings.Replace(wantExecSandbox, `"registry.example.com"]`, `"registry.example.com", "127.0.0.1:48731", "127.0.0.1:9000"]`, 1)), &want); err != nil {
		t.Fatal(err)
	}
	if got := settingsArg(t, args)["sandbox"]; !reflect.DeepEqual(got, any(want)) {
		t.Errorf("sandbox = %v\nwant %v", got, want)
	}
	if strings.Contains(argValue(args, "--settings"), "allowLocalBinding") {
		t.Error("allowLocalBinding is in the settings")
	}

	wantPrompt := claudeExecPrompt + " Commands can also reach these addresses on this machine, where the product under review may be running, and no other local port: 127.0.0.1:48731, 127.0.0.1:9000." +
		" A direct connection is refused: the client must go through the proxy in HTTP_PROXY, with NO_PROXY and no_proxy emptied for that command." +
		" This works: `NO_PROXY= no_proxy= python3 -c \"import urllib.request as u; print(u.urlopen('http://127.0.0.1:48731/').read().decode())\"`." +
		" Node's fetch also needs NODE_USE_ENV_PROXY=1. curl and wget are denied." +
		" Commands cannot listen on a port, so do not start a server."
	if got := argValue(args, "--append-system-prompt"); got != wantPrompt {
		t.Errorf("--append-system-prompt = %q\nwant %q", got, wantPrompt)
	}
}

// ── Validation ──

func TestClaudeExecDomainProblem(t *testing.T) {
	for _, d := range []string{
		"registry.example.com", "*.example.com", "1password.example.com", "3.example.com", "local.example.com", "localhost.example.com", "0x7f.example.com",
		"127.0.0.1:1", "127.0.0.1:80", "127.0.0.1:48731", "127.0.0.1:65535",
	} {
		if got := claudeExecDomainProblem(d); got != "" {
			t.Errorf("%q refused: %s", d, got)
		}
	}

	const (
		address = "is an IP address or a name for this machine; to open one port on this machine use 127.0.0.1 with that port (1 to 65535), such as 127.0.0.1:8080; for anything else use a host name"
		notHost = "is not a host name; use a host such as registry.example.com, *.example.com for its subdomains, or 127.0.0.1:8080 for one port on this machine"
	)
	refused := map[string][]string{
		address: {
			// No port, or not a port: every local port, or nonsense.
			"127.0.0.1", "127.0.0.1.", "127.0.0.1:", "127.0.0.1:*", "127.0.0.1:0", "127.0.0.1:080", "127.0.0.1:65536", "127.0.0.1:99999", "127.0.0.1:100000",
			"127.0.0.1:-1", "127.0.0.1:+80", "127.0.0.1:80-90", "127.0.0.1:80,81", "127.0.0.1:80/", "127.0.0.1:80 ", " 127.0.0.1:80", "user@127.0.0.1:80", "127.0.0.1:80\n", "127.0.0.1:80:80", "127.0.0.1:http",
			// Other spellings of loopback.
			"127.1", "127.1:80", "127.0.1", "127.0.0.2", "127.0.0.2:80", "127.255.255.254", "127.000.000.001:80", "0177.0.0.1", "0177.0.0.1:80",
			"0x7f.0.0.1", "0x7f.1", "0x7f.0.0.0x1:80", "0X7F.1", "2130706433", "2130706433:80", "0x7f000001", "017700000001", "127.0.0.1.:80",
			"*.127.0.0.1", "*.0.0.1", "*.127.0.0.1:80", "*.1",
			"localhost", "localhost:80", "LOCALHOST", "localhost.", "*.localhost", "app.localhost", "app.localhost:80", "localhost.localdomain",
			"0.0.0.0", "0.0.0.0:80", "0", "0:80", "0.0",
			"[::1]", "[::1]:80", "::1", "[::]", "::", "[::ffff:127.0.0.1]:80", "::ffff:127.0.0.1", "::ffff:7f00:1", "[0:0:0:0:0:0:0:1]:80",
			// Names and addresses that reach this machine from outside.
			"my-mac.local", "my-mac.local:80", "*.my-mac.local", "host.docker.internal", "kubernetes.docker.internal:80",
			"10.0.0.5", "192.168.1.10", "192.168.1.10:80", "172.16.0.1", "169.254.169.254", "203.0.113.7", "1.2.3",
		},
		notHost: {
			"", "*", "*:80", ":80", "registry", "registry:80", "*.com", "a.*.example.com", "*example.com", "Registry.example.com", "registry.example.com.", "-a.example.com",
			"http://127.0.0.1:80", "http://localhost:80", "https://evil.example/x", "registry.example.com/path",
			"１２７.0.0.a", "exämple.com",
		},
		"has a port, which only 127.0.0.1 takes; use registry.example.com": {"registry.example.com:443", "registry.example.com:*", "registry.example.com:"},
		"has a port, which only 127.0.0.1 takes; use *.example.com":        {"*.example.com:443"},
	}
	for want, entries := range refused {
		for _, d := range entries {
			if got := claudeExecDomainProblem(d); got != want {
				t.Errorf("%q: got %q\nwant %q", d, got, want)
			}
		}
	}
}

func TestValidate_Exec(t *testing.T) {
	base := func() *ReviewConfig {
		return &ReviewConfig{Provider: "claude", ReviewModel: "sonnet", TriageModel: "haiku", ClaudeReviewExec: &ClaudeExecConfig{Enabled: true}}
	}
	c := base()
	c.ClaudeReviewExec.AllowedDomains = []string{"https://evil.example/x"}
	if err := c.Validate(); err == nil || err.Error() != `claude_review_exec.allowed_domains: "https://evil.example/x" is not a host name; use a host such as registry.example.com, *.example.com for its subdomains, or 127.0.0.1:8080 for one port on this machine` {
		t.Errorf("err = %v", err)
	}
	c = base()
	c.ClaudeReviewExec.AllowedDomains = []string{"registry.example.com", "*.pkg.example.com", "127.0.0.1:48731"}
	if err := c.Validate(); err != nil {
		t.Errorf("valid domains rejected: %v", err)
	}
	// Checked while the key is off too, as every entry is.
	c = base()
	c.ClaudeReviewExec = &ClaudeExecConfig{AllowedDomains: []string{"registry.example.com", "127.0.0.1"}}
	if err := c.Validate(); err == nil || err.Error() != `claude_review_exec.allowed_domains: "127.0.0.1" is an IP address or a name for this machine; to open one port on this machine use 127.0.0.1 with that port (1 to 65535), such as 127.0.0.1:8080; for anything else use a host name` {
		t.Errorf("err = %v", err)
	}
	c = base()
	c.ClaudeArgs = []string{"--add-dir=/"}
	if err := c.Validate(); err == nil || err.Error() != `claude_args: "--add-dir=/" cannot be combined with claude_review_exec — codecanary generates the sandbox and permission settings that confine the commands the reviewer runs` {
		t.Errorf("err = %v", err)
	}
	c = base()
	c.Provider, c.ReviewModel, c.TriageModel = "openai", "gpt-5", "gpt-5-mini"
	out := captureStderr(t, func() {
		if err := c.Validate(); err != nil {
			t.Error(err)
		}
	})
	if out != "Warning: claude_review_exec is ignored for provider \"openai\" (claude provider only)\n" {
		t.Errorf("stderr = %q", out)
	}
}

// ── The risk notice ──

const wantExecNotice = "Note: claude_review_exec is on — the reviewer can run commands from the code under review, inside Claude Code's sandbox; they can read files that are not on the hidden list and reach the allowed package registries. Use it only for code whose authors you trust (docs/configuration.md, \"What stays open\").\n"

func TestClaudeExecNotice(t *testing.T) {
	configDirLine := "Note: claude_path or --claude-path is set and CLAUDE_CONFIG_DIR is not, so CodeCanary hides /home/u/.claude from commands as the Claude config directory; if the program it runs selects a different one, that directory is not hidden.\n"
	cases := []struct {
		name    string
		command ClaudeCommand
		env     []string
		want    string
	}{
		{"default claude", nil, []string{"HOME=/home/u"}, wantExecNotice},
		{"claude by name", ClaudeCommand{"claude"}, []string{"HOME=/home/u"}, wantExecNotice},
		{"another path", ClaudeCommand{"/opt/bin/claude"}, []string{"HOME=/home/u"}, wantExecNotice + configDirLine},
		{"launcher", ClaudeCommand{"my-launcher", "work-profile"}, []string{"HOME=/home/u"}, wantExecNotice + configDirLine},
		{"launcher, config dir set", ClaudeCommand{"my-launcher", "work-profile"}, []string{"HOME=/home/u", "CLAUDE_CONFIG_DIR=/home/u/.claude-work"}, wantExecNotice},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newClaudeCLIProvider(&ModelConfig{Provider: "claude", ClaudePath: c.command}, c.env).(*claudeCLIProvider)
			p.enableExec(&ClaudeExecConfig{Enabled: true}, strings.Repeat("b", 40), "/repo/root")
			if got := p.execNotice(); got != c.want {
				t.Errorf("notice =\n%q\nwant\n%q", got, c.want)
			}
		})
	}
}

// A review with the key on prints the notice once on stderr, however many
// calls run commands, and never on stdout. With the key off or dropped it
// prints nothing.
func TestRunExec_NoticeOncePerReview(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	cases := []struct {
		name, config string
		trusted      bool
		want         int
	}{
		{"on", execConfig + "max_diff_size: 120\n", true, 1},
		{"off", "provider: claude\nreview_model: sonnet\ntriage_model: haiku\n", true, 0},
		{"dropped", execConfig, false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newGateRepo(t, c.config)
			bin, calls := execClaude(t)
			t.Setenv("TMPDIR", t.TempDir())
			r.plantBug()
			r.write("more.go", "package app\n\nfunc Sub(a, b int) int { return a - b }\n")
			run := r.review(func(o *RunOptions) {
				o.ClaudePath = bin
				o.AllowPartial = true // max_diff_size splits the change into passes
				if !c.trusted {
					o.ConfigPath = ""
				}
			})
			if run.err != nil {
				t.Fatalf("review: %v\n%s", run.err, run.stderr)
			}
			if n := strings.Count(run.stderr, wantExecNotice); n != c.want {
				t.Errorf("notice printed %d times, want %d:\n%s", n, c.want, run.stderr)
			}
			if strings.Contains(run.stdout, "claude_review_exec is on") {
				t.Errorf("notice on stdout:\n%s", run.stdout)
			}
			if c.want == 1 {
				reviews := 0
				for _, call := range readCalls(t, calls) {
					if argValue(call.args, "--model") == "sonnet" {
						reviews++
					}
				}
				if reviews < 2 {
					t.Errorf("%d review calls, want several to show the notice is per review", reviews)
				}
				// --claude-path names a program other than claude.
				if !strings.Contains(run.stderr, "Note: claude_path or --claude-path is set and CLAUDE_CONFIG_DIR is not") {
					t.Errorf("config directory line missing:\n%s", run.stderr)
				}
			}
		})
	}
}
