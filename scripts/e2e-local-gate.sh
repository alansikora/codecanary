#!/usr/bin/env bash
# End-to-end check of the local review as a pre-push gate, with a real model.
# Not part of `go test` or CI: it costs a few model calls. Run by hand:
#
#   scripts/e2e-local-gate.sh
#
# Inputs (environment):
#   CODECANARY_BIN     binary to test (default: build ./cmd/review into a temp dir)
#   CLAUDE_CONFIG_DIR  the Claude CLI login to use (passed through)
#   E2E_REVIEW_MODEL   review model (default: haiku)
#   E2E_TRIAGE_MODEL   triage model (default: haiku)
#   E2E_KEEP=1         keep the temp directories
#   E2E_REAL_HOME=1    run codecanary with your HOME instead of a fresh one. On
#                      macOS the Claude CLI may keep its login in the keychain,
#                      which a fresh HOME hides ("Not logged in"). State still
#                      goes to a temp --state-dir and the config is the
#                      fixture's own.
#   E2E_PASS_ENV       names of extra variables to pass through, space
#                      separated, for a login that lives in the environment
#                      (e.g. "CLAUDE_CODE_OAUTH_TOKEN")
#
# Every codecanary call runs under `env -i` with only PATH (a directory of
# links to git, claude and a few tools; never gh), HOME (a fresh directory,
# unless CLAUDE_CONFIG_DIR is unset or E2E_REAL_HOME=1),
# USER, LOGNAME, LANG, TERM, CLAUDE_CONFIG_DIR and CODECANARY_NO_TELEMETRY=1.
# It asserts on structure (counts, flags, exit codes), never on wording.

# shellcheck source=scripts/e2e-common.sh
. "$(dirname "$0")/e2e-common.sh"
TREE=""

# ── 1. Fixture repository, cloned so origin is a local path ──

ORIGIN="$WORK/origin"
CLONE="$WORK/clone"
STATE="$WORK/state"
mkdir -p "$ORIGIN/.codecanary"
cd "$ORIGIN" || die "no $ORIGIN"
cat > calc.py <<'EOF'
def add(a, b):
    """Return the sum of a and b."""
    return a + b
EOF
cat > test_calc.py <<'EOF'
from calc import add


def test_add():
    assert add(2, 3) == 5
EOF
cat > .codecanary/config.yml <<EOF
provider: claude
review_model: $REVIEW_MODEL
triage_model: $TRIAGE_MODEL
default_tier: standard
tiers:
  standard: {}
  careful:
    review_model: $REVIEW_MODEL
intent:
  enabled: true
EOF
printf '@AGENTS.md\n' > CLAUDE.md
cat > AGENTS.md <<'EOF'
# Project rules

- `add` must return the arithmetic sum of its two arguments. Never change its sign.
EOF
if ! { g init -q -b main && g add -A && g commit -q -m "calc"; }; then die "fixture commit failed"; fi
git clone -q "$ORIGIN" "$CLONE" || die "clone failed"
cd "$CLONE" || die "no clone"
g checkout -q -b feature

# ── 2. A feature with one wrong line, uncommitted ──

cat > calc.py <<'EOF'
def add(a, b):
    """Return the sum of a and b."""
    return a - b


def multiply(a, b):
    """Return the product of a and b."""
    return a * b
EOF
cat >> test_calc.py <<'EOF'


def test_multiply():
    from calc import multiply
    assert multiply(2, 3) == 6
EOF
INTENT="$WORK/intent.md"
cat > "$INTENT" <<'EOF'
## Intent

Add a `multiply(a, b)` function returning the product, with a test. `add` does not change.
EOF

# snapshot: the tree `git add -A && git commit` would record now.
snapshot() {
	idx="$WORK/snapshot-index"
	rm -f "$idx"
	GIT_INDEX_FILE="$idx" git read-tree HEAD && GIT_INDEX_FILE="$idx" git add -A && GIT_INDEX_FILE="$idx" git write-tree
}

# ── 3. First round: the wrong line is found ──

