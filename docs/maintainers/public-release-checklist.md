# Public release checklist

Work through this list before flipping `bogware/bilge-pump` to public and
cutting the first release. Items are ordered: finish the history and hygiene
checks **before** the repository becomes visible. Checked items are done.

## 1. History and content hygiene

- [x] Scan the full history for secrets: `go run ./tools/ci secrets` (runs
      `gitleaks dir` and `gitleaks git`).
- [x] Review commit identities. Only noreply or role addresses should
      appear: `git log --format='%an <%ae>%n%cn <%ce>' | sort -u`
- [x] Search the tree and the history for internal names, hostnames,
      account IDs and personal data, including `examples/`, `docs/` and
      `testdata/`. The only GUIDs left are public Azure DevOps constants and
      placeholders.
- [ ] Run a dependency license report (for example
      `go run github.com/google/go-licenses/v2@latest report ./cmd/bilge`)
      and confirm that every license is Apache-2.0 compatible. `NOTICE`
      points to the SBOM published with each release.
      `dependency-review.yml` enforces the license allow-list on pull
      requests.
- [x] Code of Conduct contact: reports go through private vulnerability
      reporting (see `SUPPORT.md`) until a role mailbox exists.
- [x] Pin container base images by digest (`deploy/docker/Dockerfile`,
      `deploy/docker/Dockerfile.goreleaser`).
- [x] Pin every emulator and dev-stack image by digest
      (`deploy/docker/compose*.yaml`). MinIO uses `pgsty/minio` and
      `pgsty/mc`, community rebuilds, because upstream MinIO images can no
      longer be pulled. They are used only for local tests and the dev
      stack.
- [x] Run the provider suites against real GitHub and Azure DevOps test
      organizations, including a restore drill.
- [x] Run AWS S3 (with Object Lock) and Azure Blob against real accounts.
- [ ] Run the Azure version-level immutability and Google Cloud Storage
      retention paths against real accounts. The emulators cannot test them.
      This is optional for v0.1.0, and the storage guide says these paths
      are emulator-tested.
- [x] Independent pre-release code review. Its findings are fixed: write
      guard, git hardening, server, storage and crypto.

## 2. Organization settings

- [x] CODEOWNERS uses individual owners (`@draxios`). A team can replace
      them later.
- [ ] Review the organization's **default repository permission**. It is
      currently *Write*; set it to *Read* (or *None*).
- [x] Two-factor authentication is required.
- [ ] Optional: restrict who can create public repositories.

## 3. Repository settings (after going public)

- [ ] Flip visibility to **public**.
- [ ] Enable **private vulnerability reporting** (SECURITY.md links to it).
- [ ] Enable **secret scanning** and **push protection**.
- [x] **Dependabot alerts** are on. Dependabot *version updates* and
      *security update PRs* stay **off**: dependency updates are manual by
      policy.
- [ ] Enable **Discussions** (the README, SUPPORT.md and the issue template
      config link to them).
- [x] Merge settings: squash only, and auto-delete head branches.
- [x] Require sign-off on web commits (DCO).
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
- [ ] Optional: require signed commits.
- [ ] Tag ruleset: only maintainers can create `v*` tags.

## 5. CI/CD

- [ ] Merge the `release/enable-ci` branch. It turns on the workflow
      triggers (push, pull request, schedule, tag) that are manual-only
      while the repository is private.
- [x] Workflows are linted with actionlint, and every action is pinned by
      SHA.
- [x] Actions settings: the default workflow token is read-only, and
      workflows can't approve pull requests.
- [ ] Optional: allow only selected actions (GitHub, verified creators, and
      the SHA-pinned actions the workflows use).
- [ ] Create the **`release`** environment, with required reviewers and
      tag-only deployment branches.
- [ ] After the first release, confirm the GHCR packages `bilge` and
      `charts/bilge` are public and linked to the repository.
- [ ] Optional: create `bogware/homebrew-tap` and `bogware/scoop-bucket`,
      then remove `skip_upload` in `.goreleaser.yaml`.

## 6. Docs

- [x] The docs site builds with `mkdocs build --strict`.
- [ ] Turn on GitHub Pages with *Source: GitHub Actions*. The `docs.yml`
      workflow publishes the site on pushes to `main` once it is enabled.
- [x] The README has badges for CI, release, Scorecard, Go Report Card and
      the license. They show real values once the repository is public and
      the workflows have run.

## 7. First release

- [ ] In `CHANGELOG.md`, replace `## [0.1.0] - Unreleased` with the release
      date.
- [ ] Tag `v0.1.0` with a signed tag (`git tag -s v0.1.0 -m "bilge v0.1.0"`)
      and push it. `release.yml` builds, signs and publishes a **draft**
      release, plus the container image and Helm chart.
- [ ] Review the draft release notes. Paste the 0.1.0 section of
      `CHANGELOG.md` at the top, then publish.
- [ ] Verify the published artifacts with the cosign commands in the
      release notes, and pull and run the image.
- [ ] Run the OpenSSF Scorecard workflow and address its findings.
