# AGENTS.md

## Correctness

Prioritize verifiable, correct behavior above all else. If something has lots of race conditions or other edgecases that are difficult to test and reason about, it is likely the wrong approach. If a library does something more reliably than what we can achieve, it is worth considering.

## State discipline

Never add new state without justification. Before adding a field, ask: who owns it, who updates it, and can it be derived from existing state instead? Prefer derivation over storage. New state creates maintenance burden, sync bugs, and lifecycle complexity.

## Peering model

Hub-and-spoke: each node's SSE stream only includes sessions it **owns** (local + devcontainer). Network peer sessions are excluded. `PeerConfig.Local` distinguishes the two: only the Docker watcher sets it. Tailscale-discovered and manual peers are not Local.

## Commits and releases

Every commit on `main` is changelog material: the release pipeline
(`version.sh` + [git-cliff](https://git-cliff.org/)) reads commit
messages directly. PRs are squash-merged, so each PR lands as one
commit whose subject is the PR title. Rules that follow from this:

- **Every commit is a conventional commit**, not just PR titles. Use
  `feat:`, `fix:`, `docs:`, `perf:`, `security:`, `refactor:`,
  `chore:`, `ci:`, `test:`, `style:`, `build:`. `feat!:` or
  `BREAKING CHANGE:` footer marks a major bump.
- **Scopes are optional but encouraged** for monorepo areas: `web`,
  `daemon`, `cli`, `adapter`, `peering`, `devcontainer`, `docs`.
  Example: `feat(peering): reconnect after system sleep`. Scopes show
  up as bold tags in the changelog: `- **(peering)** reconnect after
  system sleep`. The `release` scope is reserved for release-flow
  plumbing (workflows, notify-discord, cliff.toml itself) and is
  hidden from the changelog and bump computation: those changes
  affect maintainers, not users. Breaking release-scope changes
  (`feat(release)!:`) still surface so consumers of the release
  pipeline know to act.
- **Write PR titles and commit messages as user-facing changelog
  bullets.** The PR title's text after `type: ` becomes the bullet
  verbatim. Lowercase, no trailing
  period, imperative mood. Good: `fix: prevent recursive config fetch
  storm`. Bad: `fix: Fixed the config storm issue.`.
- **Release behavior by type**: `feat` bumps minor, `fix` / `perf` /
  `security` bumps patch, `feat!` / `fix!` / `BREAKING CHANGE:` bumps
  major. `docs` appears in the changelog but doesn't trigger a
  release on its own. Everything else is hidden.
- **Security fixes** use `security:` (or `security!:` for breaking
  security changes) and appear in their own `### Security` section at
  the top of the release, right after Breaking.
- **PRs are squash-merged.** The PR title becomes the subject of the
  single commit on `main` (GitHub appends ` (#N)`) and the PR body
  becomes its body. Commits on the branch must still be conventional
  (CI checks them), but only the title reaches the changelog. Use
  `jj describe` to fix up commit messages.
- **Reverts**: title a revert PR `revert: <original title> (#N)`,
  where #N is the PR being reverted, **and** keep a
  `Reverts gmuxapp/gmux#N` line in the body. The body line is the
  unambiguous form, so always include it, especially when reverting a
  revert. The release pipeline then leaves #N out of the changelog. GitHub's
  Revert button writes the body line, but its `Revert "…"` title fails
  the PR title check: retitle it to `revert: <original title> (#N)`.
- **Prose highlights for a release** live in the open `release/next`
  PR body, between the `<!-- prose-start -->` and `<!-- prose-end -->`
  markers. The PR body is the single source of truth: edit it
  directly in the GitHub UI, and the regen workflow re-syncs
  `changelog.mdx` and the bullets section of the body on every edit
  (and on every push to `main`). There is no `RELEASE_HIGHLIGHTS.md`
  file and no script to run after editing. Leave the prose section
  empty for patch-only releases that don't need curated prose; the
  Discord announcement falls back to the auto-generated bullet list
  so subscribers can still see what changed without clicking through.

## Other rules

- Push changes and create pull requests. Don't commit directly to
  `main`.
- Use `./scripts/install.sh` when asked to install locally.
- **Frontend and UI changes are developed iteratively with a human in
  the loop.** Show the actual rendered result (screenshots against
  `?mock` fixtures) at each design step, expect several rounds of
  feedback, and never merge a user-facing change without explicit
  approval. Visual design decisions are the user's to make.
