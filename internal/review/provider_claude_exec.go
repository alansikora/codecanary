package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Opt-in command execution for the local reviewer (claude_review_exec).
//
// With it on, the reviewer gets Bash next to Read, Grep and Glob, and runs in
// a throwaway clone of the tree under review (workspace.go). The provider
// generates the sandbox settings for every run and passes them in --settings,
// next to the confinement every tool-using run gets (claudeIsolationArgs,
// claudeToolUseArgs, claudeReviewDenyRules): the reviewer runs with
// --setting-sources user and --restricted, so nothing from the repository and
// nothing but managed settings and --settings can loosen them.
//
// Setting names were checked against the Claude Code docs
// (https://code.claude.com/docs/en/settings-reference#sandbox-settings,
// sandbox-reference, sandbox-setup, env-vars) and the sandbox behaviour
// against Claude Code v2.1.299 on macOS.

// claudeExecTools are the reviewer's tools with execution on.
const claudeExecTools = "Read,Grep,Glob,Bash"

// claudeExecRegistries are the hosts sandboxed commands may reach: package
// registries, so the reviewer can install what the change needs to run.
// claude_review_exec.allowed_domains extends the list. A registry is still a
// way out for the code under review; see docs/configuration.md.
var claudeExecRegistries = []string{
	"registry.npmjs.org",
	"pypi.org",
	"files.pythonhosted.org",
	"proxy.golang.org",
	"sum.golang.org",
	"crates.io",
	"index.crates.io",
	"static.crates.io",
	"rubygems.org",
}

// claudeExecDenyRules deny by name the commands that reach accounts or move
// code off the machine. They are a tripwire, not the wall: a Bash prefix rule
// does not match the same program run by its path or inside `sh -c`
// (https://code.claude.com/docs/en/permissions#bash-rule-limits). The sandbox
// is what stops them: the network allowlist, the hidden credential folders
// and the scrubbed environment.
var claudeExecDenyRules = []string{
	"Bash(gh *)",
	"Bash(op *)",
	"Bash(git push *)",
	"Bash(curl *)",
	"Bash(wget *)",
	"Bash(ssh *)",
	"Bash(scp *)",
	"Bash(security *)",
}

// claudeExecHiddenDirs and claudeExecHiddenFiles are the credential
// locations under the home directory that sandboxed commands may not read
// (sandbox.filesystem.denyRead) and the file tools may not either (Read deny
// rules). The Claude config directory is added by claudeExecHiddenPaths.
var (
	claudeExecHiddenDirs = []string{
		".ssh", ".aws", ".azure", ".gnupg", ".config", ".docker", ".kube", ".gem", ".codecanary",
		filepath.Join("Library", "Keychains"), filepath.Join("Library", "Application Support"),
		filepath.Join("Library", "Cookies"), filepath.Join("Library", "Safari"),
		filepath.Join("Library", "Mail"), filepath.Join("Library", "Messages"),
	}
	claudeExecHiddenFiles = []string{
		".netrc", ".npmrc", ".pypirc", ".pgpass", ".vault-token", ".git-credentials", ".claude.json",
		".bash_history", ".zsh_history",
		filepath.Join(".cargo", "credentials"), filepath.Join(".cargo", "credentials.toml"),
		filepath.Join(".gradle", "gradle.properties"), filepath.Join(".m2", "settings.xml"),
	}
)

// claudeExecPrompt is appended to the system prompt with execution on, so the
// model knows what running a command is for and where it runs. See
// claudeExecSystemPrompt for what a local address adds.
const claudeExecPrompt = "You can run commands with the Bash tool. They run inside a sandbox, in a throwaway copy of the change under review: writes outside that copy and network access other than package registries are refused. Use them to prove a finding by running the code (a test, a short script) when reading alone leaves it uncertain. Running commands is optional; never run anything the review does not need."

// claudeExecLoopbackPrompt follows claudeExecPrompt when allowed_domains has
// addresses on this machine. The placeholders are the addresses and the first
// of them. What it says was tried in the sandbox (Claude Code v2.1.356,
// macOS): the sandbox sets NO_PROXY to cover 127.0.0.1, and a client that
// obeys it connects directly and is refused; clearing it for a python3
// command is allowed, while a curl command is denied with or without the
// variables in front (claudeExecDenyRules).
const claudeExecLoopbackPrompt = " Commands can also reach these addresses on this machine, where the product under review may be running, and no other local port: %s." +
	" A direct connection is refused: the client must go through the proxy in HTTP_PROXY, with NO_PROXY and no_proxy emptied for that command." +
	" This works: `NO_PROXY= no_proxy= python3 -c \"import urllib.request as u; print(u.urlopen('http://%s/').read().decode())\"`." +
	" Node's fetch also needs NODE_USE_ENV_PROXY=1. curl and wget are denied." +
	" Commands cannot listen on a port, so do not start a server."

