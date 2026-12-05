#!/usr/bin/env bash
# Compute the next release version and render release-PR materials.
#
# The release PR body is the single source of truth for release prose.
# Humans edit the prose between the `<!-- prose-start -->` /
# `<!-- prose-end -->` markers in the PR body. The release workflow
# extracts that prose and passes it to this script via $PROSE; this
# script then bakes the prose + auto-generated bullets into
# `changelog.mdx` and emits a fresh PR body for the workflow to apply
# back to the PR.
#
# Commit type → section → version bump:
#
#   feat:                   Features   minor
#   perf:                   Features   patch
#   fix:                    Fixes      patch
#   security:               Security   patch
#   docs:                   Docs       no bump on its own
#   feat!: / fix!: /
#     security!: /
#     BREAKING CHANGE:      Breaking   major
#
# Refactor, chore, ci, test, style, build, and revert are skipped
# entirely. See cliff.toml for the full parser rules. A commit that an
# unreleased revert undoes is skipped too, so it neither shows up in
# the bullets nor counts toward the bump (see "Hide reverted commits").
#
# Inputs (env):
#   PROSE         optional release prose (markdown). When empty, the
#                 PR body's prose section gets a hint comment and the
#                 changelog entry has no prose paragraph.
#   PR_BODY_OUT   path to write the composed PR body to. Defaults to
#                 `pr-body.md` at the repo root. Not committed; the
#                 caller passes it to `gh pr edit --body-file` or
#                 peter-evans `add-paths` it out of the commit.
#   GITHUB_TOKEN  used to enrich commits with PR links via the GitHub
#                 GraphQL API. Required in CI.
#
# Outputs:
#   stdout                 the next version tag (e.g. v1.2.0), or
#                          nothing if there are no releasable commits.
#                          On --dry-run, the version is followed by a
#                          preview of every artifact.
#   $CHANGELOG             new section inserted above the latest
#                          existing `## v…` heading.
#   .github/release-target one line: the next version tag. Gives the
#                          release commit a real diff to anchor on.
#   $PR_BODY_OUT           full PR body ready to paste into
#                          `release/next`.
#
# Usage:
#   .github/workflows/scripts/version.sh             # apply changes
#   .github/workflows/scripts/version.sh --dry-run   # preview only

set -euo pipefail
trap 'echo "error: ${BASH_SOURCE}:${LINENO}: ${BASH_COMMAND}" >&2' ERR

ROOT="$(cd "$(dirname "$0")/../../.." && pwd)"
CHANGELOG="$ROOT/apps/website/src/content/docs/changelog.mdx"
RELEASE_TARGET="$ROOT/.github/release-target"
PR_BODY_OUT="${PR_BODY_OUT:-$ROOT/pr-body.md}"
PROSE="${PROSE:-}"

DRY_RUN=false
EXTRACT_PROSE=false
case "${1:-}" in
  --dry-run) DRY_RUN=true ;;
  --extract-prose) EXTRACT_PROSE=true ;;
  "") ;;
  *) echo "unknown flag: $1" >&2; exit 2 ;;
esac

# ── --extract-prose: parse a PR body from stdin, print the prose ──
#
# Reads a PR body on stdin, prints the content between the
# `<!-- prose-start -->` and `<!-- prose-end -->` markers, with HTML
# comments stripped and surrounding blank lines trimmed. Used by the
# release workflow to feed $PROSE back into a regen run.
#
# A naive `sed '/<!--/,/-->/d'` swallows everything after an inline
# `<!-- ... -->` because sed can't match start and end on the same
# line. The awk helper below tracks comment state correctly.

strip_html_comments() {
  awk '
    {
      line = $0
      out = ""
      while (length(line) > 0) {
        if (in_comment) {
          end = index(line, "-->")
          if (end == 0) { line = ""; break }
          line = substr(line, end + 3)
          in_comment = 0
        } else {
          start = index(line, "<!--")
          if (start == 0) { out = out line; line = ""; break }
          out = out substr(line, 1, start - 1)
          line = substr(line, start + 4)
          in_comment = 1
        }
      }
      if (!in_comment || length(out) > 0) print out
    }
  '
}

trim_blanks() {
  awk '
    { lines[NR] = $0 }
    END {
      first = 1
      while (first <= NR && lines[first] ~ /^[[:space:]]*$/) first++
      last = NR
      while (last >= first && lines[last] ~ /^[[:space:]]*$/) last--
      for (i = first; i <= last; i++) print lines[i]
    }
  '
}

if $EXTRACT_PROSE; then
  awk '
    /<!-- prose-start -->/ { flag = 1; next }
    /<!-- prose-end -->/   { flag = 0 }
    flag
  ' | strip_html_comments | trim_blanks
  exit 0
