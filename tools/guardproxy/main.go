// Command guardproxy is an intercepting HTTPS proxy used for live tests of
// bilge-pump against real GitHub and Azure DevOps accounts. It is an independent
// safety layer that shares no code with bilge-pump's own write guard: it decrypts
// traffic with a throwaway CA and refuses any request that could change
// something outside the sandbox.
//
//	-mode readonly  refuse every mutating API call, git push and LFS upload
//	-mode restore   allow mutations only under -github-owner / -ado-org
//
// Every request is logged as one JSON line (method, host, path, decision);
// headers and bodies are never logged. Clients must trust <ca-dir>/ca.pem
// (SSL_CERT_FILE for Go, GIT_SSL_CAINFO for git) and use HTTPS_PROXY.
//
// It is a test tool: run it only in an isolated container network.
package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, strings.ToLower(v)); return nil }

type policy struct {
	restore     bool
	githubOwner map[string]bool
	adoOrg      map[string]bool
	// deny lists identifiers (project names, GUIDs) of existing resources:
	// a write naming one in its path or query is refused even inside a
	// sandbox organization.
	deny map[string]bool
	// adoMaxWorkItem is the highest work item ID that existed before the
	// test: writes to (or links that point at) those are refused.
	adoMaxWorkItem int
	// userWrites allows creating repositories under the authenticated user
	// and writing gists (off: the account is usually a backup source).
	userWrites bool
}

func main() {
	listen := flag.String("listen", ":8080", "listen address")
	caDir := flag.String("ca-dir", "./ca", "directory for the throwaway CA (ca.pem, ca-key.pem)")
	mode := flag.String("mode", "readonly", "readonly or restore")
	logPath := flag.String("log", "", "JSON lines request log (default stdout)")
	var gh, ado listFlag
	flag.Var(&gh, "github-owner", "GitHub org/user that may be written to in restore mode (repeatable)")
	flag.Var(&ado, "ado-org", "Azure DevOps organization that may be written to in restore mode (repeatable)")
	var deny listFlag
	flag.Var(&deny, "deny", "identifier of an existing resource (project name, GUID) that no write may name (repeatable)")
	maxWI := flag.Int("ado-max-work-item", 0, "highest pre-existing Azure DevOps work item ID; writes to or links at IDs up to it are refused")
	userWrites := flag.Bool("allow-user-writes", false, "restore mode: allow creating repositories under the authenticated user and writing gists")
	flag.Parse()

	pol := &policy{restore: *mode == "restore", githubOwner: map[string]bool{}, adoOrg: map[string]bool{},
		deny: map[string]bool{}, adoMaxWorkItem: *maxWI, userWrites: *userWrites}
	for _, d := range deny {
		pol.deny[d] = true
	}
	if *mode != "readonly" && *mode != "restore" {
		log.Fatalf("-mode must be readonly or restore")
	}
	for _, o := range gh {
		pol.githubOwner[o] = true
	}
	for _, o := range ado {
		pol.adoOrg[o] = true
	}
	ca, err := loadOrCreateCA(*caDir)
	if err != nil {
		log.Fatal(err)
	}
	out := io.Writer(os.Stdout)
	if *logPath != "" {
		f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		out = f
	}
	p := &proxy{ca: ca, pol: pol, log: json.NewEncoder(out), certs: map[string]*tls.Certificate{}, lfsHrefs: map[string]bool{},
		upstream: &http.Transport{Proxy: nil, ForceAttemptHTTP2: true, TLSHandshakeTimeout: 30 * time.Second}}
	log.Printf("guardproxy listening on %s (mode %s, github owners %v, ado orgs %v)", *listen, *mode, gh, ado)
	srv := &http.Server{Addr: *listen, Handler: p, ReadHeaderTimeout: 30 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

type proxy struct {
	ca       *tls.Certificate
	pol      *policy
	upstream *http.Transport
	mu       sync.Mutex
	log      *json.Encoder
	certs    map[string]*tls.Certificate
	// lfsHrefs holds the upload and verify URLs that allowed LFS upload
	// batch responses handed out (presigned storage URLs on other hosts);
	// each may be used once.
	lfsHrefs map[string]bool
}

type logLine struct {
	Time     time.Time `json:"time"`
	Method   string    `json:"method"`
	Host     string    `json:"host"`
	Path     string    `json:"path"`
	Decision string    `json:"decision"`
	Reason   string    `json:"reason,omitempty"`
	Status   int       `json:"status,omitempty"`
}

func (p *proxy) record(l logLine) {
	l.Time = time.Now().UTC()
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.log.Encode(l)
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		// Plain HTTP is never needed for GitHub/ADO; refuse it.
		p.record(logLine{Method: r.Method, Host: r.Host, Path: r.URL.Path, Decision: "deny", Reason: "plain http"})
		http.Error(w, "guardproxy: plain HTTP is not allowed", http.StatusForbidden)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	host := r.Host
	conn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	hostname, _, _ := net.SplitHostPort(host)
	tconn := tls.Server(conn, &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return p.leaf(hostname)
		},
	})
	if err := tconn.HandshakeContext(r.Context()); err != nil {
		return
	}
	br := bufio.NewReader(tconn)
	for {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		req.URL.Scheme = "https"
		req.URL.Host = host
		req.RequestURI = ""
		resp := p.handle(req)
		err = resp.Write(tconn)
		resp.Body.Close()
		if err != nil || req.Close || resp.Close {
			return
		}
	}
}

