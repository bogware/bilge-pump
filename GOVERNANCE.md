# Governance

bilge-pump is an open source project stewarded by **bogware**.

## Roles

- **Users** — anyone running bilge-pump. Feedback via issues and discussions is
  a valued contribution.
- **Contributors** — anyone who has had a contribution merged.
- **Maintainers** — the people listed in `.github/CODEOWNERS`. They
  review and merge changes, triage issues, cut releases and handle security
  reports.

## Decision making

Day-to-day decisions are made by lazy consensus on pull requests: a change
merges when it has at least one maintainer approval and no unresolved
objections. Changes to **backup data formats, encryption, or the
compatibility guarantees** require approval from two maintainers and a
design note under `docs/architecture/decisions/`.

While the project has a single active maintainer, that maintainer may merge
their own pull requests. Every required check must still pass.

If consensus cannot be reached, maintainers decide by simple majority.

## Becoming a maintainer

Sustained, high-quality contributions (code, review, docs, triage) over
several months. Existing maintainers nominate and approve by majority.

## Compatibility promise

Every backup ever written by a released version of bilge-pump must remain
restorable by all later versions. Format versions are explicit in every
manifest, and readers for old versions are never removed.

## Changes to this document

Via pull request with approval from a majority of maintainers.
