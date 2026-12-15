# ADR 0006: Keep the snapshot of an unchanged repository

- Status: accepted
- Date: 2026-12-14

## Context

Git data was already incremental: mirrors are cached and kopia
deduplicates. Platform metadata was not. Every run exported every issue,
pull request and setting of every repository again, so an organization with
thousands of repositories spent its API budget, and most of the night, on
repositories nobody had touched.

Skipping work in a backup tool is dangerous. A wrong "nothing changed" is a
silent gap that is found during a restore.

## Decision

Before capturing a repository, a run observes its source state: the refs the
remote serves, the wiki's refs, the repository properties from discovery and
a provider *fingerprint* of platform activity. The state, the selected
artifact kinds and the tool version are hashed and stored as a snapshot tag,
`source-state`. A destination keeps its newest snapshot, and the repository
is reported as `unchanged`, only if all of these hold:

1. The newest snapshot of this policy at that destination has the same
   `source-state`.
2. The refs stored in that snapshot equal the refs the source serves now.
3. The repository is not due for a periodic full capture.

Rules that follow from "when in doubt, capture":

- **The destinations are the only evidence.** No local record takes part in
  the decision, so a lost or pruned snapshot, a new destination or a new
  host leads to a capture. Each destination is judged on its own.
- **The state is observed before the capture.** A change made during the
  capture looks like a difference in the next run.
- **Incomplete captures carry no state.** If LFS objects or a wiki could not
  be fetched, the next run tries again.
- **No signal, no skipping.** Organization, project and gist units are
  always captured, as is any repository whose refs or fingerprint could not
  be read.

Fingerprints come from an optional provider interface. GitHub answers for 50
repositories per GraphQL query, with the newest update time and the total
count of issues, pull requests, discussions, milestones and releases. Azure
DevOps has no "last updated" field, so its fingerprint is a digest of the
pull request list, the threads of active pull requests, branch policies,
service hooks and pipeline revisions.

Platforms don't signal everything. Webhooks, rulesets, permissions and
reactions on GitHub, and late comments on closed pull requests in Azure
DevOps, change silently. Every repository is therefore captured in full at
least every `incremental.fullEvery` (default 7 days). The moment differs per
repository, derived from its key, which spreads the work evenly over the
period instead of creating one heavy night a week.

A repository or project that did change is captured again, but not from
scratch. Every listing is read completely, so a deleted item is never kept by
mistake. The follow-up requests for a single item, which make up most of an
export, are avoided when the item's revision is the one in the previous
capture: reviews and commits of a pull request, release assets and uploaded
files on GitHub; revisions, comments and attachments of a work item, and the
threads of a closed pull request on Azure DevOps. The previous capture comes
from the workspace in the cache directory. It is used only if its manifest is
complete, its records match their checksums, and it was written by the same
version of bilge-pump. `metadataFullAt` in the manifest records when
everything was last read from the platform, and drives the same periodic full
capture.

With immutability, the period is capped at half the lock period: a
repository that never changes always has a newest snapshot that is still
locked.

## Consequences

- A quiet repository costs a `git ls-remote` and a share of one API query.
- The newest snapshot of a repository can be up to `fullEvery` old although
  nightly runs succeed. Runs record which snapshots they confirmed, and
  drills count `maxAge` from that confirmation.
- Silent changes can be up to `fullEvery` late in the backup. Operators who
  need them nightly set `skipUnchanged: false`.
- Losing the cache directory costs time, never data: the next run captures
  everything that changed from scratch.
- Every upgrade of bilge-pump captures everything once, because a new
  version may export more.
