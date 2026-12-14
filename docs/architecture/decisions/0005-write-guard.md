# ADR 0005: bilge-pump never writes to what it backs up

- Status: accepted
- Date: 2026-12-11

## Context

A backup tool holds powerful credentials for the systems it protects. A bug,
a misconfiguration (a replica URL that resolves to the source, a restore
target typed wrong) or a compromised configuration must not be able to turn
it into the thing that destroys the data it exists to protect. Restores and
drills legitimately need to create repositories, push and import metadata,
so "read-only everywhere" is not an option.

## Decision

bilge-pump may only write to resources it created itself, or that an operator
explicitly adopted, and never to a backup source. Protection always wins
over ownership. This is enforced in independent layers that each fail
closed (`internal/guard`):

1. **Provider HTTP guard.** Every GitHub and Azure DevOps API request passes a
   classifier. Reads pass. Mutating requests need a write-mode guard on the
   request context and a target the guard allows; unknown mutating
   endpoints, GraphQL mutations without a declared scope, and requests
   outside the declared scope are refused before they leave the process.
2. **Git guard.** The git engine is wrapped: pushes (including LFS) need a
   write-mode guard and an owned, unprotected remote. Source fetches during
   backup record their URLs as protected.
3. **Engine rules.** Backups read sources under a read-only *capture* guard
   that records every unit read (name, immutable ID, URLs) in a ledger as
   protected. Restores, drills and replicas run under a *write* guard.
   Restores also protect, for the run, every unit on the destination and the
   snapshot's own source, so a fresh disaster-recovery host with no ledger
   history is just as safe. A restore target must be new (bilge-pump creates it),
   empty (plain git remotes, then claimed), or owned from an earlier run with
   the same immutable ID. Drills may delete only repositories the ledger
   shows bilge-pump created, re-checking the live ID. `--force` and
   `--allow-existing` never override the guard.
4. **Credentials.** `doctor` warns when a source credential can write.
   Read-only credentials for backups are recommended.

The ledger lives at `<cacheDir>/guard/ledger.json` (file-locked, atomically
replaced). `bilge-pump guard adopt` is the only way to hand bilge-pump an existing
resource, e.g. an empty sandbox organization; it refuses anything a
configured source covers or that was ever backed up, and adopted resources
are never deleted.

## Consequences

- bilge-pump cannot roll a damaged repository back in place, or restore over an
  existing one. Disaster recovery restores into new repositories (or a new
  project/organization) which operators verify and then rename or swap.
  Repositories deleted from a protected organization are restored under a
  new name.
- Organization-level metadata (teams, settings, org secrets) can only be
  restored into an organization bilge-pump owns (adopted); restoring it into a
  backed-up organization is a manual step.
- Azure DevOps restores create the target project when it is missing, so
  project-level artifacts (work items, pipelines…) land in a project bilge-pump
  owns; restoring a repository into an existing project restores the
  repository and its pull requests only.
- Every new provider must classify its mutating requests; anything it does
  not classify is refused, which surfaces as a test failure rather than an
  unsafe write.