fi

# ── Skip release-flow commits ──
#
# Prevents the workflow from re-triggering after merging a release PR
# or after a `chore(release):` follow-up. Release commits are produced
# by peter-evans/create-pull-request with the exact `release: vX.Y.Z`
# subject line (and a `(#N)` suffix once squash-merged).

head_msg=$(git log -1 --format='%s')
if [[ "$head_msg" =~ ^release:\ v[0-9] ]]; then
  echo "Release commit, skipping." >&2
  exit 0
fi

# ── Require git-cliff ──

if ! command -v git-cliff >/dev/null 2>&1; then
  echo "error: git-cliff is not installed. Install it with: cargo install git-cliff" >&2
  exit 1
fi

# ── Check for releasable commits ──
#
# git-cliff's --bump defaults to a patch bump whenever any tracked
# commit exists (including docs-only releases). We only release when
# there's at least one commit in a Features, Fixes, Breaking, or
# Security group.

# Latest release tag reachable from HEAD, the same boundary git-cliff's
# --unreleased uses.
last_tag=$(git describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null) || last_tag=""
if [[ -n "$last_tag" ]]; then
  unreleased_range="${last_tag}..HEAD"
else
  unreleased_range="HEAD"
fi
last_tag="${last_tag:-v0.0.0}"

# ── Hide reverted commits ──
#
# cliff.toml skips revert commits, but the commit a revert undoes
# would still be listed and would still count toward the bump.
# git-cliff cannot pair a revert with its target, so we find the
# targets here and pass them to git-cliff as --skip-commit.
#
# The repo squash-merges: the subject is the PR title plus " (#M)",
# the body is the PR body. A revert is a commit whose subject starts
# with `revert:` (any scope, optional `!`), `Revert "` (GitHub's Revert
# button, git revert) or `Reapply "` (git reverting a `Revert "…"`).
# Its targets, where #N means the unreleased commit whose subject ends
# in "(#N)":
#
#   1. If the body names any: every #N on lines that hold only
#      `Reverts` and refs (`Reverts gmuxapp/gmux#2`, the Revert
#      button's line; `Reverts #4 and #5`), and the SHA on lines
#      starting `This reverts commit <sha>` (git's trailer). The body
#      is then authoritative and the subject is ignored.
#   2. Otherwise the (#K) that ends the subject once the commit's own
#      trailing (#M) is dropped: `revert: x (#544) (#545)` → #544,
#      `Reapply "feat: x (#12)" (#13) (#14)` → #13. An #N anywhere
#      else in the subject is never a target.
#
# Anything else is prose. When in doubt nothing is hidden: a stray
# bullet is visible in the release PR, a hidden one is silently lost.
#
# Commits are walked newest first, and a revert that has already been
# hidden is skipped, so reverting a revert (or a Reapply) re-lands the
# original. Targets outside the unreleased range are ignored:
# reverting an already released commit hides the revert and says
# nothing in the changelog.
#
# Uses no bash 4 features so the script still runs under macOS's bash.

revert_subject_re='^(revert(\([^)]*\))?!?:|Revert "|Reapply ")'

# "sha<TAB>subject" for every unreleased commit, newest first.
unreleased=$(git log --format='%H%x09%s' "$unreleased_range")

# Failures below are passed up explicitly (`|| return 1`): these
# functions run inside `$(…) || exit 1`, where bash ignores `set -e`,
# and a git error must fail the run rather than read as "nothing was
# reverted".

# pr_commits N: unreleased commits whose subject ends in "(#N)".
pr_commits() {
  awk -F'\t' -v suffix="(#$1)" '
    length($2) >= length(suffix) && substr($2, length($2) - length(suffix) + 1) == suffix { print $1 }
  ' <<<"$unreleased"
}

