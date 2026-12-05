#!/usr/bin/env bash
# Tests for version.sh.
#
# The interesting logic lives in git-cliff and cliff.toml; version.sh
# only owns:
#
#   - Loop-prevention guards (skip release commits, exit when no
#     releasable commits)
#   - The bump version that ends up on stdout (single source of truth
#     for the rest of the release pipeline)
#   - Orchestration: reading $PROSE, writing changelog.mdx, the
#     next-version marker, and the PR body
#   - Prose extraction (--extract-prose) from a PR body on stdin
#   - PR body composition (prose markers, bullets markers,
#     placeholder hint when prose is empty)
#
# Tests are organised around those behaviours. A small smoke test
# pins that cliff.toml still produces every group heading we expect,
# but we deliberately don't assert section ordering, dates, or other
# template details that would break on cosmetic git-cliff changes.

set -uo pipefail

REAL_SCRIPT="$(cd "$(dirname "$0")" && pwd)/version.sh"
REAL_CLIFF_TOML="$(cd "$(dirname "$0")/../../.." && pwd)/cliff.toml"

if ! command -v git-cliff >/dev/null 2>&1; then
  echo "SKIP: git-cliff is not installed" >&2
  exit 0
fi

SCOREBOARD=$(mktemp)
trap 'rm -f "$SCOREBOARD"' EXIT
echo "0 0" > "$SCOREBOARD"

bump_score() {
  read -r pass fail < "$SCOREBOARD"
  case "$1" in pass) pass=$((pass + 1)) ;; fail) fail=$((fail + 1)) ;; esac
  echo "$pass $fail" > "$SCOREBOARD"
}

# On failure, print the whole actual value and the whole output of the
# last version.sh run in the current directory (see run_script), so a
# failure in CI can be diagnosed from the log alone.
show_last_run() {
  if [[ -f .version.out ]]; then
    echo "    last version.sh output (exit $(cat .version.status 2>/dev/null)):"
    sed 's/^/    | /' .version.out
  fi
}

assert_eq() {
  if [[ "$2" == "$3" ]]; then echo "  ✓ $1"; bump_score pass
  else
    echo "  ✗ $1"
    echo "    expected: $(printf %q "$2")"
    echo "    actual:   $(printf %q "$3")"
    show_last_run
    bump_score fail
  fi
}

assert_contains() {
  if [[ "$3" == *"$2"* ]]; then echo "  ✓ $1"; bump_score pass
  else
    echo "  ✗ $1"
    echo "    expected to contain: $2"
    echo "    actual:"
    sed 's/^/    | /' <<<"$3"
    show_last_run
    bump_score fail
  fi
}

assert_not_contains() {
  if [[ "$3" != *"$2"* ]]; then echo "  ✓ $1"; bump_score pass
  else
    echo "  ✗ $1"
    echo "    expected NOT to contain: $2"
    echo "    actual:"
    sed 's/^/    | /' <<<"$3"
    show_last_run
    bump_score fail
  fi
}

