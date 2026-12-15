package azuredevops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
)

// Well-known security namespace IDs.
const (
	nsGitRepositories = "2e9eb7ed-3c0a-47d4-87c1-0ffdd275fd87"
	nsProject         = "52d39943-cb85-4d7f-8fa8-c6baac873819"
	nsCollection      = "3e65f728-f8bc-4ecd-8764-7e378b19bfa7"
)

// Export implements provider.Provider. Git kinds are handled by the engine.
// Kinds that do not apply at a unit's level (e.g. work items on a repository
// unit) are silently ignored because they are captured by another unit.
//
// Export only reads. When a guard is attached to ctx, the exported unit is
// recorded as a protected backup source (projects as guard.KindProject, so
// that no restore can ever write to them).
func (p *Provider) Export(ctx context.Context, u model.Unit, kinds model.ArtifactSet, w provider.MetadataWriter) error {
	switch {
	case u.Type == model.UnitRepo && u.Repo != nil && u.Repo.Extra[extraKind] == kindWiki:
		return p.protectRepoUnit(ctx, u) // project wiki units carry git data only
	case u.Type == model.UnitRepo:
		return p.exportRepo(ctx, u, kinds, w)
	case u.Type == model.UnitOrg && strings.Contains(u.Owner, "/"):
		return p.exportProject(ctx, u, kinds, w)
	case u.Type == model.UnitOrg:
		return p.exportOrg(ctx, u, kinds, w)
	default:
		return fmt.Errorf("azuredevops: unsupported unit type %q", u.Type)
	}
}

// step runs one artifact export. Permission and availability problems become
// Skip entries; other errors fail the unit.
type exportStep struct {
	kind model.ArtifactKind
	what string
	fn   func() error
}

func runSteps(kinds model.ArtifactSet, w provider.MetadataWriter, steps []exportStep) error {
	var errs []error
	for _, s := range steps {
		if !kinds.Has(s.kind) {
			continue
		}
		if err := s.fn(); err != nil {
			switch {
			case isForbidden(err):
				w.Skip(s.kind, s.what+": permission denied ("+redact.Error(err)+")")
			case isNotFound(err):
				w.Skip(s.kind, s.what+": not available ("+redact.Error(err)+")")
			case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
				return err
			default:
				errs = append(errs, fmt.Errorf("%s: %w", s.what, err))
			}
		}
	}
	return errors.Join(errs...)
}

// writeList streams a continuation-token collection into a JSONL stream.
func (p *Provider) writeList(ctx context.Context, w provider.MetadataWriter, kind model.ArtifactKind, name, rawURL string, transform func(json.RawMessage) (any, error)) (int, error) {
	rw, err := w.Records(kind, name)
	if err != nil {
		return 0, err
	}
	n := 0
	err = p.c.list(ctx, rawURL, func(m json.RawMessage) error {
		var v any = m
		if transform != nil {
			t, err := transform(m)
			if err != nil {
				return err
			}
			if t == nil {
				return nil
			}
			v = t
		}
		n++
		return rw.Write(v)
	})
	if cerr := rw.Close(); err == nil {
		err = cerr
	}
	return n, err
}

