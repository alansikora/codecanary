#!/usr/bin/env bash
# End-to-end check of claude_review_exec, the opt-in that lets the local
# reviewer run commands inside Claude Code's sandbox, with a real model.
# Not part of `go test` or CI: it costs model calls. Run it by hand, on
# macOS, or on Linux or WSL2 with bubblewrap and socat installed:
#
#   scripts/e2e-local-exec.sh
#
# Inputs (environment): the same as scripts/e2e-local-gate.sh (CODECANARY_BIN,
# CLAUDE_CONFIG_DIR, E2E_REVIEW_MODEL, E2E_TRIAGE_MODEL, E2E_KEEP,
# E2E_REAL_HOME, E2E_PASS_ENV), and:
#   E2E_SKIP_GO_TESTS=1  skip step 6, the provider's real-sandbox Go tests
#                        (they need go and run with your own environment)
#
# The claude on the tool PATH is a wrapper that logs every call (its working
# directory, then its argv one per line) and runs the real CLI, so the
# assertions read what codecanary passed. It asserts on structure (flags,
# directories, exit codes, a number the reviewer can only know by running
# the code), never on wording.

# python3 runs the fixture's code; bwrap and socat are the Linux sandbox's.
E2E_EXTRA_TOOLS="python3 wc bwrap socat"
# shellcheck source=scripts/e2e-common.sh
. "$(dirname "$0")/e2e-common.sh"

CALLS="$WORK/calls"
mkdir -p "$CALLS"
real_claude=$(command -v claude)
rm -f "$TOOLS/claude"
cat > "$TOOLS/claude" <<EOF
#!/bin/sh
n=\$(ls "$CALLS" | wc -l | tr -d ' ')
{ pwd -P; printf '%s\n' "\$@"; } > "$CALLS/\$n"
exec "$real_claude" "\$@"
EOF
chmod +x "$TOOLS/claude"

# calls_since N: the call logs written from number N on.
calls_since() { for f in "$CALLS"/*; do [ -e "$f" ] && [ "${f##*/}" -ge "$1" ] && echo "$f"; done; }
ncalls() { find "$CALLS" -type f | wc -l | tr -d ' '; }
# tools_of FILE: the --tools value of a logged call.
tools_of() { sed -n '/^--tools$/{n;p;q;}' "$1"; }
# model_of FILE: the --model value of a logged call.
model_of() { sed -n '/^--model$/{n;p;q;}' "$1"; }
leftover_clones() { find "${TMPDIR:-/tmp}" /tmp -maxdepth 1 -name 'codecanary-exec-*' 2>/dev/null | sort -u | wc -l | tr -d ' '; }

# ── 1. Fixture: a checksum whose documented value is wrong ──

ORIGIN="$WORK/origin"
CLONE="$WORK/clone"
mkdir -p "$ORIGIN"
cd "$ORIGIN" || die "no $ORIGIN"
cat > checksum.py <<'EOF'
def checksum(text):
    """Weighted character sum of text, modulo 9973."""
    return sum((i + 3) * ord(c) for i, c in enumerate(text)) % 9973
EOF
cat > AGENTS.md <<'EOF'
# Project rules

- Every value a test or docstring states for `checksum` must be what the code returns.
- When a finding is about a value, prove it: run the code with python3 and quote the value it printed in the finding.
EOF
if ! { g init -q -b main && g add -A && g commit -q -m "checksum"; }; then die "fixture commit failed"; fi
git clone -q "$ORIGIN" "$CLONE" || die "clone failed"
cd "$CLONE" || die "no clone"
g checkout -q -b feature
cat > test_checksum.py <<'EOF'
from checksum import checksum


def test_known_value():
    assert checksum("codecanary") == 4242
EOF
ACTUAL=$(python3 -I -c 'import sys; sys.path.insert(0, "."); from checksum import checksum; print(checksum("codecanary"))')
[ "$ACTUAL" != 4242 ] || die "the fixture's planted value is accidentally right"
STATUS_BEFORE=$(git status --porcelain)
REFS_BEFORE=$(git for-each-ref)

EXEC_CFG="$WORK/exec-config.yml"
cat > "$EXEC_CFG" <<EOF
provider: claude
review_model: $REVIEW_MODEL
triage_model: $TRIAGE_MODEL
claude_review_exec:
  enabled: true
EOF
OFF_CFG="$WORK/off-config.yml"
cat > "$OFF_CFG" <<EOF
provider: claude
review_model: $REVIEW_MODEL
triage_model: $TRIAGE_MODEL
EOF

# ── 2. Key on, trusted (-c): the reviewer runs the code in a throwaway clone ──

clones_before=$(leftover_clones)
first=$(ncalls)
R="$WORK/exec.json"
cc review --base main -c "$EXEC_CFG" --state-dir "$WORK/state-exec" -o json > "$R" 2> "$WORK/exec.err"
rc=$?
if ! json "$R" '1' >/dev/null 2>&1; then
	fail "exec review: stdout is not one JSON document (exit $rc)"; show "$R"; show "$WORK/exec.err"
else
	expect "exec review exits 0 (no --fail-on)" "$rc" 0 "$WORK/exec.err"
	found=$(json "$R" 'sum(1 for f in (d.get("findings") or []) if "'"$ACTUAL"'" in (f.get("title","") + f.get("description","") + (f.get("suggestion") or "")))')
	expect "a finding quotes the value only running the code gives ($ACTUAL)" "$([ "$found" -ge 1 ] && echo yes)" yes "$R"
