package github

import (
	"fmt"
	"net/url"
	"strings"
)

// endpoints are the URLs of one GitHub deployment.
type endpoints struct {
	API     string // REST base, with trailing slash
	Upload  string // uploads base, with trailing slash
	GraphQL string // GraphQL endpoint
	Web     string // web base (https://github.com), without trailing slash
	WebHost string // e.g. github.com, ghe.example.com, example.ghe.com
}

// deriveEndpoints computes all URLs from the configured API (and optional
// GraphQL) URL. Supported layouts:
//
//	github.com:            https://api.github.com/
//	ghe.com residency:     https://api.SUB.ghe.com/
//	GitHub Enterprise Srv: https://HOST/api/v3/
func deriveEndpoints(apiURL, graphqlURL string) (endpoints, error) {
	if apiURL == "" {
		apiURL = "https://api.github.com/"
	}
	u, err := url.Parse(apiURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return endpoints{}, fmt.Errorf("invalid GitHub API URL %q", apiURL)
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	e := endpoints{API: u.String()}
	host := u.Host
	switch {
	case strings.HasSuffix(u.Path, "/api/v3/"):
		// GitHub Enterprise Server.
		base := *u
		base.Path = strings.TrimSuffix(u.Path, "v3/")
		e.Upload = base.String() + "uploads/"
		e.GraphQL = base.String() + "graphql"
		web := *u
		web.Path = strings.TrimSuffix(u.Path, "api/v3/")
		e.Web = strings.TrimSuffix(web.String(), "/")
		e.WebHost = u.Hostname()
	case strings.HasPrefix(host, "api."):
		// github.com and ghe.com data residency.
		rest := strings.TrimPrefix(host, "api.")
		e.Upload = u.Scheme + "://uploads." + rest + "/"
		e.GraphQL = strings.TrimSuffix(e.API, "/") + "/graphql"
		e.Web = u.Scheme + "://" + rest
		e.WebHost = strings.Split(rest, ":")[0]
	default:
		// Unknown layout (proxies, test servers): everything on one origin.
		e.Upload = e.API
		e.GraphQL = strings.TrimSuffix(e.API, "/") + "/graphql"
		e.Web = strings.TrimSuffix(e.API, "/")
		e.WebHost = u.Hostname()
	}
	if graphqlURL != "" {
		e.GraphQL = graphqlURL
	}
	return e, nil
}

// authHosts returns hostnames that may receive credentials.
func (e endpoints) authHosts() map[string]bool {
	hosts := map[string]bool{}
	for _, raw := range []string{e.API, e.Upload, e.GraphQL, e.Web} {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			hosts[originKey(u)] = true
		}
	}
	return hosts
}

// originKey identifies scheme, host and port (defaulted) of u, so that
// credentials are never sent to another service on the same host name.
func originKey(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	port := u.Port()
	if port == "" {
		port = "443"
		if scheme == "http" {
			port = "80"
		}
	}
	return scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}
