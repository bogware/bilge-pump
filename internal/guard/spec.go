package guard

import (
	"fmt"
	"strings"
)

// ParseSpec parses an operator-supplied resource reference:
//
//	github:OWNER                 organization or user account
//	github:OWNER/REPO            repository
//	github@HOST:OWNER[/REPO]     on GitHub Enterprise Server / ghe.com
//	gist:ID                      GitHub gist (github@HOST:… not needed)
//	azuredevops:ORG/PROJECT      project
//	azuredevops:ORG/PROJECT/REPO repository
//	azuredevops@HOST:…           Azure DevOps Server
//	git:URL  (or a bare URL)     any git remote
func ParseSpec(spec string) (Resource, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return Resource{}, fmt.Errorf("empty resource reference")
	}
	if strings.HasPrefix(spec, "git:") {
		return remote(strings.TrimPrefix(spec, "git:"))
	}
	if strings.Contains(spec, "://") || strings.HasPrefix(spec, "git@") {
		return remote(spec)
	}
	head, rest, ok := strings.Cut(spec, ":")
	if !ok || rest == "" {
		return Resource{}, fmt.Errorf("resource reference %q: expected PROVIDER:PATH, e.g. github:example-org/widgets", spec)
	}
	prov, host, _ := strings.Cut(head, "@")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	for _, p := range parts {
		if p == "" {
			return Resource{}, fmt.Errorf("resource reference %q has an empty path segment", spec)
		}
	}
	switch strings.ToLower(prov) {
	case "github":
		if host == "" {
			host = "github.com"
		}
		r := Resource{Provider: "github", Host: strings.ToLower(host)}
		switch len(parts) {
		case 1:
			r.Kind, r.Owner = KindOrg, parts[0]
		case 2:
			r.Kind, r.Owner, r.Name = KindRepo, parts[0], parts[1]
		default:
			return Resource{}, fmt.Errorf("resource reference %q: use github:OWNER or github:OWNER/REPO", spec)
		}
		return r, nil
	case "gist":
		if len(parts) != 1 {
			return Resource{}, fmt.Errorf("resource reference %q: use gist:ID", spec)
		}
		if host == "" {
			host = "github.com"
		}
		return Resource{Provider: "github", Host: strings.ToLower(host), Kind: KindGist, ID: parts[0]}, nil
	case "azuredevops", "ado":
		if host == "" {
			host = "dev.azure.com"
		}
		r := Resource{Provider: "azuredevops", Host: strings.ToLower(host)}
		switch len(parts) {
		case 2:
			r.Kind, r.Owner, r.Name = KindProject, parts[0], parts[1]
		case 3:
			r.Kind, r.Owner, r.Name = KindRepo, parts[0]+"/"+parts[1], parts[2]
		default:
			return Resource{}, fmt.Errorf("resource reference %q: use azuredevops:ORG/PROJECT or azuredevops:ORG/PROJECT/REPO (organizations cannot be adopted)", spec)
		}
		return r, nil
	}
	return Resource{}, fmt.Errorf("resource reference %q: unknown provider %q (github, gist, azuredevops, git)", spec, prov)
}

func remote(u string) (Resource, error) {
	if NormalizeURL(u) == "" {
		return Resource{}, fmt.Errorf("empty git URL")
	}
	return Resource{Provider: "git", Kind: KindRemote, URLs: []string{u}}, nil
}
