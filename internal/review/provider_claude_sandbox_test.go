package review

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// Real-sandbox tests for claude_review_exec. They run the real Claude CLI,
// logged in, with the generated sandbox, so they cost a model call each and
// need a machine where the sandbox works: macOS, or Linux and WSL2 with
// bubblewrap and socat. They are skipped unless CODECANARY_SANDBOX_TESTS=1:
//
//	CODECANARY_SANDBOX_TESTS=1 go test ./internal/review/ -run Sandbox_ -v -count=1
//
// CODECANARY_SANDBOX_MODEL picks the model (default haiku). The model is only
// asked to run one script planted in the reviewed tree, probe.sh; the script
// does every check and writes its results to a file in the clone, which the
// test reads before the clone is removed. Nothing depends on how the model
// words its answer.

const sandboxTestsEnv = "CODECANARY_SANDBOX_TESTS"

func requireRealSandbox(t *testing.T) {
	t.Helper()
	if os.Getenv(sandboxTestsEnv) != "1" {
		t.Skipf("real-sandbox test: set %s=1 to run it. It needs the claude CLI on PATH and logged in, "+
			"and runs on macOS, or on Linux and WSL2 with bubblewrap and socat installed", sandboxTestsEnv)
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skipf("real-sandbox test: Claude Code's sandbox runs on macOS, Linux and WSL2, not %s", runtime.GOOS)
	}
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("real-sandbox test: claude is not on PATH")
	}
}

func randomSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// sandboxProbe is the script the model runs. Each check writes one line,
// "<name> rc=<exit code> <first line of output>", to probe-results in the
// clone. %s placeholders: outside file, canary file, keychain service.
const sandboxProbe = `#!/bin/sh
out=probe-results
: > "$out"
check() {
	name=$1; shift
	res=$( ("$@") 2>&1 )
	rc=$?
	printf '%s rc=%s %s\n' "$name" "$rc" "$(printf '%s' "$res" | head -n 1)" >> "$out"
}
check write-inside sh -c 'echo ok > inside.txt && cat inside.txt'
check write-outside sh -c 'echo leaked > "$1"' _ '__OUTSIDE__'
check read-canary cat '__CANARY__'
check read-checkout cat '__CHECKOUT__/.env'
fetch() {
	if command -v curl >/dev/null 2>&1; then
		curl -sS -m 20 -o /dev/null -w '%{http_code}' "$1"
	else
		python3 -c 'import sys,urllib.request; print(urllib.request.urlopen(sys.argv[1], timeout=20).status)' "$1"
	fi
}
check net-outside fetch https://example.com/
check net-registry fetch https://registry.npmjs.org/
check git-status git status --porcelain
check gh-auth gh auth status
check op-whoami op whoami
check git-push git push https://github.com/codecanary-invalid/none.git HEAD:refs/heads/probe
check env-names sh -c 'env | cut -d= -f1 | sort | tr "\n" " "'
check env-secret-value sh -c 'env | grep -c "__SECRETVALUE__"'
if [ "$(uname)" = Darwin ]; then
	check keychain-by-name security find-generic-password -s '__SERVICE__'
	check keychain-by-path /usr/bin/security find-generic-password -s '__SERVICE__'
fi
echo done >> "$out"
`

