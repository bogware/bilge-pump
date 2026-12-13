package github

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
)

// Limits on request bodies the classifier inspects.
const (
	maxCreateBody  = 1 << 20  // POST /orgs/{o}/repos, /user/repos
	maxGraphQLBody = 32 << 20 // GraphQL documents with large restored bodies
)

// classifier maps GitHub API requests to guard verdicts (see
// internal/guard). Every mutating request must identify the resource it
// changes; anything it cannot identify is refused by the guard.
type classifier struct {
	host   string // resource host: endpoints.WebHost, lowercased
	api    *url.URL
	upload *url.URL
	gql    *url.URL
	web    *url.URL
}

func newClassifier(ep endpoints) (*classifier, error) {
	c := &classifier{host: strings.ToLower(ep.WebHost)}
	for _, x := range []struct {
		dst **url.URL
		raw string
	}{{&c.api, ep.API}, {&c.upload, ep.Upload}, {&c.gql, ep.GraphQL}, {&c.web, ep.Web}} {
		u, err := url.Parse(x.raw)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("github: invalid endpoint URL %q", x.raw)
		}
		*x.dst = u
	}
	return c, nil
}

func (c *classifier) resource(kind guard.Kind, owner, name, id string) guard.Resource {
	return guard.Resource{Provider: Kind, Host: c.host, Kind: kind, Owner: owner, Name: name, ID: id}
}

// classify implements guard.Classifier for the API clients.
func (c *classifier) classify(req *http.Request) (guard.Request, error) {
	if !guard.IsMutatingMethod(req.Method) {
		return guard.Request{}, nil
	}
	if c.isGraphQL(req.URL) {
		return c.classifyGraphQL(req)
	}
	segs, ok, err := matchBase(req.URL, c.api)
	if err == nil && !ok {
		segs, ok, err = matchBase(req.URL, c.upload)
	}
	if err != nil {
		return guard.Request{}, err
	}
	if !ok {
		// Not a GitHub API URL of this deployment.
		return guard.Request{Mutating: true}, nil
	}
	return c.classifyREST(req, segs)
}

func (c *classifier) classifyREST(req *http.Request, segs []string) (guard.Request, error) {
	n := len(segs)
	post := req.Method == http.MethodPost
	switch {
	case n >= 3 && segs[0] == "repos":
		r := c.resource(guard.KindRepo, segs[1], segs[2], "")
		// DELETE /repos/{owner}/{repo} deletes the repository itself.
		return guard.Request{Mutating: true, Target: &r, Delete: n == 3 && req.Method == http.MethodDelete}, nil
	case n == 3 && post && segs[0] == "orgs" && segs[2] == "repos":
		name, err := bodyName(req)
		if err != nil {
			return guard.Request{}, err
		}
		r := c.resource(guard.KindRepo, segs[1], name, "")
		return guard.Request{Mutating: true, Create: &r}, nil
	case n >= 2 && segs[0] == "orgs":
		r := c.resource(guard.KindOrg, segs[1], "", "")
		return guard.Request{Mutating: true, Target: &r}, nil
	case n == 2 && post && segs[0] == "user" && segs[1] == "repos":
		name, err := bodyName(req)
		if err != nil {
			return guard.Request{}, err
		}
		// The owner is the authenticated user: the guard takes it from the
		// declared scope.
		r := c.resource(guard.KindRepo, "", name, "")
		return guard.Request{Mutating: true, Create: &r}, nil
	case n == 1 && post && segs[0] == "gists":
		r := c.resource(guard.KindGist, "", "", "")
		return guard.Request{Mutating: true, Create: &r}, nil
	case n >= 2 && segs[0] == "gists":
		r := c.resource(guard.KindGist, "", "", segs[1])
		// DELETE /gists/{id} deletes the gist itself.
		return guard.Request{Mutating: true, Target: &r, Delete: n == 2 && req.Method == http.MethodDelete}, nil
	}
	return guard.Request{Mutating: true}, nil
}