func (p *proxy) handle(req *http.Request) *http.Response {
	host := strings.ToLower(req.URL.Hostname())
	ok, reason, err := p.allowed(req)
	l := logLine{Method: req.Method, Host: host, Path: req.URL.EscapedPath(), Reason: reason}
	if err != nil || !ok {
		l.Decision = "deny"
		if err != nil {
			l.Reason = err.Error()
		}
		p.record(l)
		msg := "guardproxy refused " + req.Method + " " + host + req.URL.EscapedPath() + ": " + l.Reason
		return &http.Response{StatusCode: http.StatusForbidden, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader(msg)),
			ContentLength: int64(len(msg)), Request: req}
	}
	resp, err := p.upstream.RoundTrip(req)
	if err != nil {
		l.Decision, l.Reason = "error", err.Error()
		p.record(l)
		msg := "guardproxy upstream error"
		return &http.Response{StatusCode: http.StatusBadGateway, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Body: io.NopCloser(strings.NewReader(msg)), ContentLength: int64(len(msg)), Request: req, Header: http.Header{}}
	}
	l.Decision, l.Status = "allow", resp.StatusCode
	p.record(l)
	if strings.HasPrefix(reason, "lfs upload") && resp.StatusCode == http.StatusOK {
		p.rememberLFSHrefs(resp)
	}
	// The client speaks HTTP/1.1 to us whatever upstream used (often
	// HTTP/2); relay the response as HTTP/1.1.
	resp.Proto, resp.ProtoMajor, resp.ProtoMinor = "HTTP/1.1", 1, 1
	if resp.ContentLength < 0 && req.Method != http.MethodHead {
		// Unknown length: frame the body with chunked encoding so the
		// kept-alive client connection knows where it ends.
		resp.TransferEncoding = []string{"chunked"}
	}
	return resp
}

var gitWrite = regexp.MustCompile(`(?i)/git-receive-pack$`)

// readReasons are the decisions that let a request through as a read.
var readReasons = map[string]bool{"read": true, "git fetch": true, "ado read-only POST": true, "graphql query": true,
	"lfs download": true, "app token exchange": true, "device flow": true}

var workItemRef = regexp.MustCompile(`(?i)/workitems/(\d+)`)

// allowed decides whether a request may pass: the classifier, then for
// writes the deny list and the pre-existing work item limit.
func (p *proxy) allowed(req *http.Request) (bool, string, error) {
	ok, why, err := p.classify(req)
	if err != nil || !ok || readReasons[why] {
		return ok, why, err
	}
	for _, s := range strings.Split(strings.ToLower(req.URL.Path), "/") {
		if p.pol.deny[s] {
			return false, why + ": names protected " + s, nil
		}
	}
	for _, vs := range req.URL.Query() {
		for _, v := range vs {
			if p.pol.deny[strings.ToLower(v)] {
				return false, why + ": names protected " + v, nil
			}
		}
	}
	if p.pol.adoMaxWorkItem > 0 {
		texts := []string{req.URL.Path}
		if strings.Contains(req.Header.Get("Content-Type"), "json") {
			body, err := peek(req)
			if err != nil {
				return false, "", err
			}
			texts = append(texts, string(body))
		}
		for _, t := range texts {
			for _, m := range workItemRef.FindAllStringSubmatch(t, -1) {
				if id, _ := strconv.Atoi(m[1]); id > 0 && id <= p.pol.adoMaxWorkItem {
					return false, why + ": touches pre-existing work item " + m[1], nil
				}
			}
		}
	}
	return ok, why, nil
}

