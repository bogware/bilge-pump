# Public release checklist

Work through this list before flipping `bogware/bilge-pump` to public and
cutting the first release. Items are ordered: do the history and hygiene
checks **before** the repository becomes visible.

## 1. History and content hygiene

- [ ] Scan the full history for secrets: `go run ./tools/ci secrets` (runs
      `gitleaks dir` and `gitleaks git`).
- [ ] Review commit identities. Only noreply or role addresses should appear:
      `git log --format='%an <%ae>%n%cn <%ce>' | sort -u`
- [ ] Search for internal names, hostnames and personal data:
      `git grep -nI -e '@' -- ':!go.sum' | grep -v example` and a review of
      `examples/`, `docs/` and `testdata/`.
- [ ] Confirm every file is Apache-2.0 compatible and `NOTICE` is accurate.
- [ ] Set a Code of Conduct contact address (a role mailbox, never a
      personal one) in `SUPPORT.md` and `CODE_OF_CONDUCT.md`.
- [ ] Pin container base images by digest in `deploy/docker/Dockerfile` and
      `deploy/docker/Dockerfile.goreleaser` (remove the
      `TODO(public-release)` notes).
- [ ] Replace or vet the test-only MinIO image in
      `deploy/docker/compose.test.yaml` (`pgsty/minio`, a community rebuild,
      because upstream MinIO images can no longer be pulled), and pin every
      emulator image by digest.
- [ ] Run the cloud immutability paths (Azure version-level immutability,
      GCS retention) against real accounts; the emulators cannot test them.
- [ ] Run the provider suites against real GitHub and Azure DevOps test
      organizations (needs PATs), including a restore drill.

## 2. Organization settings

- [ ] Optionally create a maintainers team in the bogware organization and
      replace the individual owners in `.github/CODEOWNERS` and
      `GOVERNANCE.md` with it.
- [ ] Review the organization's **default repository permission**. It is
      currently *Write*; set it to *Read* (or *None*).
- [ ] Keep two-factor authentication required (already on).
- [ ] Restrict who can create public repositories, if desired.

## 3. Repository settings (after going public)

- [ ] Flip visibility to **public**.
- [ ] Enable **private vulnerability reporting** (SECURITY.md links to it).
- [ ] Enable **secret scanning** and **push protection**.
- [ ] Enable **Dependabot alerts**. Leave Dependabot *version updates* and
      *security update PRs* **off**: dependency updates are manual by
      policy.
- [ ] Enable **CodeQL** (via `.github/workflows/codeql.yml`).
- [ ] Enable **Discussions** (the issue template config links to them).
- [ ] Merge settings: squash only, auto-delete head branches, suggest
      updating PR branches.
- [ ] Require sign-off on web commits (DCO).
- [ ] Install a DCO check app, or add a DCO workflow.

## 4. Branch protection (ruleset on `main`)

- [ ] Require pull requests, with 1 approval (2 for format, crypto and
      release changes, enforced through CODEOWNERS).
- [ ] Dismiss stale approvals, and require review from code owners.
- [ ] Required status checks: `Lint`, `Test (ubuntu-latest)`,
      `Test (windows-latest)`, `Test (macos-latest)`,
      `Vulnerabilities and secrets`, `Cross-compile`, `Deployment assets`,
      `Analyze (go)`.
- [ ] Block force pushes and deletion. Require linear history.
- [ ] Optionally, require signed commits.
- [ ] Tag ruleset: only maintainers can create `v*` tags.

## 5. CI/CD

- [ ] In each workflow under `.github/workflows/`, replace the manual-only
      `on: workflow_dispatch` with the commented triggers.
- [ ] Set *Actions → General*: allow only selected actions (GitHub, verified
      creators, and the SHA-pinned actions used), and set the default
      workflow token permission to read-only.
- [ ] Create the **`release`** environment, with required reviewers and
      tag-only deployment branches.
- [ ] Confirm GHCR package visibility is public, and linked to the
      repository.
- [ ] Create `bogware/homebrew-tap` and `bogware/scoop-bucket` if desired,
      then remove `skip_upload` in `.goreleaser.yaml`.

## 6. Docs

- [ ] Publish the MkDocs site to GitHub Pages (`mkdocs gh-deploy`, or a Pages
      workflow).
- [ ] Add real badges to the README (CI, release, Scorecard, Go Report).

## 7. First release

- [ ] Update `CHANGELOG.md`.
- [ ] Tag `v0.1.0` (signed tag), and let `release.yml` build, sign and
      publish.
- [ ] Verify the published artifacts with the cosign commands from the
      release notes.
- [ ] Run the OpenSSF Scorecard workflow and address its findings.