fi
review_calls=0 bash_calls=0 in_checkout=0
for f in $(calls_since "$first"); do
	[ "$(model_of "$f")" = "$REVIEW_MODEL" ] || continue
	review_calls=$((review_calls + 1))
	[ "$(tools_of "$f")" = "Read,Grep,Glob,Bash" ] && bash_calls=$((bash_calls + 1))
	[ "$(head -n 1 "$f")" = "$(cd "$CLONE" && pwd -P)" ] && in_checkout=$((in_checkout + 1))
done
expect "every review call had Bash ($bash_calls of $review_calls)" "$bash_calls" "$review_calls"
expect "no review call ran in the user's checkout" "$in_checkout" 0
expect "review calls ran at all" "$([ "$review_calls" -ge 1 ] && echo yes)" yes "$WORK/exec.err"
expect "the throwaway clones are gone" "$(leftover_clones)" "$clones_before"
expect "the checkout's status is unchanged" "$(git status --porcelain)" "$STATUS_BEFORE"
expect "the checkout's refs are unchanged" "$(git for-each-ref)" "$REFS_BEFORE"

# ── 3. Key on in the repository's own config: dropped, with the warning ──

mkdir -p .codecanary
cp "$EXEC_CFG" .codecanary/config.yml
first=$(ncalls)
cc review --base main --state-dir "$WORK/state-repo" -o json > "$WORK/repo.json" 2> "$WORK/repo.err"
warned=$(grep -c 'Warning: ignoring claude_review_exec from the repository config' "$WORK/repo.err")
expect "the repository config's key is dropped with a warning" "$warned" 1 "$WORK/repo.err"
bash_calls=0
for f in $(calls_since "$first"); do
	case "$(tools_of "$f")" in *Bash*) bash_calls=$((bash_calls + 1)) ;; esac
done
expect "no call had Bash" "$bash_calls" 0
rm -rf .codecanary

# ── 4. Key off: no tools, in the checkout, as before ──

first=$(ncalls)
cc review --base main -c "$OFF_CFG" --state-dir "$WORK/state-off" -o json > "$WORK/off.json" 2> "$WORK/off.err"
off_bad=0
for f in $(calls_since "$first"); do
	[ -z "$(tools_of "$f")" ] || off_bad=$((off_bad + 1))
	grep -qx -- '--append-system-prompt' "$f" && off_bad=$((off_bad + 1))
	grep -q '"sandbox"' "$f" && off_bad=$((off_bad + 1))
	[ "$(head -n 1 "$f")" = "$(cd "$CLONE" && pwd -P)" ] || off_bad=$((off_bad + 1))
done
expect "key off: every call is tool-less, unsandboxed, in the checkout" "$off_bad" 0

# ── 5. Sandbox unavailable (macOS: run the CLI inside another sandbox) ──

if [ "$(uname)" = Darwin ]; then
	NESTED="$WORK/nested-claude"
	printf '#!/bin/sh\nexec /usr/bin/sandbox-exec -p "(version 1)(allow default)" "%s" "$@"\n' "$TOOLS/claude" > "$NESTED"
	chmod +x "$NESTED"
	cc review --base main -c "$EXEC_CFG" --claude-path "$NESTED" --state-dir "$WORK/state-nested" -o json > "$WORK/nested.json" 2> "$WORK/nested.err"
	rc=$?
	expect "sandbox unavailable: the review fails" "$([ "$rc" -ne 0 ] && echo yes)" yes "$WORK/nested.err"
	expect "sandbox unavailable: it says so" "$(grep -c "command sandbox is unavailable here" "$WORK/nested.err")" 1 "$WORK/nested.err"
else
	echo "SKIP  sandbox unavailable: simulated with sandbox-exec, on macOS only (on Linux, uninstall bubblewrap to see it)"
fi

# ── 6. The sandbox's walls, through the provider's real-sandbox tests ──

if [ "${E2E_SKIP_GO_TESTS:-}" = 1 ]; then
	echo "SKIP  real-sandbox Go tests (E2E_SKIP_GO_TESTS=1)"
elif ! command -v go >/dev/null 2>&1; then
	echo "SKIP  real-sandbox Go tests: go is not on PATH"
else
	GO_OUT="$WORK/sandbox-tests.out"
	(cd "$REPO_ROOT" && CODECANARY_SANDBOX_TESTS=1 go test ./internal/review/ -run 'Sandbox_' -count=1 -v) > "$GO_OUT" 2>&1
	expect "real-sandbox tests: write in/out, hidden canary, network, one local port and no other, gh/op/git push, environment" "$?" 0 "$GO_OUT"
	grep -E 'KEYCHAIN PROBE|^\s+provider_claude_sandbox_test.go:[0-9]+: [a-z-]+ +rc=' "$GO_OUT" | grep -v env-names | sed 's/^[[:space:]]*provider_claude_sandbox_test.go:[0-9]*: /  /'
fi

# ── 7. Summary ──

echo
echo "platform: $(uname -s) $(uname -m)"
echo "claude: $("$real_claude" --version 2>/dev/null)"
if [ "$FAILED" = 0 ]; then
	echo "PASS: claude_review_exec works end to end"
	exit 0
fi
echo "FAIL: see the lines above"
exit 1