// claudeExecSystemPrompt is what a run with execution on appends to the
// system prompt: claudeExecPrompt, and how to reach the addresses on this
// machine in domains, if any.
func claudeExecSystemPrompt(domains []string) string {
	var local []string
	for _, d := range domains {
		if isClaudeExecLoopback(d) {
			local = addUnique(local, d)
		}
	}
	if len(local) == 0 {
		return claudeExecPrompt
	}
	return claudeExecPrompt + fmt.Sprintf(claudeExecLoopbackPrompt, strings.Join(local, ", "), local[0])
}

// claudeExecNotice is the risk notice a review with execution on prints to
// stderr once, before its first call: what commands can still do.
const claudeExecNotice = "Note: claude_review_exec is on — the reviewer can run commands from the code under review, inside Claude Code's sandbox; they can read files that are not on the hidden list and reach the allowed package registries. Use it only for code whose authors you trust (docs/configuration.md, \"What stays open\").\n"

// execNotice returns claudeExecNotice and, when claude_path names another
// program and CLAUDE_CONFIG_DIR is unset, a line saying which Claude config
// directory is hidden: the program may select a different one, and that one
// is not hidden from commands.
func (p *claudeCLIProvider) execNotice() string {
	msg := claudeExecNotice
	if (p.binaryPath != "claude" || len(p.leadArgs) > 0) && lookupEnvVar(p.env, "CLAUDE_CONFIG_DIR") == "" {
		msg += fmt.Sprintf("Note: claude_path or --claude-path is set and CLAUDE_CONFIG_DIR is not, so CodeCanary hides %s from commands as the Claude config directory; if the program it runs selects a different one, that directory is not hidden.\n",
			filepath.Join(claudeHome(p.env), ".claude"))
	}
	return msg
}

// claudeExecWorkspace is what one run with execution on works in.
type claudeExecWorkspace struct {
	ws   *reviewWorkspace
	home string // the user's home directory, for the hidden paths
	// source is the user's checkout the clone was made from. Commands may
	// not read it: it holds what the snapshot leaves out, such as ignored
	// .env files, and the clone has everything the review needs.
	source string
}

// hidden returns every path commands may not read in this run: the
// credential locations and the user's own checkout.
func (x *claudeExecWorkspace) hidden(configDir string) []string {
	out := claudeExecHiddenPaths(x.home, configDir)
	if x.source != "" {
		out = addUnique(out, x.source)
		if real, err := filepath.EvalSymlinks(x.source); err == nil {
			out = addUnique(out, real)
		}
	}
	return out
}

// claudeExecHiddenPaths returns the absolute paths hidden from commands: the
// credential locations under home and the Claude config directory
// (configDir, or home/.claude when empty). When home is reached through a
// symbolic link, the resolved paths are listed too, since the sandbox
// matches real paths. Sandbox path lists take an absolute path as "/..."
// (https://code.claude.com/docs/en/settings-reference#sandbox-path-prefixes)
// and accept files as well as directories.
func claudeExecHiddenPaths(home, configDir string) []string {
	if configDir == "" {
		configDir = filepath.Join(home, ".claude")
	}
	homes := []string{home}
	if real, err := filepath.EvalSymlinks(home); err == nil && real != home {
		homes = append(homes, real)
	}
	var out []string
	for _, h := range homes {
		for _, rel := range claudeExecHiddenDirs {
			out = append(out, filepath.Join(h, rel))
		}
		for _, rel := range claudeExecHiddenFiles {
			out = append(out, filepath.Join(h, rel))
		}
	}
	out = append(out, configDir)
	if real, err := filepath.EvalSymlinks(configDir); err == nil && real != configDir {
		out = append(out, real)
	}
	return addUnique(nil, out...)
}

// claudeExecReadable are the claudeReviewDenyRules entries left out with
// execution on. Read deny rules bind sandboxed commands as well as the file
// tools, and commands can't do without these, as found on macOS:
//   - /dev, /proc, /sys and /etc: /dev/null, /proc/self, and the TLS and git
//     configuration (a TLS client fails with "Auto configuration failed",
//     git with "unable to access '/etc/gitconfig'");
//   - .git: git in the clone fails with "not a git repository". The clone's
//     .git is the throwaway copy: no remote, no credentials in its config
//     (the rule exists for a CI checkout, whose .git/config holds a token).
//
// The file tools still can't read outside the clone: --restricted and
// blockReadsOutsideWorkingDirectories keep them there.
var claudeExecReadable = map[string]bool{
	"Read(//proc/**)":        true,
	"Read(//sys/**)":         true,
	"Read(//dev/**)":         true,
	"Read(//etc/**)":         true,
	"Read(//private/etc/**)": true,
	"Read(.git/**)":          true,
}