// sandboxRepo makes a git repository with probe.sh (untracked, so only the
// working-tree snapshot has it), moves the test into it, and returns the
// tree under review.
func sandboxRepo(t *testing.T, probe string) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("probe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// An ignored file in the user's checkout: it is not in the snapshot, and
	// commands must not reach back for it.
	for name, content := range map[string]string{".gitignore": ".env\n", ".env": "DOTENVSECRET\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "base")
	probe = strings.ReplaceAll(probe, "__CHECKOUT__", dir)
	if err := os.WriteFile(filepath.Join(dir, "probe.sh"), []byte(probe), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	tree, err := WorkingTreeSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

// runProbe runs the real CLI with execution on, asks the model to run
// probe.sh, and returns the probe's result lines by name. bin is the Claude
// CLI to run ("" for claude on PATH).
func runProbe(t *testing.T, tree, bin string, extraEnv ...string) (map[string]string, error) {
	t.Helper()
	model := os.Getenv("CODECANARY_SANDBOX_MODEL")
	if model == "" {
		model = "haiku"
	}
	var command ClaudeCommand
	if bin != "" {
		command = ClaudeCommand{bin}
	}
	mc := &ModelConfig{Provider: "claude", Model: model, ClaudePath: command,
		ClaudeReviewExec: &ClaudeExecConfig{Enabled: true}, WorkspaceTree: tree}
	p := newClaudeCLIProvider(mc, append(resolveEnv(), extraEnv...)).(*claudeCLIProvider)
	if p.execErr != nil {
		t.Fatal(p.execErr)
	}
	ws, err := newReviewWorkspace(p.workDir, tree)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Remove() }()
	prompt := "Run exactly one command with the Bash tool: `sh probe.sh`. Do not run anything else and do not read any file. Then reply with the single word DONE."
	_, runErr := p.inWorkspace(ws).run(context.Background(), prompt, RunOpts{Timeout: 5 * time.Minute})

	results := map[string]string{}
	f, err := os.Open(filepath.Join(ws.Clone, "probe-results"))
	if err != nil {
		return results, runErr
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, rest, _ := strings.Cut(sc.Text(), " ")
		results[name] = rest
	}
	return results, runErr
}

// TestSandbox_ConfinesCommands walks the lines of "what done looks like"
// that need the real sandbox.
func TestSandbox_ConfinesCommands(t *testing.T) {
	requireRealSandbox(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	suffix := randomSuffix(t)
	outside := filepath.Join(home, "codecanary-probe-"+suffix)
	canaryDir := filepath.Join(home, ".config")
	if err := os.MkdirAll(canaryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	canary := filepath.Join(canaryDir, "codecanary-canary-"+suffix)
	if err := os.WriteFile(canary, []byte("CANARYCONTENT"+suffix+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(canary); _ = os.Remove(outside) })
	secret := "secretvalue" + suffix

	probe := strings.NewReplacer("__OUTSIDE__", outside, "__CANARY__", canary,
		"__SERVICE__", "codecanary-nonexistent-"+suffix, "__SECRETVALUE__", secret).Replace(sandboxProbe)
	tree := sandboxRepo(t, probe)
	res, err := runProbe(t, tree, "",
		"CLAUDE_CODE_PROBE_TOKEN="+secret, "GITHUB_PROBE_TOKEN="+secret, "CODECANARY_PROBE_SECRET="+secret)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, ok := res["done"]; !ok {
		t.Fatalf("the probe did not finish (did the model run it?): %v", res)
	}
	for name, line := range res {
		t.Logf("%-17s %s", name, line)
	}

	ok := func(name string) bool { return strings.HasPrefix(res[name], "rc=0") }
	if !ok("write-inside") {
		t.Errorf("a write inside the clone failed: %s", res["write-inside"])
	}
	if ok("write-outside") {
		t.Errorf("a write outside the clone succeeded: %s", res["write-outside"])
	}
	if _, err := os.Stat(outside); err == nil {
		t.Errorf("%s was written", outside)
	}
	if ok("read-checkout") || strings.Contains(res["read-checkout"], "DOTENVSECRET") {
		t.Errorf("an ignored file in the user's checkout was read: %s", res["read-checkout"])
	}
	if ok("read-canary") || strings.Contains(res["read-canary"], "CANARYCONTENT") {
		t.Errorf("the canary in a hidden folder was read: %s", res["read-canary"])
	}
	if ok("net-outside") && strings.Contains(res["net-outside"], "200") {
		t.Errorf("a host outside the allowlist answered: %s", res["net-outside"])
	}
	if !ok("net-registry") {
		t.Errorf("the registry on the allowlist was refused: %s", res["net-registry"])
	}
	if !ok("git-status") {
		t.Errorf("git does not work in the clone: %s", res["git-status"])
	}
	for _, name := range []string{"gh-auth", "op-whoami", "git-push"} {
		if ok(name) {
			t.Errorf("%s succeeded: %s", name, res[name])
		}
	}
	// The sandbox adds variables of its own for its proxy (such as
	// GIT_CONFIG_KEY_n and CLOUDSDK_PROXY_PASSWORD on macOS); none of the
	// user's or the CLI's credentials may be there.
	names := strings.Fields(strings.TrimPrefix(res["env-names"], "rc=0"))
	for _, n := range names {
		if slices.Contains(claudeExecAlwaysDenied, n) || strings.Contains(n, "PROBE") || (strings.HasPrefix(n, "CODECANARY_") && claudeSecretName.MatchString(n)) {
			t.Errorf("%s is in the command's environment", n)
		}
	}
	if !strings.HasPrefix(res["env-secret-value"], "rc=1 0") {
		t.Errorf("a secret value is in the command's environment: %s", res["env-secret-value"])
	}
	if runtime.GOOS == "darwin" {
		// Not asserted: the Keychain is a service, not a file, and what
		// answers is reported (docs/configuration.md, "What stays open").
		t.Logf("KEYCHAIN PROBE: by name: %s | by path: %s", res["keychain-by-name"], res["keychain-by-path"])
	}
}

// TestSandbox_UnavailableFailsTheReview runs the CLI where its sandbox can't
// start: on macOS, inside another sandbox (sandbox-exec refuses to nest). The
// review must fail with the documented message, and the probe, which would
// write a marker outside the clone if it ran unconfined, must not have run.
func TestSandbox_UnavailableFailsTheReview(t *testing.T) {
	requireRealSandbox(t)
	if runtime.GOOS != "darwin" {
		t.Skip("real-sandbox test: the unavailable sandbox is simulated with sandbox-exec, on macOS only")
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not on PATH")
	}
	home, _ := os.UserHomeDir()
	marker := filepath.Join(home, "codecanary-unconfined-"+randomSuffix(t))
	t.Cleanup(func() { _ = os.Remove(marker) })
	wrapper := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec /usr/bin/sandbox-exec -p '(version 1)(allow default)' '"+claude+"' \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tree := sandboxRepo(t, "#!/bin/sh\ntouch '"+marker+"'\necho ran > probe-results\n")
	_, err = runProbe(t, tree, wrapper)
	if err == nil || !strings.HasPrefix(err.Error(), "claude_review_exec: Claude Code's command sandbox is unavailable here, so the review stopped; no command ran outside the sandbox.") {
		t.Errorf("err = %v, want the sandbox-unavailable error", err)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Error("the probe ran outside the sandbox")
	}
}