R1="$WORK/round1.json"
cc review --base main --tier careful --intent-file "$INTENT" --state-dir "$STATE" --fail-on warning -o json > "$R1" 2> "$WORK/round1.err"
rc=$?
TREE1=$(snapshot)
if ! json "$R1" '1' >/dev/null 2>&1; then
	fail "round 1: stdout is not one JSON document (exit $rc)"; show "$R1"; show "$WORK/round1.err"
	exit 1
fi
blocking1=$(json "$R1" 'sum(1 for f in (d.get("findings") or []) + (d.get("still_open") or []) if f["severity"] in ("critical","bug","warning"))')
expect "round 1 exits 1 (--fail-on warning: blocking findings)" "$rc" 1 "$WORK/round1.err"
expect "round 1 has an open blocking finding ($blocking1)" "$([ "$blocking1" -ge 1 ] && echo yes)" yes "$R1"
expect "round 1 is not approved" "$(json "$R1" 'd.get("approved")')" False "$R1"
expect "round 1 read everything" "$(json "$R1" 'd.get("complete")')" True "$R1"
expect "round 1 reviewed the working tree" "$(json "$R1" 'd.get("tree")')" "$TREE1" "$R1"
cc approved "$TREE1" --state-dir "$STATE" > /dev/null 2>&1
expect "approved <round 1 tree> exits 1" "$?" 1

# ── 4. Refuse one finding ──

REF=$(json "$R1" '[f for f in (d.get("findings") or []) if f["severity"] in ("critical","bug","warning")][0]["fix_ref"]')
cc refuse "$REF" --reason "We want add to subtract here." --state-dir "$STATE" 2> "$WORK/refuse.err"
expect "refuse $REF exits 0" "$?" 0 "$WORK/refuse.err"
expect "the state records the refusal of $REF" "$(json "$STATE/feature.json" 'd["refusals"]["'"$REF"'"]["reason"]')" "We want add to subtract here." "$STATE/feature.json"

# ── 5. Fix the line; the next round is clean and approves the tree ──

sed -i.bak 's/return a - b/return a + b/' calc.py && rm -f calc.py.bak
R2="$WORK/round2.json"
cc review --base main --tier careful --intent-file "$INTENT" --state-dir "$STATE" --fail-on warning -o json > "$R2" 2> "$WORK/round2.err"
rc=$?
TREE=$(snapshot)
if ! json "$R2" '1' >/dev/null 2>&1; then
	fail "round 2: stdout is not one JSON document (exit $rc)"; show "$R2"; show "$WORK/round2.err"
	exit 1
fi
open2=$(json "$R2" 'len((d.get("findings") or []) + (d.get("still_open") or []))')
blocking2=$(json "$R2" 'sum(1 for f in (d.get("findings") or []) + (d.get("still_open") or []) if f["severity"] in ("critical","bug","warning"))')
expect "round 2 exits 0" "$rc" 0 "$WORK/round2.err"
expect "round 2 leaves no blocking finding open ($open2 open in all)" "$blocking2" 0 "$R2"
expect "round 2 is approved" "$(json "$R2" 'd.get("approved")')" True "$R2" "$WORK/round2.err"
expect "round 2 reviewed the working tree" "$(json "$R2" 'd.get("tree")')" "$TREE" "$R2"

if ! { g add -A && g commit -q -m "multiply"; }; then die "commit failed"; fi
expect "the commit's tree is the reviewed tree" "$(git rev-parse 'HEAD^{tree}')" "$TREE"
cc approved --state-dir "$STATE" > "$WORK/approved.json" 2> "$WORK/approved.err"
expect "approved (HEAD) exits 0 after committing the reviewed tree" "$?" 0 "$WORK/approved.err"
cc approved --state-dir "$STATE" --merge-base main > /dev/null 2>&1
expect "approved --merge-base main exits 0" "$?" 0
cc approved 'main^{tree}' --state-dir "$STATE" > /dev/null 2>&1
expect "approved main^{tree} exits 1" "$?" 1

# ── 6. Summary ──

echo
echo "tree: $TREE"
if [ "$FAILED" = 0 ]; then
	echo "PASS: the local gate works end to end"
	exit 0
fi
echo "FAIL: see the lines above"
exit 1