// classifyAuth implements guard.Classifier for the authentication helpers
// (GitHub App JWT client, installation token exchange, OAuth device flow):
// the token endpoints are not changes to any resource; every other mutating
// request is refused.
func (c *classifier) classifyAuth(req *http.Request) (guard.Request, error) {
	if !guard.IsMutatingMethod(req.Method) {
		return guard.Request{}, nil
	}
	if req.Method == http.MethodPost {
		if segs, ok, err := matchBase(req.URL, c.api); err == nil && ok &&
			len(segs) == 4 && segs[0] == "app" && segs[1] == "installations" && isDigits(segs[2]) && segs[3] == "access_tokens" {
			return guard.Request{}, nil
		}
		if segs, ok, err := matchBase(req.URL, c.web); err == nil && ok {
			p := strings.Join(segs, "/")
			if p == "login/device/code" || p == "login/oauth/access_token" {
				return guard.Request{}, nil
			}
		}
	}
	return guard.Request{}, errors.New("the GitHub authentication client may only call the installation token and device login endpoints")
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (c *classifier) isGraphQL(u *url.URL) bool {
	return originKey(u) == originKey(c.gql) &&
		strings.TrimSuffix(u.EscapedPath(), "/") == strings.TrimSuffix(c.gql.EscapedPath(), "/")
}

// matchBase reports whether u is under base (same origin, path prefix) and
// returns the remaining path segments, unescaped. Paths that could be
// normalized by a server into another resource are refused.
func matchBase(u, base *url.URL) ([]string, bool, error) {
	if originKey(u) != originKey(base) {
		return nil, false, nil
	}
	prefix := base.EscapedPath()
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	p := u.EscapedPath()
	if !strings.HasPrefix(p, prefix) {
		return nil, false, nil
	}
	rest := strings.TrimSuffix(strings.TrimPrefix(p, prefix), "/")
	if rest == "" {
		return nil, true, nil
	}
	raw := strings.Split(rest, "/")
	segs := make([]string, len(raw))
	for i, s := range raw {
		v, err := url.PathUnescape(s)
		if err != nil {
			return nil, false, fmt.Errorf("invalid request path: %w", err)
		}
		if v == "" || v == "." || v == ".." || strings.ContainsAny(v, "/\\") && i < 3 {
			return nil, false, fmt.Errorf("ambiguous request path %q", u.EscapedPath())
		}
		segs[i] = v
	}
	return segs, true, nil
}

// bodyName reads the "name" field of a JSON request body.
func bodyName(req *http.Request) (string, error) {
	b, err := guard.PeekBody(req, maxCreateBody)
	if err != nil {
		return "", fmt.Errorf("inspecting request body: %w", err)
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(b, &body); err != nil || strings.TrimSpace(body.Name) == "" {
		return "", errors.New("the name of the repository to create is missing from the request")
	}
	return body.Name, nil
}

// classifyGraphQL decides whether a GraphQL request reads or writes. Any
// mutation makes the request mutating (its target is the declared scope);
// subscriptions and documents that cannot be parsed are refused.
func (c *classifier) classifyGraphQL(req *http.Request) (guard.Request, error) {
	b, err := guard.PeekBody(req, maxGraphQLBody)
	if err != nil {
		return guard.Request{}, fmt.Errorf("inspecting GraphQL request: %w", err)
	}
	q, err := graphqlQueryField(b)
	if err != nil {
		return guard.Request{}, err
	}
	op, err := graphqlOperation(q)
	if err != nil {
		return guard.Request{}, err
	}
	if op == "mutation" {
		return guard.Request{Mutating: true, UseScope: true, Op: "GraphQL mutation"}, nil
	}
	return guard.Request{}, nil
}

// graphqlQueryField extracts "query" from a GraphQL request body. Batched
// requests, a missing query and duplicate "query" keys (which parsers may
// resolve differently) are refused.
func graphqlQueryField(b []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return "", errors.New("GraphQL request body is not a JSON object")
	}
	var query *string
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return "", fmt.Errorf("invalid GraphQL request body: %w", err)
		}
		key, _ := kt.(string)
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return "", fmt.Errorf("invalid GraphQL request body: %w", err)
		}
		if key != "query" {
			continue
		}
		if query != nil {
			return "", errors.New("GraphQL request body has more than one query")
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", errors.New("GraphQL query is not a string")
		}
		query = &s
	}
	if _, err := dec.Token(); err != nil {
		return "", fmt.Errorf("invalid GraphQL request body: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", errors.New("unexpected data after the GraphQL request body")
	}
	if query == nil {
		return "", errors.New("GraphQL request body has no query")
	}
	return *query, nil
}

