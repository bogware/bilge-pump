package guard

import (
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

var scpLike = regexp.MustCompile(`^(?:[^@/]+@)?([^:/]+):(.+)$`)

// NormalizeURL reduces a git URL to a comparable form "host/path": scheme,
// credentials, default ports, a trailing ".git" and "/" are dropped and the
// result is lowercased. Azure DevOps HTTPS, legacy visualstudio.com and SSH
// URLs map to the same form. Local paths become "file:" + absolute path.
// It returns "" for an empty input.
func NormalizeURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	var host, path string
	switch {
	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil {
			return strings.ToLower(s)
		}
		if u.Scheme == "file" {
			return "file:" + normPath(u.Path)
		}
		host = u.Hostname()
		if p := u.Port(); p != "" && p != "443" && p != "80" && p != "22" {
			host += ":" + p
		}
		path = u.Path
		if up, err := url.PathUnescape(path); err == nil {
			path = up
		}
	case scpLike.MatchString(s) && !isWindowsPath(s):
		m := scpLike.FindStringSubmatch(s)
		host, path = m[1], m[2]
		if up, err := url.PathUnescape(path); err == nil {
			path = up
		}
	default:
		return "file:" + normPath(s)
	}
	host = strings.ToLower(host)
	path = strings.ToLower(strings.Trim(path, "/"))
	path = strings.TrimSuffix(path, ".git")
	path = strings.TrimSuffix(path, "/")

	// Azure DevOps variants → dev.azure.com/<org>/<project>/_git/<repo>.
	switch {
	case host == "ssh.dev.azure.com" || host == "vs-ssh.visualstudio.com":
		// v3/<org>/<project>/<repo>
		parts := strings.Split(strings.TrimPrefix(path, "v3/"), "/")
		if len(parts) == 3 {
			return "dev.azure.com/" + parts[0] + "/" + parts[1] + "/_git/" + parts[2]
		}
	case strings.HasSuffix(host, ".visualstudio.com"):
		org := strings.TrimSuffix(host, ".visualstudio.com")
		path = strings.TrimPrefix(path, "defaultcollection/")
		return "dev.azure.com/" + org + "/" + path
	case strings.HasSuffix(host, ".vs-ssh.visualstudio.com"):
		org := strings.TrimSuffix(host, ".vs-ssh.visualstudio.com")
		parts := strings.Split(strings.TrimPrefix(path, "v3/"), "/")
		if len(parts) == 3 {
			return "dev.azure.com/" + parts[0] + "/" + parts[1] + "/_git/" + parts[2]
		}
		return "dev.azure.com/" + org + "/" + path
	}
	return host + "/" + path
}

func isWindowsPath(s string) bool {
	return len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z'))
}

func normPath(p string) string {
	if isWindowsPath(strings.TrimPrefix(p, "/")) {
		p = strings.TrimPrefix(p, "/")
	}
	if abs, err := filepath.Abs(filepath.FromSlash(p)); err == nil {
		p = abs
	}
	p = strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
	p = strings.TrimSuffix(strings.TrimSuffix(p, "/"), ".git")
	return p
}

// URLResources returns the provider resources a git URL may name, so that a
// remote known only by URL is checked against protected organizations,
// projects and repositories: "host/<owner>/<repo>" may be a GitHub
// repository, and ".../<org>/<project>/_git/<repo>" an Azure DevOps one.
// Candidates are only ever used to refuse, never to allow, so a URL of some
// other server that merely looks alike can only be over-protected.
func URLResources(raw string) []Resource {
	n := NormalizeURL(raw)
	if n == "" || strings.HasPrefix(n, "file:") {
		return nil
	}
	host, path, ok := strings.Cut(n, "/")
	if !ok || host == "" {
		return nil
	}
	if i := strings.Index("/"+path+"/", "/_git/"); i >= 0 {
		before := strings.Split(strings.Trim(path[:max(i-1, 0)], "/"), "/")
		repo := strings.Trim(path[i+len("_git/"):], "/")
		repo = strings.TrimSuffix(strings.TrimSuffix(repo, ".wiki"), ".git")
		if repo == "" || strings.Contains(repo, "/") || len(before) == 0 || before[0] == "" {
			return nil
		}
		org, project := before[0], repo // <org>/_git/<repo>: the project shares the repository's name
		if len(before) >= 2 {
			org, project = before[len(before)-2], before[len(before)-1]
		}
		return []Resource{{Provider: "azuredevops", Host: host, Kind: KindRepo, Owner: org + "/" + project, Name: repo}}
	}
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil
	}
	name := strings.TrimSuffix(parts[1], ".wiki")
	return []Resource{{Provider: "github", Host: host, Kind: KindRepo, Owner: parts[0], Name: name}}
}

// RedactURL removes credentials from a URL for messages.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}
