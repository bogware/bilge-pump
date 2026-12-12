package engine

import (
	"net/url"
	"strings"

	"github.com/bogware/bilge-pump/internal/gitrefs"
)

// commitRefScanner returns the scanner for commit messages pushed to a git
// URL whose server acts on references in them: GitHub (github.com, ghe.com
// and the hosts of configured GitHub sources, such as GitHub Enterprise
// Server) and Azure Repos (dev.azure.com, visualstudio.com and the hosts of
// configured Azure DevOps sources). linksOff reports that commit mention
// linking is off on an Azure Repos target. It returns nil when nothing
// needs checking.
func (e *Engine) commitRefScanner(rawURL string, linksOff bool) func(string) []string {
	host, owner, name, ok := gitRemoteRepo(rawURL)
	if !ok {
		return nil
	}
	switch {
	case gitrefs.GitHubHost(host) || e.configuredHost(host, "github"):
		web := hostOnly(host)
		if web == "ssh.github.com" { // SSH over port 443
			web = "github.com"
		}
		return func(msg string) []string { return gitrefs.GitHub(web, owner, name, msg) }
	case gitrefs.AzureDevOpsHost(host) || e.configuredHost(host, "azuredevops"):
		if linksOff {
			return nil
		}
		return gitrefs.AzureDevOps
	}
	return nil
}

// configuredHost reports whether host serves a configured source of the
// given type (GitHub Enterprise Server, Azure DevOps Server).
func (e *Engine) configuredHost(host, typ string) bool {
	host = hostOnly(host)
	if e.cfg == nil || host == "" {
		return false
	}
	for _, s := range e.cfg.Sources {
		if s.Type != typ {
			continue
		}
		var raw string
		switch {
		case s.GitHub != nil:
			raw = s.GitHub.APIURL
		case s.AzureDevOps != nil:
			raw = s.AzureDevOps.URL
		}
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		h := hostOnly(u.Host)
		if h == host || strings.TrimPrefix(h, "api.") == host {
			return true
		}
	}
	return false
}

func hostOnly(h string) string {
	h, _, _ = strings.Cut(strings.ToLower(h), ":")
	return h
}