// rememberLFSHrefs records the upload and verify URLs of an allowed LFS
// upload batch response, leaving the body intact for the client.
func (p *proxy) rememberLFSHrefs(resp *http.Response) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Del("Content-Length")
	if err != nil {
		return
	}
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		// The client asked for gzip itself, so the transport left the
		// body compressed: parse a decompressed copy.
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return
		}
		if body, err = io.ReadAll(io.LimitReader(zr, 64<<20)); err != nil {
			return
		}
	}
	var b struct {
		Objects []struct {
			Actions map[string]struct {
				Href string `json:"href"`
			} `json:"actions"`
		} `json:"objects"`
	}
	if json.Unmarshal(body, &b) != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, o := range b.Objects {
		for _, a := range []string{"upload", "verify"} {
			if h := o.Actions[a].Href; h != "" {
				p.lfsHrefs[normalURL(h)] = true
			}
		}
	}
}

// takeLFSHref reports whether u was handed out by an allowed LFS upload
// batch response, and uses it up.
func (p *proxy) takeLFSHref(u string) bool {
	u = normalURL(u)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lfsHrefs[u] {
		delete(p.lfsHrefs, u)
		return true
	}
	return false
}

// normalURL drops the default port: intercepted requests carry the CONNECT
// target (host:443) while links name the bare host.
func normalURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if u.Scheme == "https" && u.Port() == "443" {
		u.Host = u.Hostname()
	}
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

// classify applies the host and owner rules.
func (p *proxy) classify(req *http.Request) (bool, string, error) {
	host := strings.ToLower(req.URL.Hostname())
	path := req.URL.Path
	segs := strings.Split(strings.Trim(path, "/"), "/")
	seg := func(i int) string {
		if i < len(segs) {
			return strings.ToLower(segs[i])
		}
		return ""
	}
	// git push discovery is a GET with service=git-receive-pack.
	if req.URL.Query().Get("service") == "git-receive-pack" || gitWrite.MatchString(path) {
		return p.ownerAllowed(host, segs, "git push")
	}
	if !mutating(req.Method) {
		return true, "read", nil
	}
	// git fetch (smart HTTP) POSTs to git-upload-pack: a read.
	if strings.HasSuffix(strings.ToLower(path), "/git-upload-pack") {
		return true, "git fetch", nil
	}
	// Presigned LFS storage URLs from an allowed upload batch.
	if p.takeLFSHref(req.URL.String()) {
		return true, "lfs object upload from an allowed batch", nil
	}
	// LFS batch: downloads are reads, uploads are writes.
	if strings.HasSuffix(path, "/info/lfs/objects/batch") {
		body, err := peek(req)
		if err != nil {
			return false, "", err
		}
		var b struct {
			Operation string `json:"operation"`
		}
		_ = json.Unmarshal(body, &b)
		if b.Operation == "download" {
			return true, "lfs download", nil
		}
		return p.ownerAllowed(host, segs, "lfs upload")
	}
	switch {
	case host == "api.github.com" || host == "uploads.github.com":
		switch {
		case path == "/graphql":
			body, err := peek(req)
			if err != nil {
				return false, "", err
			}
			if !graphQLMutation(body) {
				return true, "graphql query", nil
			}
			if p.pol.restore {
				return true, "graphql mutation (restore mode; scoped by bilge-pump)", nil
			}
			return false, "graphql mutation in readonly mode", nil
		case seg(0) == "repos" || seg(0) == "orgs" || seg(0) == "users":
			return p.githubOwner(seg(1), "github "+seg(0))
		case seg(0) == "user" && seg(1) == "repos" && req.Method == http.MethodPost:
			return p.userWrite("create repo under the authenticated user")
		case seg(0) == "gists":
			return p.userWrite("gist write")
		case seg(0) == "app" && seg(1) == "installations":
			return true, "app token exchange", nil
		}
		return false, "unclassified github write", nil
	case host == "github.com" && (path == "/login/device/code" || path == "/login/oauth/access_token"):
		return true, "device flow", nil
	case host == "dev.azure.com" || strings.HasSuffix(host, ".dev.azure.com") || host == "app.vssps.visualstudio.com":
		if adoReadPost(path) {
			return true, "ado read-only POST", nil
		}
		org := seg(0)
		if host == "app.vssps.visualstudio.com" {
			return false, "ado account-level write", nil
		}
		return p.adoOrgAllowed(org, "ado write")
	case strings.HasSuffix(host, ".visualstudio.com"):
		if adoReadPost(path) {
			return true, "ado read-only POST", nil
		}
		return p.adoOrgAllowed(strings.TrimSuffix(host, ".visualstudio.com"), "ado write (legacy host)")
	}
	return false, "write to unknown host", nil
}

