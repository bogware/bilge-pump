package azuredevops

import "github.com/bogware/bilge-pump/internal/gitrefs"

// ForeignReferences reports the work item mentions in a commit message
// ("#12"). They name work items of whatever organization the commit is
// pushed to, never the restored copies, so every mention points outside the
// restore target (see the engine's commit reference check).
func (p *Provider) ForeignReferences(_, _, message string) []string {
	return gitrefs.AzureDevOps(message)
}

// DisablesCommitLinks reports that EnsureRepo turns off commit mention
// linking on the target repository (see provider.CommitLinkDisabler).
func (p *Provider) DisablesCommitLinks() bool { return true }
