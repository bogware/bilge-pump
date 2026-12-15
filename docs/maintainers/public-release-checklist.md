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
- [x] Rename rehearsal: `v0.5.0-rc.1` from the private repository, checked
      the same way, now that the project, command, image, chart and archives
      are all named `bilge-pump`.

## 3. README and presentation

- [x] README with logo, animated terminal demo, console screenshots,
      install commands and verification steps. Regenerate the media with
      `docs/assets/demo/record.sh`, `tools/termcast`, `console.sh` and
      `screenshots.mjs`.
- [x] Repository description, website and topics.
- [x] Upload `docs/assets/social-preview.png` as the social preview
      (*Settings → General → Social preview*).

## 4. Organization settings (maintainer)

- [x] CODEOWNERS uses individual owners (`@draxios`).
- [x] Two-factor authentication is required.
- [ ] Set the organization's **default repository permission** to *Read*
      (or *None*). It is currently *Write*.
- [ ] Optional: restrict who can create public repositories.

## 5. Go public (maintainer)

- [x] Flip visibility to **public**.

## 6. Repository settings (after going public)

- [x] Enable **private vulnerability reporting** (SECURITY.md links to it).
- [x] Enable **secret scanning** and **push protection**. (Non-provider
      patterns and validity checks need GitHub Advanced Security.)
- [x] **Dependabot alerts** are on. Dependabot *version updates* and
      *security update PRs* stay **off**: dependency updates are manual by
      policy.
- [x] Enable **Discussions** (the README, SUPPORT.md and the issue template
      config link to them).
- [x] Merge settings: squash only, and auto-delete head branches.
- [x] Require sign-off on web commits (DCO).
- [ ] Optional: install a DCO check app, or add a DCO workflow.
- [x] Make the GHCR packages `bilge-pump` and `charts/bilge-pump` **public** (package
      settings), and link them to the repository.

## 7. Branch and tag rules

- [x] Ruleset `main`: block force pushes and deletion, require linear
      history, pull requests (squash only, conversations resolved) and the
      status checks `Lint`, `Test (ubuntu-latest)`, `Test (windows-latest)`,
      `Test (macos-latest)`, `Integration (storage emulators)`,
      `Vulnerabilities and secrets`, `Cross-compile`, `Deployment assets`,
      `Analyze (go)`, on a branch that is up to date with `main`. Nobody
      can bypass the rules. Pull requests need no approving review yet (a
      sole maintainer can't approve their own).
- [ ] Require one approving review with code owner review once there is a
      second maintainer.
- [x] Ruleset `release tags`: only repository admins can create, update or
      delete `v*` tags.

## 8. CI/CD

- [x] Turn on the workflow triggers (push, pull request, schedule, tag)
      that were manual-only while the repository was private.
- [x] Workflows are linted with actionlint, and every action is pinned by
      SHA.
- [x] Actions settings: the default workflow token is read-only, workflows
      can't approve pull requests, and actions must be pinned by full commit
      SHA.
- [x] Homebrew and Scoop: add a write deploy key for this project to
      `bogware/homebrew-tap` and `bogware/scoop-bucket`, store the private
      keys as the `HOMEBREW_TAP_SSH_KEY` and `SCOOP_BUCKET_SSH_KEY` secrets
      of the `release` environment, which only `v*` tags can use, and add bilge-pump to both READMEs. Stable releases then publish the
      cask and manifest; add the `brew` and `scoop` commands to the README.

## 9. Docs

- [x] The docs site builds with `mkdocs build --strict`.
- [x] GitHub Pages is on with *Source: GitHub Actions*:
      <https://bogware.github.io/bilge-pump/>.

## 10. First release

- [x] In `CHANGELOG.md`, replace `## [0.5.0] - Unreleased` with the release
      date.
- [x] Tag `v0.5.0` and push it. Only repository admins can push `v*` tags
      (the tag ruleset in section 7). `release.yml` builds, signs and attests the release, and
      creates it as a **draft** with the container image and Helm chart.
- [x] Verify the artifacts with the cosign and `gh attestation verify`
      commands in the release notes, pull and run the image, then publish
      the draft with an announcement:
      `gh release edit vX.Y.Z --draft=false --latest --discussion-category Announcements`
      (a discussion category set on a draft has no effect).
- [x] Delete the `v0.5.0-rc.*` draft releases, their tags and their GHCR
      versions.
- [x] OpenSSF Scorecard runs on every push to `main`. Docs dependencies are
      now hash-pinned.
      Code-Review, Maintained, Contributors and CII-Best-Practices improve
      with time, a second maintainer and an OpenSSF Best Practices badge.
- [ ] OpenSSF Best Practices badge: sign in to <https://www.bestpractices.dev>
      and add the repository. The answers come from `.bestpractices.json`;
      keep that file up to date.
- [x] Files, container image and Helm chart carry build provenance
      (`attest.yml`).
