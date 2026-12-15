# Contributing to bilge-pump

Thanks for helping keep everyone's source code afloat. This guide covers how to
build, test and submit changes.

## Ground rules

- Be kind. All participation is covered by the [Code of Conduct](CODE_OF_CONDUCT.md).
- Security issues are **never** filed as public issues. See [SECURITY.md](SECURITY.md).
- Never commit credentials, tokens, customer data, real organization names,
  hostnames or personal information — not in code, tests, fixtures, docs or
  commit messages. Use the placeholders in [Test data](#test-data).

## Developer Certificate of Origin (DCO)

We use the [DCO](https://developercertificate.org/) instead of a CLA. Every
commit must carry a `Signed-off-by` trailer certifying you have the right to
submit it under the project license (Apache-2.0):

```sh
git commit -s -m "feat(storage): add WebDAV backend"
```

Configure git to use your GitHub **noreply** address so your personal email is
not published in history:

```sh
git config user.email "<id>+<login>@users.noreply.github.com"
```

## Development setup

Requirements:

| Tool | Version | Purpose |
|------|---------|---------|
| Go | see `go.mod` | build and test |
| git, git-lfs | 2.40+ / 3.x | system git engine and integration tests |
| Docker (optional) | 24+ | storage emulators for integration tests, container image |
| golangci-lint | 2.x | linting |
| gitleaks | 8.x | secret scanning |

```sh
git clone https://github.com/bogware/bilge-pump
cd bilge-pump
go run ./tools/ci build      # builds ./bin/bilge-pump
./bin/bilge-pump --help
```

## Local CI

CI runs **locally first**: the hosted workflows run the same gates on every
pull request, so run them on your machine before pushing:

```sh
go run ./tools/ci all          # fmt-check, vet, lint, test, vuln, secrets, build
go run ./tools/ci test         # unit tests with the race detector
go run ./tools/ci integration  # storage emulators via Docker (MinIO, Azurite, fake-gcs)
go run ./tools/ci fuzz         # every fuzz test for 20 seconds (BILGE_PUMP_CI_FUZZTIME)
go run ./tools/ci lint
go run ./tools/ci secrets      # gitleaks over the working tree and history
go run ./tools/ci help
```

A `Makefile` with the same targets exists for convenience on Unix-like systems.

Optional but recommended: install the [pre-commit](https://pre-commit.com/)
hooks, which run formatting and gitleaks on every commit:

```sh
pre-commit install
```

## Coding standards

- `gofmt`/`goimports` formatting; `golangci-lint` must pass with the repo config.
- Public behavior changes need tests. Bug fixes need a regression test.
- Prefer the standard library. New dependencies need a short justification in
  the PR (maintenance status, license, transitive footprint). Licenses must be
  compatible with Apache-2.0 (no GPL/AGPL/SSPL).
- Errors are wrapped with context (`fmt.Errorf("listing repos: %w", err)`) and
  never include secrets. Use the redaction helpers in `internal/redact`.
- Logs are structured (`log/slog`). Never log tokens, passphrases, keys or
  full URLs that may contain credentials.
- Dependency upgrades are **manual and deliberate**. We do not run scheduled
  dependency bots; upgrade in a dedicated PR with release notes reviewed.

## Commit messages

We follow [Conventional Commits](https://www.conventionalcommits.org/):

```
feat(provider/github): back up Discussions via GraphQL
fix(format/bundle): handle repositories with no refs
docs: describe immutable S3 retention
```

Types: `feat`, `fix`, `docs`, `refactor`, `perf`, `test`, `build`, `ci`,
`chore`, `security`. The changelog is generated from these.

## Test data

Use reserved names in tests, fixtures and docs:

- Organizations / projects: `example-org`, `contoso`, `fabrikam`
- Users: `octo-user`, `example-user`
- Domains: `example.com`, `example.org`, `ghe.example.com`
- Emails: `user@example.com`
- Tokens: obviously fake values such as `ghp_EXAMPLEEXAMPLEEXAMPLEEXAMPLE0000`
  (allow-listed in `.gitleaks.toml`)

## Pull requests

1. Fork and branch from `main`.
2. Keep PRs focused; one logical change per PR.
3. Run `go run ./tools/ci all`.
4. Fill in the PR template, including how you tested restore paths if your
   change touches backup data formats. **Backward compatibility of on-disk and
   in-bucket formats is a hard requirement** — existing backups must always
   remain restorable.

## License

By contributing you agree your contributions are licensed under the
[Apache License 2.0](LICENSE).
