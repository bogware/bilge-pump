package engine

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
)

// GuardEntries lists the write-guard ledger: resources bilge owns and
// protected backup sources.
func (e *Engine) GuardEntries() []guard.Entry { return e.ledger.Entries() }

// GuardAdopt hands an existing resource to bilge as a dedicated restore
// target (e.g. an empty sandbox organization). It is refused for anything a
// configured source covers or that was ever backed up. Adopted resources can
// be written to but are never deleted by bilge.
func (e *Engine) GuardAdopt(spec, note string) (guard.Resource, error) {
	r, err := guard.ParseSpec(spec)
	if err != nil {
		return r, err
	}
	if src, ok := e.configuredSource(r); ok {
		return r, fmt.Errorf("%w: adopting %s refused: it is covered by source %q", guard.ErrDenied, r, src)
	}
	return r, e.ledger.Adopt(r, note)
}

// GuardForget removes a resource from the owned set (protected entries are
// never removed).
func (e *Engine) GuardForget(spec string) (guard.Resource, error) {
	r, err := guard.ParseSpec(spec)
	if err != nil {
		return r, err
	}
	return r, e.ledger.Forget(r)
}

// GuardProtect records a resource as protected even before it is backed up.
func (e *Engine) GuardProtect(spec string) (guard.Resource, error) {
	r, err := guard.ParseSpec(spec)
	if err != nil {
		return r, err
	}
	return r, e.ledger.Protect("manual", r)
}

// configuredSource reports whether a configured source covers r (its
// organizations, users, projects or explicit repositories), so it is an
// input even before the first backup recorded it.
func (e *Engine) configuredSource(r guard.Resource) (string, bool) {
	owner, name := r.Owner, r.Name
	for _, s := range e.cfg.Sources {
		switch {
		case s.GitHub != nil && r.Provider == "github":
			if !sameHost(r.Host, githubHost(s.GitHub.APIURL)) {
				continue
			}
			for _, o := range append(append([]string{}, s.GitHub.Organizations...), s.GitHub.Users...) {
				if strings.EqualFold(o, owner) {
					return s.Name, true
				}
			}
			for _, full := range s.GitHub.Repositories {
				o, n, _ := strings.Cut(full, "/")
				if strings.EqualFold(o, owner) && (r.Kind == guard.KindOrg || strings.EqualFold(n, name)) {
					return s.Name, true
				}
			}
		case s.AzureDevOps != nil && r.Provider == "azuredevops":
			org, project := owner, name
			if r.Kind == guard.KindRepo {
				org, project, _ = strings.Cut(owner, "/")
			}
			for _, o := range s.AzureDevOps.Organizations {
				if !strings.EqualFold(lastSegment(o), org) {
					continue
				}
				if len(s.AzureDevOps.Projects) == 0 {
					return s.Name, true
				}
				for _, p := range s.AzureDevOps.Projects {
					if strings.EqualFold(lastSegment(p), project) {
						return s.Name, true
					}
				}
			}
			for _, full := range s.AzureDevOps.Repositories {
				if r.Kind == guard.KindRepo && strings.EqualFold(full, owner+"/"+name) {
					return s.Name, true
				}
			}
		case s.PlainGit != nil && r.Kind == guard.KindRemote:
			for _, repo := range s.PlainGit.Repositories {
				for _, u := range r.URLs {
					if guard.NormalizeURL(u) == guard.NormalizeURL(repo.URL) {
						return s.Name, true
					}
				}
			}
		}
	}
	return "", false
}

func githubHost(apiURL string) string {
	if apiURL == "" {
		return "github.com"
	}
	u, err := url.Parse(apiURL)
	if err != nil {
		return apiURL
	}
	return strings.TrimPrefix(u.Hostname(), "api.")
}

func sameHost(a, b string) bool { return strings.EqualFold(a, b) }

func lastSegment(s string) string {
	s = strings.TrimRight(s, "/")
	if i := strings.LastIndex(s, "/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// configuredScopes returns what configured sources cover (organizations,
// users, projects, explicit repositories and plain git URLs). They are
// inputs even before a backup has recorded them.
func (e *Engine) configuredScopes() []guard.Resource {
	var rs []guard.Resource
	for _, s := range e.cfg.Sources {
		switch {
		case s.GitHub != nil:
			host := githubHost(s.GitHub.APIURL)
			for _, o := range append(append([]string{}, s.GitHub.Organizations...), s.GitHub.Users...) {
				rs = append(rs, guard.Resource{Provider: "github", Host: host, Kind: guard.KindOrg, Owner: o})
			}
			for _, full := range s.GitHub.Repositories {
				if o, n, ok := strings.Cut(full, "/"); ok {
					rs = append(rs, guard.Resource{Provider: "github", Host: host, Kind: guard.KindRepo, Owner: o, Name: n})
				}
			}
		case s.AzureDevOps != nil:
			host := adoHost(s.AzureDevOps.URL)
			// Every listed organization is backed up whole (all its
			// projects); listed projects only themselves.
			for _, o := range s.AzureDevOps.Organizations {
				rs = append(rs, guard.Resource{Provider: "azuredevops", Host: host, Kind: guard.KindOrg, Owner: lastSegment(o)})
			}
			for _, p := range s.AzureDevOps.Projects {
				if org, project, ok := strings.Cut(strings.Trim(p, "/"), "/"); ok {
					rs = append(rs, guard.Resource{Provider: "azuredevops", Host: host, Kind: guard.KindProject, Owner: lastSegment(org), Name: project})
				}
			}
			for _, r := range s.AzureDevOps.Repositories {
				if parts := strings.SplitN(strings.Trim(r, "/"), "/", 3); len(parts) == 3 {
					rs = append(rs, guard.Resource{Provider: "azuredevops", Host: host, Kind: guard.KindRepo, Owner: lastSegment(parts[0]) + "/" + parts[1], Name: parts[2]})
				}
			}
		case s.PlainGit != nil:
			for _, r := range s.PlainGit.Repositories {
				rs = append(rs, guard.Resource{Provider: "git", Kind: guard.KindRemote, URLs: []string{r.URL}})
			}
		}
	}
	return rs
}

func adoHost(raw string) string {
	if raw == "" {
		return "dev.azure.com"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "dev.azure.com"
	}
	return strings.ToLower(u.Hostname())
}

// unitScopes returns the resources a backed-up unit makes inputs: the unit,
// and for a GitHub source that backs up whole enterprises, the organization
// it sits in (enterprise organizations are discovered, not configured, so
// configuredScopes cannot name them).
func (e *Engine) unitScopes(u model.Unit) []guard.Resource {
	rs := []guard.Resource{guard.FromUnit(u)}
	if u.Type == model.UnitOrg || u.Owner == "" || e.cfg == nil {
		return rs
	}
	for _, s := range e.cfg.Sources {
		if s.Name == u.Source && s.GitHub != nil && len(s.GitHub.Enterprises) > 0 {
			rs = append(rs, guard.FromUnit(model.Unit{Type: model.UnitOrg, Provider: u.Provider, Host: u.Host, Owner: u.Owner}))
			break
		}
	}
	return rs
}