# Lay out a temp repo that mirrors the bits of the gmux tree version.sh
# touches: cliff.toml at the root, the changelog under apps/website/...
# Tag v1.0.0 on the initial commit so git-cliff's --bump always has a
# baseline.
make_repo() {
  local tmp="$1"
  mkdir -p "$tmp/.github/workflows/scripts"
  mkdir -p "$tmp/apps/website/src/content/docs"
  cp "$REAL_SCRIPT" "$tmp/.github/workflows/scripts/version.sh"
  cp "$REAL_CLIFF_TOML" "$tmp/cliff.toml"

  cat > "$tmp/apps/website/src/content/docs/changelog.mdx" <<'EOF'
---
title: Changelog
---

## v1.0.0

Initial release.

### Features
- everything ([#1](https://github.com/gmuxapp/gmux/pull/1))

---
EOF

  (
    cd "$tmp"
    git init --quiet --initial-branch=main
    git config user.email "test@example.com"
    git config user.name "Test"
    git add -A
    git -c commit.gpgsign=false commit --quiet -m "init"
    git tag v1.0.0
  )
}

# Unset CI so version.sh's "fail loudly in CI when GITHUB_TOKEN missing"
# branch doesn't trip the test runner.
# The output and exit status are also kept in .version.out and
# .version.status for show_last_run; the run's status is returned.
run_script() {
  local tmp="$1" arg="${2:-}"
  (
    cd "$tmp"
    CI= bash .github/workflows/scripts/version.sh ${arg:+"$arg"} > .version.out 2>&1
    status=$?
    echo "$status" > .version.status
    cat .version.out
    exit "$status"
  )
}

# Extract just the version tag from a run, ignoring noise like
# git-cliff's "a new version is available" notice on stderr.
run_version() {
  run_script "$@" | grep -m1 -E '^v[0-9]' || true
}

# Run with a custom $PROSE. Useful for asserting that prose flows into
# the right artifacts.
run_with_prose() {
  local tmp="$1" prose="$2"
  (
    cd "$tmp"
    CI= PROSE="$prose" bash .github/workflows/scripts/version.sh > .version.out 2>&1
    status=$?
    echo "$status" > .version.status
    cat .version.out
    exit "$status"
  )
}

# commit SUBJECT [extra git-commit args, e.g. -m BODY]
commit() {
  git -c commit.gpgsign=false commit --allow-empty --quiet -m "$1" "${@:2}"
}

# head_sha [rev-parse flags]: HEAD's SHA, for citing in a later commit.
# A failed lookup must not quietly write a malformed message (which
# would look like a pipeline bug), so it fails the test loudly; callers
# use `x=$(head_sha) || exit 1`.
head_sha() {
  local sha
  if sha=$(git rev-parse "$@" HEAD) && [[ -n "$sha" ]]; then
    echo "$sha"
  else
    echo "  ✗ git rev-parse $* HEAD failed in $PWD" >&2
    bump_score fail
    return 1
  fi
}

# ── Test: docs / chore alone do not trigger a release ──

echo "No releasable commits:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "docs: update readme"
  commit "chore: bump deps"

  output=$(run_script "$tmp")
  changelog=$(cat apps/website/src/content/docs/changelog.mdx)

  assert_contains "exits with 'no releasable commits'" "No releasable commits" "$output"
  assert_not_contains "changelog.mdx untouched"        "## v1.0.1"             "$changelog"
  if [[ -e .github/release-target ]]; then
    echo "  ✗ release-target should not be created on a no-op run"; bump_score fail
  else
    echo "  ✓ release-target absent on a no-op run"; bump_score pass
  fi
)

# ── Test: HEAD = "release: vX.Y.Z" triggers loop-prevention skip ──

echo ""
echo "Release commit detection:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "release: v1.0.1"

  output=$(run_script "$tmp")
  assert_contains "release: vX.Y.Z is recognised" "Release commit, skipping" "$output"
)
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "fix: use fixed release/next branch (#13)"

  version=$(run_version "$tmp" --dry-run)
  assert_eq "subject containing 'release/next' still bumps" "v1.0.1" "$version"
)

# ── Test: bump level matches the highest commit type ──

echo ""
echo "Bump level:"
for case in \
  "fix: small bug (#1)|v1.0.1" \
  "feat: add thing (#2)|v1.1.0" \
  "feat!: redesign (#3)|v2.0.0" \
  "perf: faster boot (#4)|v1.0.1" \
  "security: redact secrets (#5)|v1.0.1"
do
  msg=${case%%|*}; expected=${case##*|}
  (
    tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
    make_repo "$tmp"; cd "$tmp"
    commit "$msg"
    actual=$(run_version "$tmp" --dry-run)
    assert_eq "${msg%%:*} → $expected" "$expected" "$actual"
  )
done
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "fix: small (#1)"
  commit "feat: bigger (#2)"
  commit "fix: another (#3)"
  actual=$(run_version "$tmp" --dry-run)
  assert_eq "feat among fixes wins minor bump" "v1.1.0" "$actual"
)

# ── Test: `(release)`-scoped commits are hidden from the changelog ──

echo ""
echo "(release)-scoped commits skipped from changelog:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: real user feature (#1)"
  commit "feat(release): internal plumbing (#2)"
  commit "fix(release): more plumbing (#3)"

  run_script "$tmp" >/dev/null
  changelog=$(cat apps/website/src/content/docs/changelog.mdx)

  assert_contains     "user-visible feat present" "real user feature" "$changelog"
  assert_not_contains "feat(release) hidden"      "internal plumbing" "$changelog"
  assert_not_contains "fix(release) hidden"       "more plumbing"     "$changelog"
)