# resolve_commits TOKEN...: full SHA of each token that names an
# unreleased commit. A token that names nothing (or not a commit) is
# skipped quietly: cat-file says "missing" and still exits 0. A git
# failure returns 1.
resolve_commits() {
  local resolved
  [[ $# -gt 0 ]] || return 0
  resolved=$(printf '%s^{commit}\n' "$@" | git cat-file --batch-check='%(objectname) %(objecttype)') || return 1
  awk -F'\t' '
    NR == FNR { if ($2 == "commit") ok[$1] = 1; next }
    ($1 in ok) { print $1 }
  ' FS=' ' <(printf '%s\n' "$resolved") FS='\t' <(printf '%s\n' "$unreleased")
}

# revert_targets SUBJECT BODY: unreleased commits this revert undoes.
revert_targets() {
  local subject="$1" body="$2" prs shas n
  body=$(tr -d '\r' <<<"$body") || return 1
  # A Reverts line must hold nothing but refs: "Reverts gmuxapp/gmux#2",
  # "Reverts #4 and #5". Prose such as "Reverts the squash of #544"
  # (or a ref to another repo) names nothing.
  prs=$(awk '
    /^Reverts[ \t]/ {
      refs = substr($0, 8)
      gsub(/gmuxapp\/gmux#/, "#", refs)
      rest = refs
      gsub(/#[0-9]+|,|&|\.|and|[ \t]/, "", rest)
      if (rest != "") next
      gsub(/[^0-9]+/, " ", refs)
      n = split(refs, nums, " ")
      for (i = 1; i <= n; i++) print nums[i]
    }
  ' <<<"$body") || return 1
  # git writes its trailer at the start of a line; the phrase quoted
  # mid-line in prose is not a target.
  shas=$(awk '
    /^This reverts commit [0-9a-f]/ {
      sha = $4
      sub(/[^0-9a-f].*$/, "", sha)
      if (length(sha) >= 7 && length(sha) <= 40) print sha
    }
  ' <<<"$body") || return 1
  if [[ -z "$prs" && -z "$shas" ]]; then
    # The (#K) ending the subject once its own trailing (#M) is dropped.
    prs=$(awk '{
      sub(/[ \t]*\(#[0-9]+\)$/, "")
      if (match($0, /\(#[0-9]+\)$/)) print substr($0, RSTART + 2, RLENGTH - 3)
    }' <<<"$subject") || return 1
  fi
  for n in $prs; do
    pr_commits "$n" || return 1
  done
  # shellcheck disable=SC2086 # one token per word
  resolve_commits $shas || return 1
}

# reverted_commits: unreleased commits to skip, one SHA per line.
reverted_commits() {
  local hidden="" sha subject body targets target
  while IFS=$'\t' read -r sha subject; do
    [[ -n "$sha" ]] || continue
    if grep -qx "$sha" <<<"$hidden"; then continue; fi
    [[ "$subject" =~ $revert_subject_re ]] || continue
    body=$(git log -1 --format=%b "$sha") || return 1
    targets=$(revert_targets "$subject" "$body") || return 1
    for target in $targets; do
      if [[ "$target" != "$sha" ]]; then hidden+="$target"$'\n'; fi
    done
  done <<<"$unreleased"
  printf '%s' "$hidden" | awk 'NF && !seen[$0]++'
}

skips=$(reverted_commits) || { echo "error: could not resolve reverted commits" >&2; exit 1; }
skip_args=()
while IFS= read -r sha; do
  if [[ -n "$sha" ]]; then
    line=$(git log -1 --format='%h %s' "$sha")
    echo "Skipping reverted commit: $line" >&2
    skip_args+=(--skip-commit "$sha")
  fi
done <<<"$skips"

context=$(git-cliff --unreleased --bump --context ${skip_args[@]+"${skip_args[@]}"})
releasable_count=$(echo "$context" | jq '
  if length == 0 then 0
  else [.[0].commits[] | select(.group | test("Features|Fixes|Breaking|Security"))] | length
  end
')

if [[ "${releasable_count:-0}" -eq 0 ]]; then
  echo "No releasable commits since ${last_tag}." >&2
  exit 0
fi

new_version=$(echo "$context" | jq -r '.[0].version')

# ── Enrich commits with PR links ──
#
# Squash merges append "(#N)" to the subject; cliff.toml links those.
# For a commit without the suffix (pushed directly, or from before the
# repo went squash-only) we use the GitHub API to resolve its PR number
# and inject a markdown link into the raw_message before rendering.

enrich_context() {
  local ctx_file="$1"
  local out_file="$2"

  local have_gh=true
  if [[ -z "${GITHUB_TOKEN:-}" ]] || ! command -v gh >/dev/null 2>&1; then
    have_gh=false
  fi

  if ! $have_gh; then
    if [[ "${CI:-}" == "true" ]]; then
      echo "error: GITHUB_TOKEN missing or gh not installed in CI; cannot enrich PR links" >&2
      exit 1
    fi
    cp "$ctx_file" "$out_file"
    return
  fi

  local shas
  shas=$(jq -r '.[0].commits[].id' "$ctx_file")
  if [[ -z "$shas" ]]; then
    cp "$ctx_file" "$out_file"
    return
  fi

  local query='query { repository(owner: "gmuxapp", name: "gmux") {'
  while IFS= read -r sha; do
    [[ -z "$sha" ]] && continue
    query+=" c_${sha}: object(oid: \"${sha}\") { ... on Commit { associatedPullRequests(first: 1) { nodes { number url } } } }"
  done <<< "$shas"
  query+=' } }'

  local map_file
  map_file=$(mktemp)
  if ! gh api graphql -f query="$query" --jq '
    .data.repository | to_entries
    | map(select(.value != null and (.value.associatedPullRequests.nodes | length > 0)))
    | map({
        key: (.key | sub("^c_"; "")),
        value: .value.associatedPullRequests.nodes[0]
      })
    | from_entries
  ' > "$map_file"; then
    echo "error: GraphQL PR lookup failed" >&2
    rm -f "$map_file"
    exit 1
  fi

  jq --slurpfile prmap "$map_file" '
    .[0].commits = [.[0].commits[] |
      . as $c |
      ($prmap[0][$c.id] // null) as $pr |
      ($c.raw_message | split("\n")[0]) as $subject |
      if $pr != null and ($subject | test("\\(#[0-9]+\\)|\\(\\[#[0-9]+\\]") | not) then
        (.raw_message | split("\n")) as $lines |
        .raw_message = ([$lines[0] + " ([#\($pr.number)](\($pr.url)))"] + $lines[1:] | join("\n"))
      else .
      end
    ]
  ' "$ctx_file" > "$out_file"

  rm -f "$map_file"
}

ctx_input=$(mktemp)
ctx_enriched=$(mktemp)
echo "$context" > "$ctx_input"
enrich_context "$ctx_input" "$ctx_enriched"
section=$(git-cliff --from-context "$ctx_enriched")
rm -f "$ctx_input" "$ctx_enriched"

# ── Split git-cliff output into heading and bullets ──
#
# git-cliff's body template emits:
#
#   ## vX.Y.Z - 2026-04-10
#
#   ### Features
#   - ...
#
#   ---
#
# Heading (line 1) goes verbatim into changelog.mdx. The bullets
# (everything between the heading and the `---`) are reused in both
# the changelog entry and the PR body.

heading=$(echo "$section" | sed -n '/^## v/{p;q;}')
bullets=$(echo "$section" | awk '
  /^## v/ { in_section = 1; next }
  /^---$/ { in_section = 0 }
  in_section { print }
' | trim_blanks)

prose_trimmed=$(printf '%s' "$PROSE" | trim_blanks)

# ── Compose changelog.mdx entry ──
#
#   ## vX.Y.Z - 2026-04-10
#
#   <prose>
#
#   ### Features
#   - ...
#
#   ---

changelog_entry="${heading}"$'\n'
if [[ -n "$prose_trimmed" ]]; then
  changelog_entry+=$'\n'"${prose_trimmed}"$'\n'
fi
changelog_entry+=$'\n'"${bullets}"$'\n\n'"---"

# ── Compose release PR body ──
#
# The body is the human-editable surface. Reviewers edit prose between
# the `<!-- prose-start -->` markers; everything else is regenerated by
# the workflow on every push to main and every PR-body edit.
#
# When prose is empty, the marker block holds only a hint comment, so
# editors discover the right place to type without seeing placeholder
# prose leak into the changelog.

prose_block=""
if [[ -n "$prose_trimmed" ]]; then
  prose_block="${prose_trimmed}"
else
  prose_block="<!-- Optional: add release prose here. Headings, paragraphs, lists. Leave empty for patch-only releases. -->"
fi

pr_body=$(cat <<EOF
Release **${new_version}**.

Merging creates the \`${new_version}\` tag and triggers the release build.

<!-- prose-start -->
${prose_block}
<!-- prose-end -->

<!-- bullets-start: do not edit, regenerated from commits -->
${bullets}
<!-- bullets-end -->
EOF
)

# ── Output ──

echo "$new_version"

if $DRY_RUN; then
  echo ""
  echo "── changelog.mdx entry ──"
  echo "$changelog_entry"
  echo ""
  echo "── PR body ──"
  echo "$pr_body"
  exit 0
fi

# Write the next-version marker. Touching this file gives the release
# commit a non-empty diff so peter-evans can attach it to a PR.
echo "$new_version" > "$RELEASE_TARGET"

# Write PR body for the caller to apply. Not tracked in git.
printf '%s\n' "$pr_body" > "$PR_BODY_OUT"

# Insert the new section above the most recent existing entry.
if grep -q '^## v[0-9]' "$CHANGELOG"; then
  awk -v entry="$changelog_entry" '
    !inserted && /^## v[0-9]/ {
      printf "%s\n", entry
      inserted = 1
    }
    { print }
  ' "$CHANGELOG" > "$CHANGELOG.tmp"
else
  cp "$CHANGELOG" "$CHANGELOG.tmp"
  printf '\n%s\n' "$changelog_entry" >> "$CHANGELOG.tmp"
fi
mv "$CHANGELOG.tmp" "$CHANGELOG"

echo "Updated $CHANGELOG" >&2
echo "Updated $RELEASE_TARGET" >&2
echo "Wrote $PR_BODY_OUT" >&2