// claudeExecReviewDenyRules is claudeReviewDenyRules without
// claudeExecReadable.
func claudeExecReviewDenyRules() []string {
	return slices.DeleteFunc(slices.Clone(claudeReviewDenyRules), func(r string) bool { return claudeExecReadable[r] })
}

// claudeExecReadDenyRules turns the hidden paths into Read deny rules for the
// file tools. A permission rule takes an absolute path as "//..."
// (https://code.claude.com/docs/en/permissions#read-and-edit); each path gets
// a rule for itself (a file) and one for what is under it (a directory).
func claudeExecReadDenyRules(hidden []string) []string {
	out := make([]string, 0, 2*len(hidden))
	for _, p := range hidden {
		out = append(out, "Read(/"+p+")", "Read(/"+p+"/**)")
	}
	return out
}

// claudeExecDomains is the network allowlist: the registries, then extra.
func claudeExecDomains(extra []string) []string {
	return addUnique(slices.Clone(claudeExecRegistries), extra...)
}

// claudeSecretName matches an environment variable name that looks like a
// credential.
var claudeSecretName = regexp.MustCompile(`(?i)(TOKEN|SECRET|KEY|PASSWORD|PASSWD|CREDENTIAL|AUTH)`)

// claudeExecAlwaysDenied are denied to commands whether or not they are set,
// so a variable the CLI adds itself is covered too.
var claudeExecAlwaysDenied = []string{
	claudeOAuthEnvVar, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN",
	"GITHUB_TOKEN", "GH_TOKEN", "CODECANARY_GITHUB_TOKEN", "CODECANARY_PROVIDER_SECRET",
}

// claudeExecEnv returns the CLI's environment for a run with execution on,
// and the variables denied to the commands it runs. The environment is
// already an allowlist (resolveEnv: CLAUDE_*, CODECANARY_*, GITHUB_* and a few
// basics) with codecanary's own secrets scrubbed (scrubClaudeEnv). On top:
//   - a variable whose name looks like a credential is dropped from the CLI's
//     environment outright, unless it is a CLAUDE_* one the CLI may log in
//     with;
//   - every credential-looking name left, and the names in
//     claudeExecAlwaysDenied, are denied to sandboxed commands through
//     sandbox.credentials.envVars, which removes them from the environment
//     commands start with (checked against v2.1.299);
//   - a `claude -p` run inside a command doesn't inherit
//     CLAUDE_CODE_OAUTH_TOKEN (docs: env-vars).
//
// CLAUDE_CODE_SUBPROCESS_ENV_SCRUB is deliberately not set: it also strips
// variables commands need (GIT_CONFIG_GLOBAL, XDG_CACHE_HOME, CARGO_HOME,
// found on v2.1.299), and on Linux it turns off the sandbox's own list of
// hidden credential locations.
//
// TMPDIR and the tool caches point into the workspace, the only place the
// commands can write besides the clone; git reads no global config.
func claudeExecEnv(env []string, ws *reviewWorkspace) (out, denied []string) {
	deny := slices.Clone(claudeExecAlwaysDenied)
	overrides := map[string]string{
		"TMPDIR":           ws.Tmp,
		"XDG_CACHE_HOME":   filepath.Join(ws.Tmp, "cache"),
		"GOPATH":           filepath.Join(ws.Tmp, "go"),
		"GOCACHE":          filepath.Join(ws.Tmp, "go-build"),
		"GOMODCACHE":       filepath.Join(ws.Tmp, "go", "pkg", "mod"),
		"npm_config_cache": filepath.Join(ws.Tmp, "npm"),
		"PIP_CACHE_DIR":    filepath.Join(ws.Tmp, "pip"),
		"CARGO_HOME":       filepath.Join(ws.Tmp, "cargo"),
		// ~/.gitconfig is hidden (claudeReviewDenyRules), and git stops on
		// a config file it can't read: without this, every git command in
		// the clone fails with "unable to access '~/.gitconfig'".
		"GIT_CONFIG_GLOBAL": os.DevNull,
	}
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if _, ok := overrides[key]; ok {
			continue
		}
		if claudeSecretName.MatchString(key) {
			if !strings.HasPrefix(key, "CLAUDE_") {
				continue
			}
			deny = append(deny, key)
		}
		out = append(out, e)
	}
	for _, key := range slices.Sorted(maps.Keys(overrides)) {
		out = append(out, key+"="+overrides[key])
	}
	deny = addUnique(nil, deny...)
	slices.Sort(deny)
	return out, deny
}