// secretish reports whether a key name suggests a credential.
func secretish(k string) bool {
	k = strings.ToLower(k)
	for _, s := range []string{"password", "secret", "token", "apikey", "api_key", "accesskey", "privatekey", "authorization", "httpheaders", "credential", "connectionstring", "sas"} {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// scrub removes secret material from a decoded JSON value in place:
//   - objects with "isSecret": true lose their "value";
//   - "authorization.parameters" values are masked;
//   - values under secret-looking keys inside "consumerInputs",
//     "publisherInputs", "data" and "parameters" are masked.
//
// It returns the names of secret variables found ("name" -> path).
func scrub(v any, onSecret func(name string)) any {
	return scrubAt(v, "", onSecret)
}

func scrubAt(v any, key string, onSecret func(string)) any {
	switch t := v.(type) {
	case map[string]any:
		if sec, _ := t["isSecret"].(bool); sec {
			delete(t, "value")
		}
		for k, child := range t {
			lk := strings.ToLower(k)
			switch {
			case lk == "variables":
				if vars, ok := child.(map[string]any); ok {
					for name, vv := range vars {
						if m, ok := vv.(map[string]any); ok {
							if sec, _ := m["isSecret"].(bool); sec {
								delete(m, "value")
								if onSecret != nil {
									onSecret(name)
								}
							}
						}
					}
				}
				t[k] = scrubAt(child, lk, onSecret)
			case lk == "authorization":
				if m, ok := child.(map[string]any); ok {
					if params, ok := m["parameters"].(map[string]any); ok {
						for pk := range params {
							params[pk] = redact.Mask
						}
					}
				}
			case key == "consumerinputs" || key == "publisherinputs" || key == "data" || key == "parameters" || key == "inputs":
				if _, isStr := child.(string); isStr && secretish(k) {
					t[k] = redact.Mask
				} else {
					t[k] = scrubAt(child, lk, onSecret)
				}
			default:
				t[k] = scrubAt(child, lk, onSecret)
			}
		}
		return t
	case []any:
		for i := range t {
			t[i] = scrubAt(t[i], key, onSecret)
		}
		return t
	default:
		return v
	}
}

// scrubRaw decodes, scrubs and returns the value.
func scrubRaw(m json.RawMessage, onSecret func(string)) (any, error) {
	var v any
	if err := json.Unmarshal(m, &v); err != nil {
		return nil, err
	}
	return scrub(v, onSecret), nil
}

// aclDocument is the permissions export format.
type aclDocument struct {
	NamespaceID string            `json:"namespaceId"`
	Token       string            `json:"token"`
	ACLs        []json.RawMessage `json:"acls"`
	// Identities maps identity descriptors to display/unique names.
	Identities map[string]identityInfo `json:"identities,omitempty"`
	// IdentityError records why descriptors could not be resolved (best effort).
	IdentityError string `json:"identityError,omitempty"`
}

type identityInfo struct {
	DisplayName string `json:"displayName,omitempty"`
	UniqueName  string `json:"uniqueName,omitempty"`
	ID          string `json:"id,omitempty"`
}

// fetchACL reads ACLs for a namespace token and resolves identity descriptors.
func (p *Provider) fetchACL(ctx context.Context, org, ns, token string, recurse bool) (*aclDocument, error) {
	q := url.Values{"token": {token}, "includeExtendedInfo": {"true"}, "recurse": {fmt.Sprint(recurse)}}
	var resp struct {
		Value []json.RawMessage `json:"value"`
	}
	if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, "_apis/accesscontrollists/"+ns, q, ""), &resp); err != nil {
		return nil, err
	}
	doc := &aclDocument{NamespaceID: ns, Token: token, ACLs: resp.Value, Identities: map[string]identityInfo{}}
	descSet := map[string]bool{}
	for _, raw := range resp.Value {
		var acl struct {
			AcesDictionary map[string]json.RawMessage `json:"acesDictionary"`
		}
		if json.Unmarshal(raw, &acl) == nil {
			for d := range acl.AcesDictionary {
				descSet[d] = true
			}
		}
	}
	descs := make([]string, 0, len(descSet))
	for d := range descSet {
		descs = append(descs, d)
	}
	sort.Strings(descs)
	for i := 0; i < len(descs); i += 50 {
		batch := descs[i:min(i+50, len(descs))]
		var ids struct {
			Value []struct {
				ID                  string         `json:"id"`
				Descriptor          string         `json:"descriptor"`
				ProviderDisplayName string         `json:"providerDisplayName"`
				CustomDisplayName   string         `json:"customDisplayName"`
				Properties          map[string]any `json:"properties"`
			} `json:"value"`
		}
		u := p.c.api(svcVSSPS, org, "_apis/identities", url.Values{"descriptors": {strings.Join(batch, ",")}}, "")
		if _, err := p.c.getJSON(ctx, u, &ids); err != nil {
			// Identity resolution is best effort; ACLs still carry descriptors.
			doc.IdentityError = redact.Error(err)
			break
		}
		for _, id := range ids.Value {
			name := id.CustomDisplayName
			if name == "" {
				name = id.ProviderDisplayName
			}
			info := identityInfo{DisplayName: name, ID: id.ID}
			if acct, ok := id.Properties["Account"].(map[string]any); ok {
				if v, ok := acct["$value"].(string); ok {
					info.UniqueName = v
				}
			}
			doc.Identities[id.Descriptor] = info
		}
	}
	return doc, nil
}

