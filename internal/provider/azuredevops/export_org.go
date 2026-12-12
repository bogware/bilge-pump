package azuredevops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"

	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// Organization metadata streams:
//
//	groups.jsonl        graph groups
//	users.jsonl         graph users
//	memberships.jsonl   {group, members} (direct members of each group)
//	permissions.json    security namespaces and collection-level ACLs
//	organization.json   connection data and processes
//	audit_log.jsonl     audit log entries (where the caller may read them)
//	packages.jsonl      organization-scoped Azure Artifacts feeds (opt-in)
func (p *Provider) exportOrg(ctx context.Context, u model.Unit, kinds model.ArtifactSet, w provider.MetadataWriter) error {
	org := u.Owner
	if err := protect(ctx, guard.Resource{Provider: Kind, Host: p.guardHost(), Kind: guard.KindOrg, Owner: org}); err != nil {
		return err
	}
	return runSteps(kinds, w, []exportStep{
		{model.ArtifactTeams, "groups and users", func() error {
			var groups []json.RawMessage
			if _, err := p.writeList(ctx, w, model.ArtifactTeams, "groups", p.c.api(svcVSSPS, org, "_apis/graph/groups", nil, "-preview.1"), func(m json.RawMessage) (any, error) {
				groups = append(groups, m)
				return m, nil
			}); err != nil {
				return err
			}
			if _, err := p.writeList(ctx, w, model.ArtifactTeams, "users", p.c.api(svcVSSPS, org, "_apis/graph/users", nil, "-preview.1"), nil); err != nil {
				return err
			}
			rw, err := w.Records(model.ArtifactTeams, "memberships")
			if err != nil {
				return err
			}
			for _, g := range groups {
				var grp struct {
					Descriptor string `json:"descriptor"`
				}
				_ = json.Unmarshal(g, &grp)
				if grp.Descriptor == "" {
					continue
				}
				var resp listResponse
				if _, err := p.c.getJSON(ctx, p.c.api(svcVSSPS, org, "_apis/graph/Memberships/"+url.PathEscape(grp.Descriptor), url.Values{"direction": {"down"}}, "-preview.1"), &resp); err != nil {
					rw.Close()
					return fmt.Errorf("memberships of %s: %w", grp.Descriptor, err)
				}
				if err := rw.Write(map[string]any{"group": grp.Descriptor, "members": resp.Value}); err != nil {
					rw.Close()
					return err
				}
			}
			return rw.Close()
		}},
		{model.ArtifactPermissions, "organization permissions", func() error {
			var ns json.RawMessage
			if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, "_apis/securitynamespaces", nil, ""), &ns); err != nil {
				return err
			}
			acl, err := p.fetchACL(ctx, org, nsCollection, "NAMESPACE", false)
			if err != nil {
				return err
			}
			return w.Document(model.ArtifactPermissions, "permissions", map[string]any{"namespaces": ns, "collection": acl})
		}},
		{model.ArtifactSettings, "organization settings", func() error {
			doc := map[string]any{"organization": org}
			var cd json.RawMessage
			if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, "_apis/connectionData", url.Values{"api-version": {p.previewVersion("-preview")}}, ""), &cd); err == nil {
				doc["connectionData"] = cd
			}
			var procs json.RawMessage
			if _, err := p.c.getJSON(ctx, p.c.api(svcCore, org, "_apis/process/processes", nil, ""), &procs); err != nil {
				return err
			}
			doc["processes"] = procs
			return w.Document(model.ArtifactSettings, "organization", doc)
		}},
		{model.ArtifactAuditLog, "audit log", func() error { return p.exportAuditLog(ctx, org, w) }},
		{model.ArtifactPackages, "organization feeds", func() error { return p.exportFeeds(ctx, org, "", w) }},
	})
}

func (p *Provider) exportAuditLog(ctx context.Context, org string, w provider.MetadataWriter) error {
	rw, err := w.Records(model.ArtifactAuditLog, "audit_log")
	if err != nil {
		return err
	}
	base := p.c.api(svcAudit, org, "_apis/audit/auditlog", url.Values{"batchSize": {"200"}, "skipAggregation": {"true"}}, "-preview.1")
	next := base
	for page := 0; next != "" && page < 100000; page++ {
		var resp struct {
			Entries           []json.RawMessage `json:"decoratedAuditLogEntries"`
			ContinuationToken string            `json:"continuationToken"`
			HasMore           bool              `json:"hasMore"`
		}
		if _, err := p.c.getJSON(ctx, next, &resp); err != nil {
			rw.Close()
			return err
		}
		for _, e := range resp.Entries {
			if err := rw.Write(e); err != nil {
				rw.Close()
				return err
			}
		}
		if !resp.HasMore || resp.ContinuationToken == "" {
			break
		}
		next = withParam(base, "continuationToken", resp.ContinuationToken)
	}
	return rw.Close()
}

// discardWriter is a MetadataWriter that drops everything (used to collect
// secret names without writing the owning artifact).
type discardWriter struct{}

type discardRecords struct{}

func (discardRecords) Write(any) error { return nil }
func (discardRecords) Close() error    { return nil }

func (discardWriter) Records(model.ArtifactKind, string) (provider.RecordWriter, error) {
	return discardRecords{}, nil
}
func (discardWriter) Document(model.ArtifactKind, string, any) error { return nil }
func (discardWriter) Attachment(_ model.ArtifactKind, name string, r io.Reader) (string, error) {
	_, err := io.Copy(io.Discard, r)
	return name, err
}
func (discardWriter) Skip(model.ArtifactKind, string) {}
func (discardWriter) Warn(string, ...any)             {}
func (discardWriter) Unavailable(string, string)      {}
