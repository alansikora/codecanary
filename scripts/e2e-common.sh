# shellcheck shell=bash disable=SC2034 # its variables are read by the scripts that source it
# Shared by the end-to-end scripts (e2e-local-gate.sh, e2e-local-exec.sh):
# helpers, the minimal tool PATH, the codecanary build and cc(), which runs
# codecanary in a minimal environment. Source it; it is not run on its own.
# A script may set E2E_EXTRA_TOOLS (names, space separated) before sourcing
# to link more tools onto the PATH.
set -u

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
REVIEW_MODEL=${E2E_REVIEW_MODEL:-haiku}
TRIAGE_MODEL=${E2E_TRIAGE_MODEL:-haiku}
WORK=$(mktemp -d "${TMPDIR:-/tmp}/codecanary-e2e.XXXXXX")
FAILED=0

# shellcheck disable=SC2329 # invoked by the trap
cleanup() {
	if [ "${E2E_KEEP:-}" = 1 ]; then
		echo "Kept: $WORK" >&2
	else
		rm -rf "$WORK"
	fi
}
trap cleanup EXIT

die() { echo "e2e: $*" >&2; exit 2; }
pass() { echo "PASS  $*"; }
fail() { echo "FAIL  $*"; FAILED=1; }

# json FILE EXPR: print EXPR evaluated over the JSON document in FILE (d).
json() { python3 -I -c 'import json,sys; d=json.load(open(sys.argv[1])); print(eval(sys.argv[2]))' "$1" "$2"; }

# show FILE: print a step's raw output after a failed assertion.
show() { echo "----- $1" >&2; cat "$1" >&2; echo "-----" >&2; }

# expect DESC ACTUAL WANT [FILE...]: pass when ACTUAL is WANT; otherwise fail
# and print the FILEs.
expect() {
	desc=$1 actual=$2 want=$3
	shift 3
	if [ "$actual" = "$want" ]; then
		pass "$desc"
		return
	fi
	fail "$desc (got $actual, want $want)"
	for f in "$@"; do show "$f"; done
}

# ── Tools ──

command -v claude >/dev/null 2>&1 || die "claude is not on PATH"
command -v git >/dev/null 2>&1 || die "git is not on PATH"
command -v python3 >/dev/null 2>&1 || die "python3 is not on PATH (used to read JSON)"

TOOLS="$WORK/tools"
mkdir -p "$TOOLS"
link() { p=$(command -v "$1" 2>/dev/null) && ln -s "$p" "$TOOLS/$1"; }
# security: on macOS the Claude CLI reads its login from the keychain with it.
for t in git claude sh bash env cat ls mkdir rm mv cp uname dirname basename grep sed head tail tr security ${E2E_EXTRA_TOOLS:-}; do
	link "$t"
done
# A claude that is a script needs its interpreter.
claude_real=$(python3 -I -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$(command -v claude)")
if head -c 2 "$claude_real" | grep -q '#!'; then
	interp=$(head -n 1 "$claude_real" | sed 's/^#! *//' | awk '{print ($1 ~ /\/env$/) ? $2 : $1}')
	case "$interp" in
	/*) ;;
	*) link "$interp" ;;
	esac
fi
[ -e "$TOOLS/gh" ] && die "gh ended up on the tool PATH"

if [ -z "${CODECANARY_BIN:-}" ]; then
	echo "Building codecanary..." >&2
	(cd "$REPO_ROOT" && go build -o "$WORK/bin/codecanary" ./cmd/review) || die "build failed"
	CODECANARY_BIN="$WORK/bin/codecanary"
fi

FAKE_HOME="$WORK/home"
mkdir -p "$FAKE_HOME"
if [ -z "${CLAUDE_CONFIG_DIR:-}" ]; then
	echo "e2e: CLAUDE_CONFIG_DIR is not set: using your real HOME for codecanary, so the Claude CLI finds its login" >&2
	RUN_HOME=$HOME
elif [ "${E2E_REAL_HOME:-}" = 1 ]; then
	echo "e2e: E2E_REAL_HOME=1: using your real HOME for codecanary" >&2
	RUN_HOME=$HOME
else
	RUN_HOME=$FAKE_HOME
fi

# The extra variables E2E_PASS_ENV names, as NAME=value arguments for env.
EXTRA_ENV=()
for name in ${E2E_PASS_ENV:-}; do
	if [ -n "${!name+set}" ]; then
		EXTRA_ENV+=("$name=${!name}")
	fi
done

# cc ARGS...: run codecanary in the minimal environment.
cc() {
	env -i PATH="$TOOLS" HOME="$RUN_HOME" USER="${USER:-e2e}" LOGNAME="${LOGNAME:-e2e}" \
		LANG="${LANG:-C.UTF-8}" TERM="${TERM:-dumb}" ${CLAUDE_CONFIG_DIR:+CLAUDE_CONFIG_DIR="$CLAUDE_CONFIG_DIR"} \
		${EXTRA_ENV[@]+"${EXTRA_ENV[@]}"} \
		CODECANARY_NO_TELEMETRY=1 "$CODECANARY_BIN" "$@"
}

g() { git -c user.name=e2e -c user.email=e2e@example.invalid "$@"; }
