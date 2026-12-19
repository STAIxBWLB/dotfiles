#!/usr/bin/env bash
# Scenario: dot noindex end to end (TEST-05, D-10, #622)
#
# dot noindex is a read-only report since #622: the .metadata_never_index
# marker it used to write no longer keeps Spotlight out on macOS 27. What the
# built binary must show, invoked the way a user invokes it, is that it finds
# the regenerable directories and linked worktrees under visible paths of the
# home it was pointed at, leaves out what Spotlight already skips by name, and
# writes nothing at all into trees it does not own.
#
# Portability: only POSIX `find` features are used, so this runs against a
# locally built binary as well as in the container.
set -euo pipefail
# The report wraps at COLUMNS; the greps below expect one line per row.
unset COLUMNS
# shellcheck source=tests/assert.sh disable=SC1091
source "$(dirname "$0")/../assert.sh"

pass() {
  PASS=$((PASS + 1))
  echo "  ✓ $1"
}
fail() {
  FAIL=$((FAIL + 1))
  ERRORS+=("FAIL: $1")
  echo "  ✗ $1"
}

ABORT() {
  fail "$1"
  report || true
  exit 1
}

# SNAPSHOT lists every path under a tree, so "wrote nothing" is a comparison
# of two listings rather than a search for one known filename.
SNAPSHOT() {
  (cd "$1" && find . | LC_ALL=C sort)
}

# FIXTURE builds one sandbox home. Root names come from walkRootNames and
# cacheRootNames in internal/noindex/noindex.go; a fixture outside them would
# pass by finding nothing.
#
#   workspace/proj/node_modules, dist, target   clean patterns       -> reported
#   workspace/proj/build, out                   keepIndexed          -> not reported
#   workspace/proj/.venv, .worktrees/...        dot-prefixed         -> not reported
#   workspace/proj/x.noindex/node_modules       *.noindex            -> not reported
#   orca/wt/feat (.git file -> worktrees/)      linked worktree      -> reported
#   node_modules_store                          visible cache root   -> reported
#   .npm/inner/node_modules                     not a root at all    -> not reported
FIXTURE() {
  local H="$1"
  mkdir -p \
    "$H/workspace/proj/node_modules/dep" \
    "$H/workspace/proj/.venv" \
    "$H/workspace/proj/dist" \
    "$H/workspace/proj/target" \
    "$H/workspace/proj/build" \
    "$H/workspace/proj/out" \
    "$H/workspace/proj/src" \
    "$H/workspace/proj/.worktrees/feat/node_modules" \
    "$H/workspace/proj/x.noindex/node_modules" \
    "$H/workspace/proj/.git/worktrees/feat" \
    "$H/orca/wt/feat/node_modules" \
    "$H/node_modules_store/v3" \
    "$H/.npm/inner/node_modules"
  # git worktree add writes commondir into the worktree's gitdir; that file is
  # what tells a linked worktree from a submodule.
  echo "../.." > "$H/workspace/proj/.git/worktrees/feat/commondir"
  echo "gitdir: $H/workspace/proj/.git/worktrees/feat" > "$H/orca/wt/feat/.git"
}

EXPECTED=5

echo "=== Scenario: noindex ==="

# Resolved, because the report prints the real path of a walked root and /tmp
# is a symlink on macOS.
# Two checked steps: a failed mktemp nested inside $(cd ...) would leave an
# empty cd argument, resolve to the caller's directory, and the trap would
# then delete it.
TMP_DIR=$(mktemp -d /tmp/dotfiles-noindex-XXXX)
[ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ] || { echo "mktemp failed" >&2; exit 1; }
trap 'rm -rf "$TMP_DIR"' EXIT
WORK_DIR=$(cd "$TMP_DIR" && pwd -P)

echo ""
echo "--- group 1: a full scan reports what Spotlight can index and writes nothing ---"

H="$WORK_DIR/home"
FIXTURE "$H"
BEFORE=$(SNAPSHOT "$H")

LOG="$WORK_DIR/scan.log"
RC=0
dot noindex --home "$H" -v > "$LOG" 2>&1 || RC=$?
cat "$LOG"
if [ "$RC" -eq 0 ]; then
  pass "dot noindex --home -v exited 0 with ~/Sites (a default walk root) absent"
else
  ABORT "dot noindex --home -v exited $RC; every assertion below would be about a scan that did not run"
fi

assert_file_contains "$LOG" "^[^0-9]*$EXPECTED directories sit where Spotlight can index them" \
  "the report counts exactly $EXPECTED directories, so it neither missed nor over-reported"
