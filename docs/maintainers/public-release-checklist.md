# Public release checklist

Work through this list to take `bogware/bilge-pump` public and cut a
release. Items are ordered: the hygiene checks come **before** the
repository becomes visible. Checked items are done.

## 1. History and content hygiene

- [x] Scan the full history for secrets: `go run ./tools/ci secrets` (runs
      `gitleaks dir` and `gitleaks git`).
- [x] Review commit identities. Only noreply or role addresses should
      appear: `git log --format='%an <%ae>%n%cn <%ce>' | sort -u`
- [x] Search the tree and the history for internal names, hostnames,
      account IDs and personal data, including `examples/`, `docs/` and
      `testdata/`. The only GUIDs left are public Azure DevOps constants and
      placeholders.
- [x] Dependency licenses. All 217 modules linked into `bilge-pump` are
      Apache-2.0, MIT, BSD, ISC, CC0, public domain or MPL-2.0 (used
      unmodified; see `NOTICE`). To recheck, list them with
      `go list -deps -f '{{with .Module}}{{.Path}} {{.Dir}}{{end}}' ./cmd/bilge-pump | sort -u`
      and read each module's license files, or use a tool such as
      `go-licenses`. `dependency-review.yml` enforces the allow-list on pull
      requests.
- [x] Code of Conduct contact: reports go through private vulnerability
      reporting (see `SUPPORT.md`) until a role mailbox exists.
- [x] Pin container base images and every emulator and dev-stack image by
      digest. MinIO uses `pgsty/minio` and `pgsty/mc`, community rebuilds,
      because upstream MinIO images can no longer be pulled; they are only
      used for local tests and the dev stack.
- [x] Run the provider suites against real GitHub and Azure DevOps test
      organizations, including a restore drill.
- [x] Run AWS S3 (with Object Lock) and Azure Blob against real accounts.
- [ ] Optional: run the Azure version-level immutability and Google Cloud
      Storage retention paths against real accounts. The emulators cannot
      test them, and the storage guide says so.
- [x] Independent pre-release code review. Its findings are fixed: write
      guard, git hardening, server, storage and crypto.

## 2. Release rehearsal (private)

- [x] `v0.1.0-rc.1` and `-rc.2` (pre-rename) built by `release.yml` from the private repository: six
      platform archives, SBOMs, a cosign-signed `checksums.txt`, SLSA
      provenance, a signed multi-arch image (`ghcr.io/bogware/bilge-pump`) and a
      signed Helm chart (`ghcr.io/bogware/charts/bilge-pump`).
- [x] Verified like a user would: checksums, `cosign verify-blob`, a
      tampered file is rejected, `cosign verify` of the image and chart, the
      binaries and the image run and report the right version.
- [x] Release notes are the version's section of `CHANGELOG.md`.
- GitHub artifact attestations need a public repository on the Free plan,
  so the rehearsal skips them; `v0.5.0` gets them.
- [ ] Rename rehearsal: `v0.5.0-rc.1` from the private repository, checked
      the same way, now that the project, command, image, chart and archives
      are all named `bilge-pump`.

## 3. README and presentation

- [x] README with logo, animated terminal demo, console screenshots,
      install commands and verification steps. Regenerate the media with
      `docs/assets/demo/record.sh`, `tools/termcast`, `console.sh` and
      `screenshots.mjs`.
- [x] Repository description, website and topics.
- [ ] Upload `docs/assets/social-preview.png` as the social preview
      (*Settings → General → Social preview*).

## 4. Organization settings (maintainer)

- [x] CODEOWNERS uses individual owners (`@draxios`).
- [x] Two-factor authentication is required.
- [ ] Set the organization's **default repository permission** to *Read*
      (or *None*). It is currently *Write*.
- [ ] Optional: restrict who can create public repositories.

## 5. Go public (maintainer)

- [ ] Flip visibility to **public**.

## 6. Repository settings (after going public)

- [ ] Enable **private vulnerability reporting** (SECURITY.md links to it).
- [ ] Enable **secret scanning** and **push protection**.
- [x] **Dependabot alerts** are on. Dependabot *version updates* and
      *security update PRs* stay **off**: dependency updates are manual by
      policy.
- [ ] Enable **Discussions** (the README, SUPPORT.md and the issue template
      config link to them).
- [x] Merge settings: squash only, and auto-delete head branches.
- [x] Require sign-off on web commits (DCO).
- [ ] Optional: install a DCO check app, or add a DCO workflow.
- [ ] Make the GHCR packages `bilge-pump` and `charts/bilge-pump` **public** (package
      settings), and link them to the repository.

## 7. Branch and tag rules

- [ ] Ruleset on `main`: block force pushes and deletion, require linear
      history and the status checks `Lint`, `Test (ubuntu-latest)`,
      `Test (windows-latest)`, `Test (macos-latest)`,
      `Vulnerabilities and secrets`, `Cross-compile`, `Deployment assets`,
      `Analyze (go)`. Require pull requests with code owner review once
      there is a second maintainer (a sole maintainer can't approve their
      own pull requests).
- [ ] Tag ruleset: only maintainers can create, update or delete `v*` tags.

## 8. CI/CD

- [ ] Merge the `release/enable-ci` branch. It turns on the workflow
      triggers (push, pull request, schedule, tag) that are manual-only
      while the repository is private.
- [x] Workflows are linted with actionlint, and every action is pinned by
      SHA.
- [x] Actions settings: the default workflow token is read-only, and
      workflows can't approve pull requests.
- [ ] Optional: create `bogware/homebrew-tap` and `bogware/scoop-bucket`,
      then remove `skip_upload` in `.goreleaser.yaml`.

## 9. Docs

- [x] The docs site builds with `mkdocs build --strict`.
- [ ] Turn on GitHub Pages with *Source: GitHub Actions*, then run the Docs
      workflow.

## 10. First release

- [ ] In `CHANGELOG.md`, replace `## [0.5.0] - Unreleased` with the release
      date.
- [ ] Tag `v0.5.0` (`git tag -s v0.5.0 -m "bilge-pump v0.5.0"`) and push it.
      Only someone who can push `v*` tags can release (the tag ruleset in
      section 7), so no deployment environment is needed.
      `release.yml` builds, signs and attests the release, and publishes it
      as a **draft** with the container image and Helm chart.
- [ ] Verify the artifacts with the cosign and `gh attestation verify`
      commands in the release notes, pull and run the image, then publish
      the draft.
- [ ] Delete the `v0.5.0-rc.*` draft releases, their tags and their GHCR
      versions.
- [ ] Run the OpenSSF Scorecard workflow and address its findings.