echo ""
echo "(release)-only history is a no-op release:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat(release): plumbing only (#1)"
  commit "fix(release): more plumbing (#2)"

  output=$(run_script "$tmp")
  assert_contains "exits with 'no releasable commits'" "No releasable commits" "$output"
)

echo ""
echo "breaking (release) commit still surfaces:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat(release)!: rename WEBHOOK_URL env var (#1)"

  version=$(run_version "$tmp" --dry-run)
  assert_eq "breaking release commit bumps major" "v2.0.0" "$version"

  run_script "$tmp" >/dev/null
  changelog=$(cat apps/website/src/content/docs/changelog.mdx)
  assert_contains "breaking release commit in Breaking section" "### Breaking"      "$changelog"
  assert_contains "breaking release commit body present"        "rename WEBHOOK_URL" "$changelog"
)

# ── Test: reverted commits are hidden along with their revert ──
#
# cliff.toml skips revert commits, but the commit a revert undoes must
# not be announced (or bump the version) either. Regression: v2.2.0's
# release PR listed #544 although #545 had reverted it.
#
# The repo squash-merges: subject = PR title + " (#M)", body = PR body.
# PR titles carry no "(#N)" of their own, so the shapes main really
# sees are:
#
#   revert: <title> (#N) (#M)          hand-titled revert, like #545
#   Revert "<title>" (#M)              GitHub's Revert button; body
#                                      "Reverts gmuxapp/gmux#N"
#   Reapply "<rest of revert subject>" (#M)
#                                      git reverting a `Revert "…"`;
#                                      keeps that subject verbatim
#   This reverts commit <sha>.         git's trailer, if it survives
#
# Contract: a body that names targets ("Reverts …#N" lines, git's
# trailer) is authoritative. Otherwise the (#K) ending the subject,
# after dropping the commit's own (#M), is the target. Nothing else
# counts; when in doubt nothing is hidden.

# changelog_after REPO: run version.sh and print the changelog.
changelog_after() {
  run_script "$1" >/dev/null
  cat "$1/apps/website/src/content/docs/changelog.mdx"
}