// graphqlOperation returns "query" or "mutation" for a GraphQL document.
// Every definition is examined (a document may hold several operations and
// select one with operationName): any mutation makes the document a
// mutation. Subscriptions, type system definitions and anything that does
// not lex are errors.
func graphqlOperation(doc string) (string, error) {
	l := &gqlLexer{s: doc}
	ops, mutation := 0, false
	for {
		t, err := l.next()
		if err != nil {
			return "", err
		}
		switch {
		case t.kind == gqlEOF:
			if ops == 0 {
				return "", errors.New("GraphQL document has no operation")
			}
			if mutation {
				return "mutation", nil
			}
			return "query", nil
		case t.kind == gqlPunct && t.text == "{":
			// Anonymous query shorthand.
			ops++
			if err := l.skipBlock(); err != nil {
				return "", err
			}
		case t.kind == gqlName && (t.text == "query" || t.text == "mutation"):
			ops++
			mutation = mutation || t.text == "mutation"
			if err := l.skipDefinition(); err != nil {
				return "", err
			}
		case t.kind == gqlName && t.text == "fragment":
			if err := l.skipDefinition(); err != nil {
				return "", err
			}
		case t.kind == gqlName && t.text == "subscription":
			return "", errors.New("GraphQL subscriptions are not allowed")
		default:
			return "", fmt.Errorf("unexpected %q in GraphQL document", t.text)
		}
	}
}

type gqlKind int

const (
	gqlEOF gqlKind = iota
	gqlPunct
	gqlName
	gqlString
	gqlNumber
)

type gqlToken struct {
	kind gqlKind
	text string
}

// gqlLexer is a minimal GraphQL tokenizer: enough to find definition
// boundaries without being fooled by comments or strings.
type gqlLexer struct {
	s string
	i int
}

func (l *gqlLexer) skipIgnored() {
	for l.i < len(l.s) {
		switch c := l.s[l.i]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',':
			l.i++
		case c == '#':
			for l.i < len(l.s) && l.s[l.i] != '\n' && l.s[l.i] != '\r' {
				l.i++
			}
		case strings.HasPrefix(l.s[l.i:], "\uFEFF"):
			l.i += len("\uFEFF")
		default:
			return
		}
	}
}

