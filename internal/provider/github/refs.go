package github

import "github.com/bogware/bilge-pump/internal/gitrefs"

// ForeignReferences reports the references in a commit message that GitHub
// would resolve to issues and pull requests outside owner/name when the
// commit is pushed there (see the engine's commit reference check).
func (p *Provider) ForeignReferences(owner, name, message string) []string {
	return gitrefs.GitHub(p.ep.WebHost, owner, name, message)
}