echo ""
echo "Reverted commits:"
(
  # #545's real shape: target in the title, body is free prose.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "fix: keep me (#3)"
  commit "feat(daemon): surface peer-link health (#4)"
  commit "revert: peer-link health + diagnostics (#4) (#5)" -m "Too complex for a patch release."

  assert_eq "reverted feat does not bump minor" "v1.0.1" "$(run_version "$tmp" --dry-run)"
  changelog=$(changelog_after "$tmp")
  assert_contains     "unrelated fix still listed"          "keep me"          "$changelog"
  assert_not_contains "revert: <title> (#N) target hidden"  "peer-link health" "$changelog"
)
(
  # GitHub's Revert button: the title has no #N, the body names it.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: kept feature (#1)"
  commit "feat: button feature (#2)"
  commit 'Revert "feat: button feature" (#3)' -m "Reverts gmuxapp/gmux#2"

  changelog=$(changelog_after "$tmp")
  assert_contains     "unreverted feat still listed" "kept feature"   "$changelog"
  assert_not_contains "Revert button target hidden"  "button feature" "$changelog"
)
(
  # PR bodies edited in the browser can carry CRLF line endings.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: button feature (#2)"
  commit 'Revert "feat: button feature" (#3)' --cleanup=verbatim -m $'Reverts gmuxapp/gmux#2\r\n\r\nBroke the build.\r'

  assert_not_contains "CRLF Reverts line still counts" "button feature" "$(changelog_after "$tmp")"
)
(
  # A Reverts line that is prose, or names another repo, names nothing;
  # the subject's (#K) is used instead.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: other repo number (#5)"
  commit "feat: target feature (#6)"
  commit "revert: target feature (#6) (#7)" -m $'Reverts vercel/next.js#5\nReverts the squash of #6; #5 stays.'

  changelog=$(changelog_after "$tmp")
  assert_not_contains "prose Reverts line: subject target hidden" "target feature"     "$changelog"
  assert_contains     "foreign-repo/prose #5 not hidden"          "other repo number"  "$changelog"
)
(
  # Without the body line the button's title names nothing: keep it.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: button feature (#2)"
  commit 'Revert "feat: button feature" (#3)' -m "Didn't work out."

  assert_contains "nameless revert hides nothing" "button feature" "$(changelog_after "$tmp")"
)
(
  # Every #N on a Reverts line counts.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "fix: keep me (#3)"
  commit "feat: first half (#4)"
  commit "feat: second half (#5)"
  commit "revert: drop both halves (#6)" -m "Reverts #4 and #5"

  changelog=$(changelog_after "$tmp")
  assert_not_contains "'Reverts #4 and #5' hides #4" "first half"  "$changelog"
  assert_not_contains "'Reverts #4 and #5' hides #5" "second half" "$changelog"
)
(
  # git's trailer, full or short SHA; a fully reverted history is no release.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: only change"
  sha=$(head_sha) || exit 1
  commit "revert: only change" -m "This reverts commit $sha."
  assert_contains "fully reverted history is a no-op release" "No releasable commits" "$(run_script "$tmp")"

  commit "fix: second change"
  sha=$(head_sha --short) || exit 1
  commit "revert: second change" -m "This reverts commit $sha."
  assert_contains "short-SHA trailer: still a no-op release" "No releasable commits" "$(run_script "$tmp")"
)
(
  # Revert button on a button revert re-lands the original.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: relanded feature (#8)"
  commit 'Revert "feat: relanded feature" (#9)' -m "Reverts gmuxapp/gmux#8"
  commit 'Revert "Revert "feat: relanded feature"" (#10)' -m "Reverts gmuxapp/gmux#9"

  assert_eq "button re-land bumps minor" "v1.1.0" "$(run_version "$tmp" --dry-run)"
  assert_contains "button re-land listed" "relanded feature" "$(changelog_after "$tmp")"
)
(
  # Revert button on #545's shape re-lands #4 (reviewer's blocker 1).
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat(daemon): surface peer-link health (#4)"
  commit "revert: peer-link health + diagnostics (#4) (#5)" -m "Too complex for a patch release."
  commit 'Revert "revert: peer-link health + diagnostics (#4)" (#11)' -m "Reverts gmuxapp/gmux#5"

  assert_contains "button re-land of a #545-style revert listed" "peer-link health" "$(changelog_after "$tmp")"
)
(
  # git >= 2.43 names a revert of a revert `Reapply "…"` (local history,
  # trailers intact).
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: reapplied feature"
  orig=$(head_sha) || exit 1
  commit 'Revert "feat: reapplied feature"' -m "This reverts commit $orig."
  rev=$(head_sha) || exit 1
  commit 'Reapply "feat: reapplied feature"' -m "This reverts commit $rev."

  assert_contains "Reapply (git trailer) re-lands" "reapplied feature" "$(changelog_after "$tmp")"
)
for reapply_body in "Reverts gmuxapp/gmux#13" "Fixed now, bringing it back."; do
  (
    # git keeps the revert's subject verbatim, so a squashed Reapply of
    # `Revert "feat: x (#12)" (#13)` ends in "(#13) (#14)" (blocker 2).
    tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
    make_repo "$tmp"; cd "$tmp"
    commit "feat: reapplied feature (#12)"
    commit 'Revert "feat: reapplied feature (#12)" (#13)' -m "Reverts gmuxapp/gmux#12"
    commit 'Reapply "feat: reapplied feature (#12)" (#13) (#14)' -m "$reapply_body"

    assert_eq "squashed Reapply ($reapply_body): bumps minor" "v1.1.0" "$(run_version "$tmp" --dry-run)"
    assert_contains "squashed Reapply ($reapply_body): re-lands" "reapplied feature" "$(changelog_after "$tmp")"
  )
done
(
  # Reverting the Reapply hides the original again.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "fix: keep me (#11)"
  commit "feat: reapplied feature (#12)"
  commit 'Revert "feat: reapplied feature (#12)" (#13)' -m "Reverts gmuxapp/gmux#12"
  commit 'Reapply "feat: reapplied feature (#12)" (#13) (#14)' -m "Reverts gmuxapp/gmux#13"
  commit 'Revert "Reapply "feat: reapplied feature (#12)" (#13)" (#15)' -m "Reverts gmuxapp/gmux#14"

  assert_eq "revert of a Reapply: patch only" "v1.0.1" "$(run_version "$tmp" --dry-run)"
  assert_not_contains "revert of a Reapply hides the original" "reapplied feature" "$(changelog_after "$tmp")"
)
(
  # An (#N) in the middle of a title is never a target.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "fix: the original fix (#40)"
  commit "feat: port the (#40) fix to windows (#41)"
  commit "revert: port the (#40) fix to windows (#41) (#42)"

  changelog=$(changelog_after "$tmp")
  assert_not_contains "revert of #41 hides #41"           "fix to windows"    "$changelog"
  assert_contains     "mid-title (#40) in #41 not hidden" "the original fix"  "$changelog"
)
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "fix: the original fix (#40)"
  commit "feat: port the (#40) fix to windows (#41)"
  commit "revert: the original fix (#40) (#43)"

  changelog=$(changelog_after "$tmp")
  assert_not_contains "revert of #40 hides #40"                   "the original fix" "$changelog"
  assert_contains     "#41, which mentions (#40), stays listed"   "fix to windows"   "$changelog"
)
(
  # A body that names a target overrides the title's (#K).
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: first attempt (#30)"
  commit "feat: second attempt (#31)"
  commit "revert: second attempt, keep the first (#30) (#32)" -m "Reverts gmuxapp/gmux#31"

  changelog=$(changelog_after "$tmp")
  assert_not_contains "body target hidden"          "second attempt (" "$changelog"
  assert_contains     "title (#K) ignored when body names one" "first attempt"   "$changelog"
)
(
  # Only the (#K) ending the title counts: "superseded by #7" is prose.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: thing (#4)"
  commit "feat: better thing (#7)"
  commit "revert: thing (#4), superseded by #7 (#8)" -m "Reverts gmuxapp/gmux#4"

  changelog=$(changelog_after "$tmp")
  assert_not_contains "'superseded by #7' revert hides #4" "- thing (" "$changelog"
  assert_contains     "'superseded by #7' keeps #7"        "better thing" "$changelog"
)
(
  # Same title, no body line: the title doesn't end in a target, so
  # nothing is hidden (a stray bullet beats a silent loss).
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: thing (#4)"
  commit "feat: better thing (#7)"
  commit "revert: thing (#4), superseded by #7 (#8)"

  changelog=$(changelog_after "$tmp")
  assert_contains "ambiguous title keeps #7" "better thing" "$changelog"
  assert_contains "ambiguous title keeps #4" "- thing (" "$changelog"
)
(
  # A revert's prose may cite other commits; only its target is hidden.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: cited feature (#15)"
  cited=$(head_sha --short=8) || exit 1
  commit "feat: target feature (#16)"
  target=$(head_sha --short=8) || exit 1
  commit "revert: target feature (#16) (#17)" -m "Reverts the squash of #16 (\`$target\`). Its follow-up \`$cited\` (merged as $cited) and #15 stay."

  changelog=$(changelog_after "$tmp")
  assert_not_contains "revert target hidden"                       "target feature" "$changelog"
  assert_contains     "SHA and #N cited in a revert's prose stay listed" "cited feature" "$changelog"
)
(
  # Only revert commits hide anything.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: cited feature (#18)"
  sha=$(head_sha) || exit 1
  commit "fix: follow-up to #18 (#19)" -m "This reverts commit $sha."

  assert_contains "a fix citing a commit leaves it listed" "cited feature" "$(changelog_after "$tmp")"
)
(
  # git writes its trailer at the start of a line; prose quoting the
  # phrase mid-line names nothing.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: quoted feature (#22)"
  sha=$(head_sha) || exit 1
  commit "revert: drop the experiment (#23)" -m "Plain git would have said This reverts commit $sha. here."

  assert_contains "mid-line 'This reverts commit' names nothing" "quoted feature" "$(changelog_after "$tmp")"
)
for broken in lookup body; do
  (
    # A git failure while resolving reverts must fail the run, not read
    # as "nothing was reverted" and list the reverted commit. The fake
    # git fails the target lookup (cat-file, or rev-parse --verify in
    # older versions of the script) or the read of a revert's body.
    tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
    make_repo "$tmp"; cd "$tmp"
    commit "fix: keep me (#24)"
    commit "feat: reverted feature (#25)"
    sha=$(head_sha) || exit 1
    commit "revert: reverted feature (#26)" -m "This reverts commit $sha."

    mkdir -p "$tmp/fakebin"
    {
      echo '#!/usr/bin/env bash'
      echo "real_git='$(command -v git)'"
      echo "broken='$broken'"
      echo 'case "$broken:$*" in'
      echo '  lookup:cat-file*|lookup:"rev-parse --verify"*|body:"log -1 --format=%b"*)'
      echo '    echo "fatal: injected failure" >&2; exit 128 ;;'
      echo 'esac'
      echo 'exec "$real_git" "$@"'
    } > "$tmp/fakebin/git"
    chmod +x "$tmp/fakebin/git"

    PATH="$tmp/fakebin:$PATH" run_script "$tmp" >/dev/null; status=$?
    changelog=$(cat apps/website/src/content/docs/changelog.mdx)
    if [[ $status -ne 0 ]]; then
      echo "  ✓ failing git ($broken) fails the run (exit $status)"; bump_score pass
    else
      echo "  ✗ failing git ($broken) fails the run (exit 0)"; show_last_run; bump_score fail
    fi
    assert_not_contains "failing git ($broken): changelog untouched" "reverted feature" "$changelog"
  )
done
(
  # Reverting an already released commit says nothing in the changelog
  # (documented limitation): the target is outside the range.
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: released feature (#20)"
  git tag v1.1.0
  sha=$(head_sha) || exit 1
  commit "revert: released feature (#20) (#21)" -m "This reverts commit $sha."

  output=$(run_script "$tmp")
  assert_contains     "revert of a released commit is no release" "No releasable commits"    "$output"
  assert_not_contains "released target is not reported as skipped" "Skipping reverted commit" "$output"
)

# ── Test: cliff.toml smoke test ──

echo ""
echo "cliff.toml renders all expected group headings:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "fix: f (#1)"
  commit "feat: F (#2)"
  commit "perf: P (#3)"
  commit "security: S (#4)"
  commit "feat!: B (#5)"

  run_script "$tmp" >/dev/null
  changelog=$(cat apps/website/src/content/docs/changelog.mdx)

  assert_contains "Breaking heading" "### Breaking" "$changelog"
  assert_contains "Security heading" "### Security" "$changelog"
  assert_contains "Features heading" "### Features" "$changelog"
  assert_contains "Fixes heading"    "### Fixes"    "$changelog"
)

# ── Test: $PROSE flows into changelog.mdx and PR body ──

echo ""
echo "Prose integration:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: dark mode (#50)"

  run_with_prose "$tmp" "Major theme overhaul." >/dev/null
  changelog=$(cat apps/website/src/content/docs/changelog.mdx)
  pr_body=$(cat pr-body.md)

  assert_contains "prose reaches changelog"     "Major theme overhaul" "$changelog"
  assert_contains "prose reaches PR body"       "Major theme overhaul" "$pr_body"
  assert_contains "PR body has prose-start marker" "<!-- prose-start -->" "$pr_body"
  assert_contains "PR body has prose-end marker"   "<!-- prose-end -->"   "$pr_body"
  assert_contains "PR body has bullets markers"    "<!-- bullets-start"   "$pr_body"
  assert_contains "PR body shows next version"     "Release **v1.1.0**"   "$pr_body"
)

# ── Test: empty prose puts the hint comment in the PR body, not the changelog ──
#
# A first-time editor needs a visible cue ("type prose here"); the
# changelog page should not show that cue.

echo ""
echo "Empty prose:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "fix: minor (#10)"

  run_script "$tmp" >/dev/null
  changelog=$(cat apps/website/src/content/docs/changelog.mdx)
  pr_body=$(cat pr-body.md)

  assert_contains     "PR body shows the hint" "add release prose here" "$pr_body"
  assert_not_contains "changelog has no hint"  "add release prose here" "$changelog"
)

# ── Test: --extract-prose round-trips PROSE through a PR body ──
#
# The workflow reads the open PR body, extracts prose, and feeds it
# back as PROSE. This pins that round-trip is lossless for plain
# markdown and that the empty-prose hint is treated as empty (not as
# literal prose).

echo ""
echo "--extract-prose:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: thing (#42)"

  # Round-trip 1: real prose survives.
  run_with_prose "$tmp" "Real prose paragraph. Multi-sentence. With detail." >/dev/null
  pr_body=$(cat pr-body.md)
  extracted=$(printf '%s' "$pr_body" | bash .github/workflows/scripts/version.sh --extract-prose)
  assert_eq "extracted prose round-trips" "Real prose paragraph. Multi-sentence. With detail." "$extracted"

  # Round-trip 2: empty prose extracts as empty (hint comment is stripped).
  rm -f pr-body.md
  run_script "$tmp" >/dev/null
  pr_body=$(cat pr-body.md)
  extracted=$(printf '%s' "$pr_body" | bash .github/workflows/scripts/version.sh --extract-prose)
  assert_eq "empty-prose hint extracts as empty" "" "$extracted"
)

# ── Test: --extract-prose handles multi-line and inline HTML comments ──
#
# Editors may leave HTML comments inside prose. The Discord/Changelog
# pipeline shouldn't see them.

echo ""
echo "--extract-prose strips HTML comments:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"
  cp "$REAL_SCRIPT" "$tmp/version.sh"

  body=$(cat <<'EOF'
Release **v1.0.0**.

<!-- prose-start -->
First paragraph.

<!-- inline comment -->

Second paragraph.

<!--
multi-line
note
-->

Third paragraph.
<!-- prose-end -->

bullets...
EOF
)
  extracted=$(printf '%s' "$body" | bash "$tmp/version.sh" --extract-prose)
  assert_contains     "first paragraph kept"      "First paragraph"  "$extracted"
  assert_contains     "second paragraph kept"     "Second paragraph" "$extracted"
  assert_contains     "third paragraph kept"      "Third paragraph"  "$extracted"
  assert_not_contains "inline comment stripped"   "inline comment"   "$extracted"
  assert_not_contains "multi-line comment stripped" "multi-line"     "$extracted"
)