for want in \
  "node_modules $H/workspace/proj/node_modules" \
  "dist $H/workspace/proj/dist" \
  "target $H/workspace/proj/target" \
  "worktree $H/orca/wt/feat" \
  "cache $H/node_modules_store"; do
  kind=${want%% *}
  path=${want#* }
  if grep -E "$kind +$path\$" "$LOG" > /dev/null; then
    pass "reported as $kind: ${path#"$H"/}"
  else
    fail "not reported as $kind: ${path#"$H"/}"
  fi
done
for skip in build out src .venv .worktrees x.noindex .npm "orca/wt/feat/node_modules"; do
  if grep -E "/$skip(/|\$)" "$LOG" > /dev/null; then
    fail "reported a path under $skip, which Spotlight skips or which holds deliverables"
  else
    pass "nothing under $skip was reported"
  fi
done

if [ "$BEFORE" = "$(SNAPSHOT "$H")" ]; then
  pass "the tree under the home is identical before and after the scan"
else
  fail "the scan changed the tree: $(diff <(echo "$BEFORE") <(SNAPSHOT "$H") | tr '\n' ' ')"
fi
if [ -n "$(find "$H" -name .metadata_never_index)" ]; then
  fail "the scan wrote a .metadata_never_index marker"
else
  pass "no .metadata_never_index marker exists anywhere under the home"
fi

echo ""
echo "--- group 2: the recommended layouts come back clean ---"

CLEAN="$WORK_DIR/home-clean"
mkdir -p "$CLEAN/orca/.workspaces/feat/node_modules" "$CLEAN/workspace/proj/cache.noindex/node_modules" \
  "$CLEAN/repo/.git/worktrees/feat"
echo "../.." > "$CLEAN/repo/.git/worktrees/feat/commondir"
echo "gitdir: $CLEAN/repo/.git/worktrees/feat" > "$CLEAN/orca/.workspaces/feat/.git"
ln -s .workspaces "$CLEAN/orca/workspaces"
CLEAN_LOG="$WORK_DIR/clean.log"
dot noindex --home "$CLEAN" > "$CLEAN_LOG" 2>&1 || ABORT "dot noindex over the clean layout failed"
cat "$CLEAN_LOG"
assert_file_contains "$CLEAN_LOG" "nothing found" \
  "a dot-prefixed real directory behind a visible symlink, and a *.noindex directory, are not reported"

echo ""
echo "--- group 3: an explicit path argument, present and absent ---"

EXPL_LOG="$WORK_DIR/explicit.log"
dot noindex --home "$H" "$H/workspace/proj" > "$EXPL_LOG" 2>&1 || ABORT "dot noindex with a path argument failed"
cat "$EXPL_LOG"
assert_file_contains "$EXPL_LOG" "^[^0-9]*3 directories sit where Spotlight can index them" \
  "a path argument replaces the default roots: only the three matches inside the project are counted"

MISS_LOG="$WORK_DIR/missing.log"
MISS_RC=0
dot noindex --home "$H" "$H/workspace/proj" "$H/not-here" > "$MISS_LOG" 2>&1 || MISS_RC=$?
cat "$MISS_LOG"
if [ "$MISS_RC" -ne 0 ]; then
  pass "a path argument that does not exist was refused (exit $MISS_RC)"
else
  fail "a path argument that does not exist was accepted"
fi
assert_file_contains "$MISS_LOG" "$H/not-here" "the refusal names the path that does not exist"

# A missing gitdir leaves the checkout unclassified. Its children still
# appear in the redirected report and the diagnostic stays on stderr.
mkdir -p "$H/partial/target"
echo "gitdir: ../offline" > "$H/partial/.git"
dot noindex --home "$H" -v "$H/partial" > "$WORK_DIR/findings" 2> "$WORK_DIR/warnings" || ABORT "partial scan failed"
assert_file_contains "$WORK_DIR/findings" "$H/partial/target" "the scan continued below the unclassified checkout"
assert_file_contains "$WORK_DIR/warnings" "$H/offline" "stderr names the missing gitdir"
assert_file_contains "$WORK_DIR/warnings" "ls -ld" "stderr gives a next step"
if grep -E 'incomplete|offline|ls -ld' "$WORK_DIR/findings" > /dev/null; then
  fail "a scan diagnostic reached stdout"
else
  pass "redirected output contains no scan diagnostic"
fi

echo ""
echo "--- group 4: the retired LaunchAgent ---"

# noindexLabel and noindexPlistPath in internal/cli/noindex_cmd.go.
PLIST="$H/Library/LaunchAgents/com.dotfiles.noindex.plist"

SETUP_LOG="$WORK_DIR/setup.log"
SETUP_RC=0
dot noindex setup --home "$H" > "$SETUP_LOG" 2>&1 || SETUP_RC=$?
cat "$SETUP_LOG"
if [ "$SETUP_RC" -ne 0 ]; then
  pass "dot noindex setup is refused (exit $SETUP_RC)"
else
  fail "dot noindex setup exited 0 for a sweep that no longer exists"
fi
assert_file_contains "$SETUP_LOG" "retired" "the refusal says the sweep is retired"

# Older docs gave setup an --interval flag; repeating that must still reach
# the retirement reason, not an unknown-flag usage error.
INTERVAL_LOG="$WORK_DIR/setup-interval.log"
dot noindex setup --interval 6h --home "$H" > "$INTERVAL_LOG" 2>&1 || true
cat "$INTERVAL_LOG"
assert_file_contains "$INTERVAL_LOG" "retired" "setup --interval 6h gets the retirement reason too"
assert_file_not_exists "$PLIST" "the refused setup wrote no plist"

# A job an older release installed: the report names it, uninstall removes it.
mkdir -p "$(dirname "$PLIST")"
: > "$PLIST"
LEFT_LOG="$WORK_DIR/leftover.log"
dot noindex --home "$H" > "$LEFT_LOG" 2>&1 || ABORT "dot noindex with a leftover job failed"
assert_file_contains "$LEFT_LOG" "dot --home '$H' noindex uninstall" \
  "the report names the uninstall command for a leftover job, --home first"

dot noindex uninstall --home "$H" > "$WORK_DIR/uninstall.log" 2>&1 || ABORT "dot noindex uninstall failed"
cat "$WORK_DIR/uninstall.log"
assert_file_not_exists "$PLIST" "dot noindex uninstall removed the leftover plist"

report