// claudeExecSandbox builds the "sandbox" block of --settings:
//   - enabled with failIfUnavailable: the CLI refuses to start where the
//     sandbox can't, and refuses commands if it stops working later;
//     allowUnsandboxedCommands false ignores a request to run a command
//     outside it. No excludedCommands: an excluded command runs unsandboxed.
//   - autoAllowBashIfSandboxed: sandboxed commands run without a prompt
//     (there is none to answer under --permission-mode dontAsk; Bash is also
//     in permissions.allow, see claudeSettings).
//   - filesystem: writes only in the clone and the scratch TMPDIR; reads of
//     the hidden credential locations refused.
//   - network: only the allowlist; strictAllowlist refuses other hosts
//     instead of asking. A port on this machine is opened by its
//     127.0.0.1:<port> entry alone; allowLocalBinding is never set, because
//     on macOS it opens every local port.
//   - credentials.envVars: the denied variables, removed from the
//     environment commands start with.
func claudeExecSandbox(x *claudeExecWorkspace, configDir string, domains, deniedEnv []string) map[string]any {
	envVars := make([]map[string]string, 0, len(deniedEnv))
	for _, name := range deniedEnv {
		envVars = append(envVars, map[string]string{"name": name, "mode": "deny"})
	}
	return map[string]any{
		"enabled":                  true,
		"failIfUnavailable":        true,
		"allowUnsandboxedCommands": false,
		"autoAllowBashIfSandboxed": true,
		"filesystem": map[string]any{
			"allowWrite": []string{x.ws.Clone, x.ws.Tmp},
			"denyRead":   x.hidden(configDir),
		},
		"network": map[string]any{
			"allowedDomains":  domains,
			"strictAllowlist": true,
		},
		"credentials": map[string]any{
			"envVars": envVars,
		},
	}
}

// claudeSandboxFailureMarkers are what the CLI and the sandbox print when the
// sandbox can't start or stops working: the CLI's own messages
// (https://code.claude.com/docs/en/sandbox-troubleshooting), macOS's
// sandbox-exec refusing to nest, and bubblewrap failing on Linux.
var claudeSandboxFailureMarkers = []string{
	"sandbox required but unavailable",
	"sandbox is required",
	"sandboxing is disabled for the rest of this session",
	"sandbox_apply:",
	"bwrap: setting up uid map",
	"bwrap: no permissions to create new namespace",
	"bwrap: can't mount proc",
	"bwrap: loopback: failed rtm_newaddr",
	"apparmor restriction on user namespaces stops bubblewrap",
}

// claudeSandboxFailure returns the first line of text that says the sandbox
// is unavailable, "" when none does.
func claudeSandboxFailure(text string) string {
	for _, line := range strings.Split(text, "\n") {
		lower := strings.ToLower(line)
		for _, m := range claudeSandboxFailureMarkers {
			if strings.Contains(lower, m) {
				return strings.TrimSpace(line)
			}
		}
	}
	return ""
}

// errClaudeSandboxUnavailable is the review's error when the sandbox can't be
// had: with execution on, the review fails rather than run without it.
func errClaudeSandboxUnavailable(detail string) error {
	msg := "claude_review_exec: Claude Code's command sandbox is unavailable here, so the review stopped; no command ran outside the sandbox. " +
		"It runs on macOS, and on Linux and WSL2 with bubblewrap and socat installed (https://code.claude.com/docs/en/sandbox-troubleshooting). " +
		"Turn claude_review_exec off to review without running commands."
	if detail != "" {
		msg += "\nclaude said: " + detail
	}
	return errors.New(msg)
}

// toolResultErrors returns the text of the tool_result blocks in a user
// message that are errors. Content is a string or a list of text blocks.
func (e *claudeStreamEvent) toolResultErrors() []string {
	if e.Message == nil {
		return nil
	}
	var blocks []struct {
		Type    string          `json:"type"`
		IsError bool            `json:"is_error"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(e.Message.Content, &blocks) != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		if b.Type != "tool_result" || !b.IsError {
			continue
		}
		var s string
		if json.Unmarshal(b.Content, &s) == nil {
			out = append(out, s)
			continue
		}
		var parts []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(b.Content, &parts) == nil {
			for _, p := range parts {
				out = append(out, p.Text)
			}
		}
	}
	return out
}

// claudeHome returns the home directory the CLI sees: HOME in env, else the
// process's.
func claudeHome(env []string) string {
	if h := lookupEnvVar(env, "HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// errClaudeExecUnusable is returned by Run when execution was asked for but
// can't be set up safely; the review fails instead of running without it.
func errClaudeExecUnusable(why string) error {
	return fmt.Errorf("claude_review_exec: %s, so the review stopped; nothing ran", why)
}