# ── Test: a literal `---` inside prose survives ──
#
# Regression: an earlier format used `---` as the highlights-end
# marker, which collided with horizontal rules in user prose. The
# explicit `<!-- prose-end -->` sentinel sidesteps that.

echo ""
echo "Horizontal rule in prose survives:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: thing (#55)"

  prose=$(printf 'Theme A.\n\n---\n\nTheme B.')
  run_with_prose "$tmp" "$prose" >/dev/null
  pr_body=$(cat pr-body.md)

  # Re-extract through the round-trip and confirm both halves survive.
  extracted=$(printf '%s' "$pr_body" | bash .github/workflows/scripts/version.sh --extract-prose)
  assert_contains "content before horizontal rule survives round-trip" "Theme A" "$extracted"
  assert_contains "content after horizontal rule survives round-trip"  "Theme B" "$extracted"
)

# ── Test: .github/release-target gets the next version ──
#
# This file gives the release commit a non-empty diff (peter-evans
# needs file changes to commit). It must contain exactly the next
# version tag; no extra whitespace, no prefix.

echo ""
echo "release-target marker:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: thing (#60)"

  run_script "$tmp" >/dev/null
  target=$(cat .github/release-target)
  assert_eq "release-target contains next version" "v1.1.0" "$target"
)

# ── Test: new changelog section inserted ABOVE prior versions ──

echo ""
echo "Changelog insertion order:"
(
  tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
  make_repo "$tmp"; cd "$tmp"
  commit "feat: new (#80)"

  run_script "$tmp" >/dev/null
  new_line=$(grep -n '^## v1.1.0' apps/website/src/content/docs/changelog.mdx | head -1 | cut -d: -f1)
  old_line=$(grep -n '^## v1.0.0' apps/website/src/content/docs/changelog.mdx | head -1 | cut -d: -f1)

  if [[ -n "$new_line" && -n "$old_line" && "$new_line" -lt "$old_line" ]]; then
    echo "  ✓ new section above prior section (lines $new_line < $old_line)"
    bump_score pass
  else
    echo "  ✗ new section not above prior section (new=$new_line, old=$old_line)"
    bump_score fail
  fi
)

# ── Summary ──

read -r pass fail < "$SCOREBOARD"
echo ""
echo "$pass passed, $fail failed"
[[ $fail -eq 0 ]]
