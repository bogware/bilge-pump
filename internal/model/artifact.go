// Package model holds data types shared by providers, formats, the engine and
// the server. Types in this package are serialized into backup manifests, so
// changes must be backward compatible: add fields, never repurpose them.
package model

import (
	"fmt"
	"sort"
	"strings"
)

// ArtifactKind identifies a category of data captured for a unit.
type ArtifactKind string

// Git data.
const (
	ArtifactGit      ArtifactKind = "git"       // all refs of the repository (bare mirror)
	ArtifactPullRefs ArtifactKind = "pull-refs" // refs/pull/* (GitHub) and refs/pull/*/merge style refs
	ArtifactLFS      ArtifactKind = "lfs"       // Git LFS objects
	ArtifactWiki     ArtifactKind = "wiki"      // repository / project wiki (git backed)
)

// Collaboration data.
const (
	ArtifactIssues         ArtifactKind = "issues"          // issues + comments + events + reactions
	ArtifactPullRequests   ArtifactKind = "pull-requests"   // PRs + reviews + review comments + threads
	ArtifactDiscussions    ArtifactKind = "discussions"     // GitHub Discussions
	ArtifactProjects       ArtifactKind = "projects"        // GitHub Projects (v2)
	ArtifactWorkItems      ArtifactKind = "work-items"      // Azure Boards work items, revisions, comments, attachments
	ArtifactBoards         ArtifactKind = "boards"          // area/iteration paths, team boards, backlogs, queries
	ArtifactLabels         ArtifactKind = "labels"          // labels and milestones
	ArtifactReleases       ArtifactKind = "releases"        // releases (notes, tags)
	ArtifactReleaseAssets  ArtifactKind = "release-assets"  // release binary assets
	ArtifactAttachments    ArtifactKind = "attachments"     // attachments referenced from issues / work items
	ArtifactGists          ArtifactKind = "gists"           // GitHub gists
	ArtifactTestPlans      ArtifactKind = "test-plans"      // Azure Test Plans
	ArtifactCommitComments ArtifactKind = "commit-comments" // comments on commits
	ArtifactRepoTopics     ArtifactKind = "topics"          // repository topics / description / homepage
	ArtifactDeployKeys     ArtifactKind = "deploy-keys"     // public parts of deploy keys
	ArtifactEnvironments   ArtifactKind = "environments"    // deployment environments, protection rules
	ArtifactPipelines      ArtifactKind = "pipelines"       // Actions workflows metadata, ADO pipelines / classic build+release definitions
	ArtifactVariables      ArtifactKind = "variables"       // Actions variables, ADO variable groups (non-secret values)
	ArtifactSecrets        ArtifactKind = "secrets"         // secret NAMES and metadata only; restored as placeholders
	ArtifactServiceConns   ArtifactKind = "service-connections"
	ArtifactSettings       ArtifactKind = "settings"        // repo / org / project settings
	ArtifactBranchPolicies ArtifactKind = "branch-policies" // branch protection, rulesets, ADO branch policies
	ArtifactWebhooks       ArtifactKind = "webhooks"        // webhooks / service hooks (secrets redacted)
	ArtifactTeams          ArtifactKind = "teams"           // teams and memberships
	ArtifactPermissions    ArtifactKind = "permissions"     // collaborators, team permissions, ACLs
	ArtifactPackages       ArtifactKind = "packages"        // GitHub Packages / Azure Artifacts (opt-in)
	ArtifactSecurity       ArtifactKind = "security"        // security settings, alerts state (code scanning, dependabot, secret scanning)
	ArtifactAuditLog       ArtifactKind = "audit-log"       // org audit log (where the plan allows)
)

// AllArtifacts lists every known artifact kind in a stable order.
var AllArtifacts = []ArtifactKind{
	ArtifactGit, ArtifactPullRefs, ArtifactLFS, ArtifactWiki,
	ArtifactIssues, ArtifactPullRequests, ArtifactDiscussions, ArtifactProjects,
	ArtifactWorkItems, ArtifactBoards, ArtifactLabels, ArtifactReleases, ArtifactReleaseAssets,
	ArtifactAttachments, ArtifactGists, ArtifactTestPlans, ArtifactCommitComments,
	ArtifactRepoTopics, ArtifactDeployKeys, ArtifactEnvironments, ArtifactPipelines,
	ArtifactVariables, ArtifactSecrets, ArtifactServiceConns, ArtifactSettings,
	ArtifactBranchPolicies, ArtifactWebhooks, ArtifactTeams, ArtifactPermissions,
	ArtifactPackages, ArtifactSecurity, ArtifactAuditLog,
}

// OptInArtifacts are not backed up unless explicitly requested.
var OptInArtifacts = map[ArtifactKind]bool{
	ArtifactPackages: true,
}

// ParseArtifactKind validates a kind name.
func ParseArtifactKind(s string) (ArtifactKind, error) {
	k := ArtifactKind(strings.ToLower(strings.TrimSpace(s)))
	for _, a := range AllArtifacts {
		if a == k {
			return k, nil
		}
	}
	return "", fmt.Errorf("unknown artifact kind %q", s)
}

// ArtifactSet is a set of artifact kinds.
type ArtifactSet map[ArtifactKind]bool

// DefaultArtifacts returns every kind except opt-in kinds.
func DefaultArtifacts() ArtifactSet {
	s := ArtifactSet{}
	for _, k := range AllArtifacts {
		if !OptInArtifacts[k] {
			s[k] = true
		}
	}
	return s
}

// NewArtifactSet builds a set from kinds.
func NewArtifactSet(kinds ...ArtifactKind) ArtifactSet {
	s := ArtifactSet{}
	for _, k := range kinds {
		s[k] = true
	}
	return s
}

// Has reports whether k is in the set.
func (s ArtifactSet) Has(k ArtifactKind) bool { return s[k] }

// Intersect returns kinds present in both sets.
func (s ArtifactSet) Intersect(o ArtifactSet) ArtifactSet {
	r := ArtifactSet{}
	for k := range s {
		if o[k] {
			r[k] = true
		}
	}
	return r
}

// Sorted returns the kinds in AllArtifacts order.
func (s ArtifactSet) Sorted() []ArtifactKind {
	out := make([]ArtifactKind, 0, len(s))
	for _, k := range AllArtifacts {
		if s[k] {
			out = append(out, k)
		}
	}
	// Unknown kinds (from newer manifests) are appended alphabetically.
	var extra []string
	for k := range s {
		if _, err := ParseArtifactKind(string(k)); err != nil {
			extra = append(extra, string(k))
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		out = append(out, ArtifactKind(k))
	}
	return out
}

// SecretPlaceholder returns the value used when restoring a secret whose real
// value cannot be read from the source platform.
func SecretPlaceholder(name string) string {
	var b strings.Builder
	b.WriteString("BILGE_PUMP_PLACEHOLDER_")
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
