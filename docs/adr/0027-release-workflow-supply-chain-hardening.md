# ADR-0027: Release workflow supply-chain hardening: SHA-pinned actions, pinned tool versions, checksummed nfpm download, minimal permissions, build provenance

- **Status:** Accepted (amended 2026-12-14: the homebrew-tap workflow is
  pinned to a release tag, and no checkout keeps its credentials)
- **Date:** 2026-09-03
- **Sources:** TODO.md assessment of 2026-09-03; `.github/workflows/release.yml`, `.github/workflows/ci.yml`

## Context

All 30 `uses:` references across `release.yml` and `ci.yml` floated on a
major-version tag (`samuelb/homebrew-tap/…@main` floated on a branch), so a
compromised upstream tag or branch head would run in this repo's release
pipeline with `contents: write` and repo secrets on the next dispatch.
`golangci-lint` and `govulncheck` were installed at `latest`/`@latest`,
so a run could pick up a new tool version with no warning. The nfpm `.deb`
used to bootstrap the packaging step was curl'd by pinned version but its
download was never checksummed. `contents: write` was granted at the
workflow level, so all six jobs held it even though only `prepare` (the
version-bump commit) and `release` (the tag push and GitHub Release) use
it. No release artifact carried build provenance.

## Decision

- Every `uses:` in both workflows is pinned to a full commit SHA with a
  trailing `# vN` (or `# main`, for the homebrew-tap reusable workflow)
  comment recording the ref it was resolved from, so a `git blame` or diff
  shows what moved when re-pinning to a new version.
  - *Amendment 2026-12-14.* The homebrew-tap reusable workflow is pinned
    to the tap's `v1.0.0` release tag (`# v1.0.0`), not to a commit on its
    `main`, so it moves from release to release like any other action.
- `golangci-lint` (`version:`) and `govulncheck` (`go install …@`) are
  pinned to a specific version in both workflows instead of `latest`;
  bumping either is a deliberate, reviewable diff.
- The nfpm `.deb` download in the `release` job is checksummed against the
  sha256 published in that nfpm release's `checksums.txt` before `dpkg -i`
  runs it as root.
- `permissions: contents: write` moved off the workflow level and onto
  only the `prepare` and `release` jobs; every other job gets an explicit
  `contents: read`. `release` additionally gets `id-token: write` and
  `attestations: write` for the provenance step.
- `release` runs `actions/attest-build-provenance` over `dist/*` after
  checksums are generated, but only `if: inputs.dry_run == false` —
  attesting a dry run would create a permanent, publicly verifiable
  Sigstore record for artifacts that were never actually released.
- `prepare` now runs `govulncheck` (it previously only ran lint and tests),
  so a release can't ship a version the `vuln` CI job would have failed on
  a rebase-flavored branch.
  - *Amendment 2026-09-25.* Tests, lint and govulncheck moved out of
    `prepare` into a `verify` job with `contents: read` that `prepare`
    needs: they execute third-party code (vendored packages' `init`, the
    linters, a `go install`), which should not run next to a token that can
    push to `main`. The jobs that hold `contents: write` check out with
    `persist-credentials: false` and pass the token only to the one `git
    push` that needs it. `ci.yml` got its missing workflow-level
    `contents: read`.
  - *Amendment 2026-09-25.* The tag is pushed right before the GitHub
    Release is created, after packaging, checksums and attestation, so a
    failure in any of those no longer leaves an orphan tag that blocks both
    a re-run and a fresh dispatch. The tag step is idempotent: a re-run
    finds its own tag at the release commit and carries on.
  - *Amendment 2026-11-09.* `verify` ran on Linux only, so the darwin-only
    code (the AAC decoder, peer credentials, the tray) went into a release
    untested whenever the dispatched commit's CI run had failed or been
    skipped; a `verify-macos` job now runs the tests there, and `prepare`
    needs both. Each build job also runs the binary it built (`soma
    version`) and stops the release unless it reports the tag. That check
    lives in the build jobs because their token is read-only: the `release`
    job can mint an OIDC token, so nothing built from vendored code runs
    there.
  - *Amendment 2026-11-11.* The build jobs run `actions/setup-go` with
    `cache: false`. Its cache is shared with every workflow run on `main`,
    so the release binaries were built over a Go build cache that another
    workflow had written; they are now built from nothing. CodeQL had
    flagged the jobs (`actions/cache-poisoning/poisonable-step`), though
    the commit they check out is the release commit `prepare` pushed, not
    untrusted code.
  - *Amendment 2026-12-14.* Every `actions/checkout`, in every workflow,
    passes `persist-credentials: false`, not only those of the jobs that
    hold `contents: write`. None of the other jobs runs git against the
    remote, so none needs the job's token in `.git/config`, where every
    later step could read it.

## Consequences

- Bumping a pinned action means resolving a new SHA (`gh api
  repos/OWNER/REPO/commits/TAG`), not just editing a version number; the
  `# vN` comment is what makes that diff reviewable.
- The homebrew-tap reusable-workflow pin (`@main`) goes stale the moment
  that repo's `main` moves; it does not auto-track new commits the way a
  floating `@main` did. It must be re-pinned by hand when the tap workflow
  changes. (Amended 2026-12-14.) Pinned to a tap release instead, it is
  kept current by Dependabot, which updates reusable workflows as it does
  actions; a change to the tap workflow reaches this repository once the
  tap tags a release that contains it.
- The nfpm checksum is version-specific: bumping `NFPM_TOOL_VERSION` means
  updating `NFPM_DEB_SHA256` from that release's `checksums.txt` in the
  same change.

## Rejected alternatives

- **Attesting on dry runs too.** Rejected: it would create verifiable
  provenance for binaries that were built but never published, which is
  confusing to anyone later trying to match an attestation to a release.
