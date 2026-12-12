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

// RedactURL removes credentials from a URL for messages.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = nil
	return u.String()
}