func (p *proxy) userWrite(what string) (bool, string, error) {
	if !p.pol.userWrites {
		return false, what + " (user writes not allowed)", nil
	}
	return p.restoreOnly(what)
}

func (p *proxy) restoreOnly(what string) (bool, string, error) {
	if p.pol.restore {
		return true, what + " (restore mode)", nil
	}
	return false, what + " in readonly mode", nil
}

func (p *proxy) githubOwner(owner, what string) (bool, string, error) {
	if !p.pol.restore {
		return false, what + " in readonly mode", nil
	}
	if p.pol.githubOwner[owner] {
		return true, what + " in sandbox " + owner, nil
	}
	return false, what + " outside the sandbox (" + owner + ")", nil
}

func (p *proxy) adoOrgAllowed(org, what string) (bool, string, error) {
	if !p.pol.restore {
		return false, what + " in readonly mode", nil
	}
	if p.pol.adoOrg[strings.ToLower(org)] {
		return true, what + " in sandbox " + org, nil
	}
	return false, what + " outside the sandbox (" + org + ")", nil
}

// ownerAllowed handles git pushes and LFS uploads by URL path.
func (p *proxy) ownerAllowed(host string, segs []string, what string) (bool, string, error) {
	if !p.pol.restore {
		return false, what + " in readonly mode", nil
	}
	first := ""
	if len(segs) > 0 {
		first = strings.ToLower(segs[0])
	}
	switch {
	case host == "github.com" || host == "gist.github.com":
		if host == "gist.github.com" {
			return p.userWrite(what + " to a gist")
		}
		return p.githubOwner(first, what)
	case host == "dev.azure.com":
		return p.adoOrgAllowed(first, what)
	case strings.HasSuffix(host, ".visualstudio.com"):
		return p.adoOrgAllowed(strings.TrimSuffix(host, ".visualstudio.com"), what)
	}
	return false, what + " to unknown host", nil
}

func mutating(m string) bool {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

var adoReadPosts = regexp.MustCompile(`(?i)/_apis/(wit/wiql|wit/workitemsbatch|wit/reporting/workitemrevisions|git/repositories/[^/]+/(commitsbatch|itemsbatch|pullrequestquery)|graph/subjectquery|contribution/hierarchyquery|search/)`)

func adoReadPost(path string) bool { return adoReadPosts.MatchString(path) }

func peek(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(req.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	req.Body = io.NopCloser(bytes.NewReader(b))
	req.ContentLength = int64(len(b))
	return b, nil
}

var gqlMutation = regexp.MustCompile(`(?m)(^|[\s{}])mutation[\s({]`)

// graphQLMutation reports whether a GraphQL body may contain a mutation.
// Conservative: any "mutation" keyword outside the obvious query prefix
// counts, and unparseable bodies count.
func graphQLMutation(body []byte) bool {
	var q struct {
		Query string `json:"query"`
	}
	if json.Unmarshal(body, &q) != nil || q.Query == "" {
		return true
	}
	return gqlMutation.MatchString(q.Query) || strings.HasPrefix(strings.TrimSpace(q.Query), "mutation")
}

// ---------------------------------------------------------------------------
// Throwaway CA
// ---------------------------------------------------------------------------

func loadOrCreateCA(dir string) (*tls.Certificate, error) {
	certPath, keyPath := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem")
	if c, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
		c.Leaf, err = x509.ParseCertificate(c.Certificate[0])
		return &c, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "bilge-pump guardproxy test CA (throwaway)"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(7 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil { //nolint:gosec // public certificate
		return nil, err
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return nil, err
	}
	c, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, err
	}
	c.Leaf, err = x509.ParseCertificate(c.Certificate[0])
	return &c, err
}

func (p *proxy) leaf(host string) (*tls.Certificate, error) {
	if host == "" {
		return nil, errors.New("no SNI host")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.certs[host]; ok {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(48 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.ca.Leaf, &key.PublicKey, p.ca.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("signing leaf for %s: %w", host, err)
	}
	c := &tls.Certificate{Certificate: [][]byte{der, p.ca.Certificate[0]}, PrivateKey: key}
	p.certs[host] = c
	return c, nil
}