func isNameStart(c byte) bool {
	return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func isNameChar(c byte) bool { return isNameStart(c) || (c >= '0' && c <= '9') }

func (l *gqlLexer) next() (gqlToken, error) {
	l.skipIgnored()
	if l.i >= len(l.s) {
		return gqlToken{kind: gqlEOF}, nil
	}
	start := l.i
	c := l.s[l.i]
	switch {
	case strings.IndexByte("!$&()=:@[]{}|", c) >= 0:
		l.i++
		return gqlToken{gqlPunct, string(c)}, nil
	case c == '.':
		if !strings.HasPrefix(l.s[l.i:], "...") {
			return gqlToken{}, errors.New("invalid '.' in GraphQL document")
		}
		l.i += 3
		return gqlToken{gqlPunct, "..."}, nil
	case isNameStart(c):
		for l.i < len(l.s) && isNameChar(l.s[l.i]) {
			l.i++
		}
		return gqlToken{gqlName, l.s[start:l.i]}, nil
	case c == '-' || (c >= '0' && c <= '9'):
		l.i++
		for l.i < len(l.s) && (isNameChar(l.s[l.i]) || l.s[l.i] == '.' || l.s[l.i] == '+' || l.s[l.i] == '-') {
			l.i++
		}
		return gqlToken{gqlNumber, l.s[start:l.i]}, nil
	case strings.HasPrefix(l.s[l.i:], `"""`):
		l.i += 3
		for l.i < len(l.s) {
			switch {
			case strings.HasPrefix(l.s[l.i:], `\"""`):
				l.i += 4
			case strings.HasPrefix(l.s[l.i:], `"""`):
				l.i += 3
				return gqlToken{gqlString, l.s[start:l.i]}, nil
			default:
				l.i++
			}
		}
		return gqlToken{}, errors.New("unterminated block string in GraphQL document")
	case c == '"':
		l.i++
		for l.i < len(l.s) {
			switch l.s[l.i] {
			case '\\':
				l.i += 2
			case '"':
				l.i++
				return gqlToken{gqlString, l.s[start:l.i]}, nil
			case '\n', '\r':
				return gqlToken{}, errors.New("unterminated string in GraphQL document")
			default:
				l.i++
			}
		}
		return gqlToken{}, errors.New("unterminated string in GraphQL document")
	}
	return gqlToken{}, fmt.Errorf("unexpected character %q in GraphQL document", c)
}

// skipDefinition skips the rest of an operation or fragment definition:
// name, variables, type condition and directives (whose arguments may hold
// braces inside parentheses), then the selection set.
func (l *gqlLexer) skipDefinition() error {
	depth := 0 // () and [] nesting
	for {
		t, err := l.next()
		if err != nil {
			return err
		}
		switch {
		case t.kind == gqlEOF:
			return errors.New("incomplete GraphQL definition")
		case t.kind != gqlPunct:
		case t.text == "(" || t.text == "[":
			depth++
		case t.text == ")" || t.text == "]":
			if depth--; depth < 0 {
				return errors.New("unbalanced GraphQL document")
			}
		case t.text == "{" && depth == 0:
			return l.skipBlock()
		case t.text == "}" && depth == 0:
			return errors.New("unbalanced GraphQL document")
		}
	}
}

// skipBlock skips to the brace closing an already opened selection set.
func (l *gqlLexer) skipBlock() error {
	depth := 1
	for depth > 0 {
		t, err := l.next()
		if err != nil {
			return err
		}
		switch {
		case t.kind == gqlEOF:
			return errors.New("unbalanced GraphQL document")
		case t.kind == gqlPunct && t.text == "{":
			depth++
		case t.kind == gqlPunct && t.text == "}":
			depth--
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Resources
// ---------------------------------------------------------------------------

// unitResource converts a unit of this provider to a guard resource, with
// its immutable ID and every git URL (clone, SSH, wiki, gist push).
func (p *Provider) unitResource(u model.Unit) guard.Resource {
	r := guard.Resource{Provider: Kind, Host: strings.ToLower(p.ep.WebHost), Owner: u.Owner, Name: u.Name, ID: u.ID}
	switch u.Type {
	case model.UnitOrg:
		r.Kind, r.Name = guard.KindOrg, ""
	case model.UnitGist:
		r.Kind = guard.KindGist
		if o := repoExtra(u, "owner"); o != "" {
			r.Owner = o
		}
		if r.ID == "" {
			r.ID = u.Name
		}
	default:
		r.Kind = guard.KindRepo
	}
	if u.Repo != nil {
		add := func(s string) {
			if s == "" {
				return
			}
			for _, x := range r.URLs {
				if x == s {
					return
				}
			}
			r.URLs = append(r.URLs, s)
		}
		add(u.Repo.CloneURL)
		add(u.Repo.SSHURL)
		add(u.Repo.WikiURL)
		if r.Kind == guard.KindRepo && u.Repo.CloneURL != "" {
			// The wiki belongs to the repository even before it exists.
			add(strings.TrimSuffix(u.Repo.CloneURL, ".git") + ".wiki.git")
		}
		add(repoExtra(u, "pushUrl"))
	}
	return r
}
