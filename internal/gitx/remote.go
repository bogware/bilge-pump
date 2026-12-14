package gitx

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// remoteHost returns the lower-case host (with any non-default port) of a
// git remote: an http(s), ssh or git URL, or scp-like user@host:path.
// Local paths and file URLs have no host.
func remoteHost(remote string) string {
	if u, err := url.Parse(remote); err == nil && u.Scheme != "" && u.Host != "" {
		return normalizeHost(u.Scheme, u.Host)
	}
	if h, ok := scpHost(remote); ok {
		return strings.ToLower(h)
	}
	return ""
}

func normalizeHost(scheme, host string) string {
	host = strings.ToLower(host)
	switch {
	case scheme == "https" && strings.HasSuffix(host, ":443"):
		host = strings.TrimSuffix(host, ":443")
	case scheme == "http" && strings.HasSuffix(host, ":80"):
		host = strings.TrimSuffix(host, ":80")
	}
	return host
}

// scpHost parses the host of an scp-like remote (user@host:path).
func scpHost(remote string) (string, bool) {
	if strings.Contains(remote, "://") {
		return "", false
	}
	before, _, ok := strings.Cut(remote, ":")
	if !ok || strings.ContainsAny(before, `/\`) || len(before) == 1 {
		// No colon, a path, or a Windows drive letter.
		return "", false
	}
	if _, h, ok := strings.Cut(before, "@"); ok {
		before = h
	}
	return before, before != ""
}

func sameHost(a, b string) bool {
	return a != "" && strings.EqualFold(a, b)
}

// promptURL extracts the URL from a git credential prompt such as
// "Password for 'https://user@host': ".
func promptURL(prompt string) string {
	i := strings.IndexByte(prompt, '\'')
	j := strings.LastIndexByte(prompt, '\'')
	if i < 0 || j <= i {
		return ""
	}
	u := prompt[i+1 : j]
	if !strings.Contains(u, "://") {
		return ""
	}
	return u
}

// httpOrigin returns "scheme://host/" of an http(s) remote, for
// URL-scoped git configuration (http.<url>.*).
func httpOrigin(remote string) (string, error) {
	u, err := url.Parse(remote)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%q is not an http(s) URL", redactedRemote(remote))
	}
	return u.Scheme + "://" + u.Host + "/", nil
}

func redactedRemote(remote string) string {
	if u, err := url.Parse(remote); err == nil && u.User != nil {
		u.User = nil
		return u.String()
	}
	return remote
}

// lfsEndpointConfig pins git-lfs to the endpoint it would derive from the
// remote URL itself. Without it, a .lfsconfig committed to the repository
// (lfs.url, lfs.pushurl) would send LFS traffic and credentials to any
// server; configuration passed by bilge-pump takes precedence over .lfsconfig.
func lfsEndpointConfig(remote string) [][2]string {
	ep := lfsEndpoint(remote)
	return [][2]string{{"lfs.url", ep}, {"lfs.pushurl", ep}}
}

// lfsEndpoint mirrors git-lfs' default endpoint for a remote: for http(s)
// "<url>.git/info/lfs" (or "<url>/info/lfs" when it already ends in .git);
// ssh remotes keep their URL, so git-lfs authenticates over ssh; local paths
// become file URLs.
func lfsEndpoint(remote string) string {
	u, err := url.Parse(remote)
	switch {
	case err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "":
		u.RawQuery, u.Fragment = "", ""
		p := strings.TrimRight(u.Path, "/")
		if strings.HasSuffix(p, ".git") {
			p += "/info/lfs"
		} else {
			p += ".git/info/lfs"
		}
		u.Path, u.RawPath = p, ""
		return u.String()
	case err == nil && u.Scheme != "" && len(u.Scheme) > 1:
		// ssh://, file:// and other transports.
		return remote
	}
	if _, ok := scpHost(remote); ok {
		return remote
	}
	abs, err := filepath.Abs(remote)
	if err != nil {
		abs = remote
	}
	abs = filepath.ToSlash(abs)
	if !strings.HasPrefix(abs, "/") {
		abs = "/" + abs
	}
	return "file://" + abs
}