// resetCaches forgets project-wide listings. Every run starts with a
// discovery, and a long-lived engine (daemon, server) must not keep
// exporting the policies and hooks it read in its first run.
func (p *Provider) resetCaches() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.projects)
	clear(p.policies)
	clear(p.hooks)
	clear(p.teams)
}

// projectPolicies lists (and caches) branch policy configurations of a project.
func (p *Provider) projectPolicies(ctx context.Context, org string, pr *project) ([]json.RawMessage, error) {
	p.mu.Lock()
	cached, ok := p.policies[pr.ID]
	p.mu.Unlock()
	if ok {
		return cached, nil
	}
	all, err := p.c.listAll(ctx, p.c.api(svcCore, org, escapeSeg(pr.Name)+"/_apis/policy/configurations", nil, ""))
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.policies[pr.ID] = all
	p.mu.Unlock()
	return all, nil
}

// orgHooks lists (and caches) service hook subscriptions of an organization.
func (p *Provider) orgHooks(ctx context.Context, org string) ([]json.RawMessage, error) {
	p.mu.Lock()
	cached, ok := p.hooks[strings.ToLower(org)]
	p.mu.Unlock()
	if ok {
		return cached, nil
	}
	all, err := p.c.listAll(ctx, p.c.api(svcCore, org, "_apis/hooks/subscriptions", nil, ""))
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.hooks[strings.ToLower(org)] = all
	p.mu.Unlock()
	return all, nil
}

// writeHooks writes hook subscriptions matching filter (secrets masked).
func (p *Provider) writeHooks(ctx context.Context, w provider.MetadataWriter, org string, match func(publisherInputs map[string]any) bool) error {
	hooks, err := p.orgHooks(ctx, org)
	if err != nil {
		return err
	}
	rw, err := w.Records(model.ArtifactWebhooks, "webhooks")
	if err != nil {
		return err
	}
	for _, h := range hooks {
		var v map[string]any
		if err := json.Unmarshal(h, &v); err != nil {
			continue
		}
		pi, _ := v["publisherInputs"].(map[string]any)
		if !match(pi) {
			continue
		}
		if err := rw.Write(scrub(v, nil)); err != nil {
			rw.Close()
			return err
		}
	}
	return rw.Close()
}

// projectTeams lists (and caches) a project's teams.
func (p *Provider) projectTeams(ctx context.Context, org string, pr *project) ([]json.RawMessage, error) {
	p.mu.Lock()
	cached, ok := p.teams[pr.ID]
	p.mu.Unlock()
	if ok {
		return cached, nil
	}
	var all []json.RawMessage
	err := p.c.listSkip(ctx, p.c.api(svcCore, org, "_apis/projects/"+pr.ID+"/teams", nil, ""), 100, func(m json.RawMessage) error {
		all = append(all, m)
		return nil
	})
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.teams[pr.ID] = all
	p.mu.Unlock()
	return all, nil
}

// protect records exported resources as protected backup sources when a
// guard is attached to ctx.
func protect(ctx context.Context, rs ...guard.Resource) error {
	g := guard.FromContext(ctx)
	if g == nil {
		return nil
	}
	if err := g.Protect(true, rs...); err != nil {
		return fmt.Errorf("recording backup source: %w", err)
	}
	return nil
}

// protectRepoUnit protects a repository (or project wiki) unit.
func (p *Provider) protectRepoUnit(ctx context.Context, u model.Unit) error {
	r := guard.FromUnit(u)
	r.Provider, r.Host = Kind, p.guardHost()
	if u.Repo != nil && u.Repo.Extra[extraRepoID] != "" {
		r.ID = u.Repo.Extra[extraRepoID]
	}
	return protect(ctx, r)
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}
