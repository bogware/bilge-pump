package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

var _ provider.Fingerprinter = (*Provider)(nil)

// fingerprintBatch is the number of repositories asked for in one query.
const fingerprintBatch = 50

// The newest update time plus the total of each collection: the time moves
// when an item is added, edited or commented on, the total when one is
// deleted.
const qFingerprint = `query($ids:[ID!]!){nodes(ids:$ids){... on Repository{id updatedAt pushedAt
issues(first:1,orderBy:{field:UPDATED_AT,direction:DESC}){totalCount nodes{updatedAt}}
pullRequests(first:1,orderBy:{field:UPDATED_AT,direction:DESC}){totalCount nodes{updatedAt}}
discussions(first:1,orderBy:{field:UPDATED_AT,direction:DESC}){totalCount nodes{updatedAt}}
milestones(first:1,orderBy:{field:UPDATED_AT,direction:DESC}){totalCount nodes{updatedAt}}
releases(first:1,orderBy:{field:CREATED_AT,direction:DESC}){totalCount nodes{updatedAt}}
labels{totalCount} commitComments{totalCount}}}}`

// Fingerprints implements provider.Fingerprinter. GitHub does not signal
// every change this way (webhooks, rulesets, permissions and reactions are
// silent); periodic full captures pick those up.
func (p *Provider) Fingerprints(ctx context.Context, units []model.Unit, _ model.ArtifactSet) (map[string]string, error) {
	// Tokens can differ per owner (GitHub App installations).
	byOwner := map[string]map[string]string{} // owner -> node ID -> unit key
	for _, u := range units {
		id := repoExtra(u, "nodeId")
		if id == "" {
			continue
		}
		o := strings.ToLower(u.Owner)
		if byOwner[o] == nil {
			byOwner[o] = map[string]string{}
		}
		byOwner[o][id] = u.Key()
	}
	out := map[string]string{}
	var errs []error
	for owner, keys := range byOwner {
		a, err := p.auth.forOwner(ctx, owner)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", owner, err))
			continue
		}
		ids := make([]string, 0, len(keys))
		for id := range keys {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for batch := range slices.Chunk(ids, fingerprintBatch) {
			if err := fingerprintNodes(ctx, a, batch, keys, out); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", owner, err))
			}
			if ctx.Err() != nil {
				return out, errors.Join(append(errs, ctx.Err())...)
			}
		}
	}
	return out, errors.Join(errs...)
}

func fingerprintNodes(ctx context.Context, a *api, ids []string, keys, out map[string]string) error {
	raw, gerrs, err := a.graphqlPartial(ctx, qFingerprint, map[string]any{"ids": ids})
	if err != nil {
		// Very active repositories can make a large query time out.
		if len(ids) > 1 && statusOf(err) >= 500 {
			mid := len(ids) / 2
			return errors.Join(fingerprintNodes(ctx, a, ids[:mid], keys, out), fingerprintNodes(ctx, a, ids[mid:], keys, out))
		}
		return err
	}
	// Fields the token may not read come back empty and aren't captured
	// either. Any other error leaves the answer in doubt.
	var other []gqlErr
	for _, e := range gerrs {
		if e.Type != "FORBIDDEN" && e.Type != "INSUFFICIENT_SCOPES" && e.Type != "NOT_FOUND" {
			other = append(other, e)
		}
	}
	if len(other) > 0 {
		return &gqlError{Errors: other}
	}
	var data struct {
		Nodes []json.RawMessage `json:"nodes"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	for _, n := range data.Nodes {
		o, err := decodeObj(n)
		if err != nil || o == nil {
			continue // not visible to this token
		}
		key, ok := keys[str(o, "id")]
		if !ok || str(o, "updatedAt") == "" {
			continue
		}
		b, err := json.Marshal(o) // sorted keys
		if err != nil {
			return err
		}
		out[key] = string(b)
	}
	return nil
}
