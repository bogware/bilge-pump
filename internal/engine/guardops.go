package engine

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
)

// GuardEntries lists the write-guard ledger: resources bilge-pump owns and
// protected backup sources.
func (e *Engine) GuardEntries() []guard.Entry { return e.ledger.Entries() }

// GuardAdopt hands an existing resource to bilge-pump as a dedicated restore
// target (e.g. an empty sandbox organization). It is refused for anything a
// configured source covers or that was ever backed up. Adopted resources can
// be written to but are never deleted by bilge-pump.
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

// guardHostWarnings flags restore-only sources whose host no backup source
// of the same provider uses. The write guard knows sources by provider and
// host: if that host is the same server under another name (a proxy, a
// second hostname), what the backup sources cover would not be recognized
// as protected through it.
func (e *Engine) guardHostWarnings() []string {
	host := func(s config.Source) (string, string) {
		switch {
		case s.GitHub != nil:
			return "github", githubHost(s.GitHub.APIURL)
		case s.AzureDevOps != nil:
			return "azuredevops", adoHost(s.AzureDevOps.URL)
		}
		return "", ""
	}
	backup := map[string]bool{}
	for _, s := range e.cfg.Sources {
		if p, h := host(s); p != "" && !s.RestoreOnly {
			backup[p+"|"+strings.ToLower(h)] = true
		}
	}
	var out []string
	for _, s := range e.cfg.Sources {
		p, h := host(s)
		if p == "" || !s.RestoreOnly || backup[p+"|"+strings.ToLower(h)] {
			continue
		}
		hasBackup := false
		for k := range backup {
			if strings.HasPrefix(k, p+"|") {
				hasBackup = true
			}
		}
		if hasBackup {
			out = append(out, fmt.Sprintf("restore-only source %s reaches %s, which no backup source uses; if it is the same server as a backup source under another name, the write guard cannot recognize that source's organizations there; use the same API URL as the backup source", s.Name, h))
		}
	}
	slices.Sort(out)
	return out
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
// and for a GitHub source whose accounts are discovered rather than
// configured (whole enterprises, the token's own account, or gists), the
// organization or user account it sits in: configuredScopes cannot name
// them, and a fresh disaster-recovery host has not discovered them.
func (e *Engine) unitScopes(u model.Unit) []guard.Resource {
	rs := []guard.Resource{guard.FromUnit(u)}
	if u.Type == model.UnitOrg || u.Owner == "" || e.cfg == nil {
		return rs
	}
	for _, s := range e.cfg.Sources {
		if s.Name == u.Source && s.GitHub != nil && (len(s.GitHub.Enterprises) > 0 || s.GitHub.AuthenticatedUser || s.GitHub.Gists) {
			rs = append(rs, guard.FromUnit(model.Unit{Type: model.UnitOrg, Provider: u.Provider, Host: u.Host, Owner: u.Owner}))
			break
		}
	}
	return rs
}
