// Package gitrefs finds references that a git hosting server resolves to
// issues, pull requests or work items, so restores can avoid writing into
// the repositories (and work items) those references point at.
package gitrefs

import (
	"regexp"
	"strings"
)

// GitHub turns references to issues and pull requests into links, and a
// reference to another repository adds a "mentioned this" event to that
// issue's timeline (pushed commits add "referenced this issue", and with a
// closing keyword such as "fixes" can close it). Restored text and history
// often reference the repository they came from, so a restore would write
// into the very source it must leave alone.
var (
	// repoRefRE matches owner/repo#123.
	repoRefRE = regexp.MustCompile(`(^|[^A-Za-z0-9_./@#-])([A-Za-z0-9][A-Za-z0-9-]{0,38})/([A-Za-z0-9_.-]{1,100})#([0-9]+)`)
	// urlRefRE matches https://host/owner/repo/issues/123 (and pull,
	// discussions).
	urlRefRE = regexp.MustCompile(`(?i)(https?://)([A-Za-z0-9.-]+(?::[0-9]+)?)/([A-Za-z0-9][A-Za-z0-9-]{0,38})/([A-Za-z0-9_.-]{1,100})/(issues|pull|discussions)/([0-9]+)`)
)

func sameRepo(owner, name, o, r string) bool {
	return strings.EqualFold(o, owner) && strings.EqualFold(strings.TrimSuffix(r, ".git"), name)
}

func sameHost(host, h string) bool {
	h, _, _ = strings.Cut(strings.ToLower(h), ":") // WebHost carries no port
	host = strings.ToLower(host)
	return h == host || h == "www."+host
}

// GitHub returns the issue and pull request references in text that
// GitHub at host resolves to a repository other than owner/name, in
// order of appearance without duplicates.
func GitHub(host, owner, name, text string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		if k := strings.ToLower(s); !seen[k] { // names are case-insensitive
			seen[k] = true
			out = append(out, s)
		}
	}
	for _, m := range repoRefRE.FindAllStringSubmatch(text, -1) {
		if !sameRepo(owner, name, m[2], m[3]) {
			add(m[2] + "/" + m[3] + "#" + m[4])
		}
	}
	for _, m := range urlRefRE.FindAllStringSubmatch(text, -1) {
		if sameHost(host, m[2]) && !sameRepo(owner, name, m[3], m[4]) {
			add(m[3] + "/" + m[4] + "#" + m[6])
		}
	}
	return out
}

// NeutralizeGitHub keeps references to other repositories readable but
// stops GitHub from resolving them: a word joiner (U+2060) after the "#" of
// owner/repo#123, and after the scheme of issue and pull request URLs on
// host. References within owner/name are left alone.
func NeutralizeGitHub(host, owner, name, text string) string {
	text = repoRefRE.ReplaceAllStringFunc(text, func(s string) string {
		m := repoRefRE.FindStringSubmatch(s)
		if sameRepo(owner, name, m[2], m[3]) {
			return s
		}
		return m[1] + m[2] + "/" + m[3] + "#\u2060" + m[4]
	})
	return urlRefRE.ReplaceAllStringFunc(text, func(s string) string {
		m := urlRefRE.FindStringSubmatch(s)
		if !sameHost(host, m[2]) || sameRepo(owner, name, m[3], m[4]) {
			return s
		}
		return m[1] + "\u2060" + s[len(m[1]):]
	})
}

// GitHubHost reports whether host is GitHub.com or a GitHub Enterprise
// Cloud data residency host (<subdomain>.ghe.com), whose servers resolve
// references in pushed commits.
func GitHubHost(host string) bool {
	host, _, _ = strings.Cut(strings.ToLower(host), ":")
	return host == "github.com" || host == "www.github.com" || host == "ssh.github.com" || strings.HasSuffix(host, ".ghe.com")
}

// adoMentionRE matches the work item mentions Azure Repos acts on in commit
// messages: "#" and a number, at the start or after a space or punctuation.
var adoMentionRE = regexp.MustCompile(`(?:^|[\s(\[{,;:!?])#(\d+)\b`)

// AzureDevOps lists the work item mentions ("#12") in a commit message.
// Azure Repos links each to the work item with that number in the
// organization the commit is pushed to, and resolves it on keywords such as
// "fixes", so every mention points outside a restored copy.
func AzureDevOps(message string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range adoMentionRE.FindAllStringSubmatch(message, -1) {
		id := strings.TrimLeft(m[1], "0")
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, "#"+id)
	}
	return out
}

// AzureDevOpsHost reports whether host serves Azure Repos: dev.azure.com,
// its SSH host, and the older *.visualstudio.com hosts.
func AzureDevOpsHost(host string) bool {
	host, _, _ = strings.Cut(strings.ToLower(host), ":")
	return host == "dev.azure.com" || host == "ssh.dev.azure.com" || strings.HasSuffix(host, ".visualstudio.com")
}
