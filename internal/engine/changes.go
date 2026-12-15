package engine

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/notify"
	"github.com/bogware/bilge-pump/internal/redact"
)

// RefChanges compares the refs of a repository with its previous snapshot.
type RefChanges struct {
	Created int `json:"created,omitempty"`
	Updated int `json:"updated,omitempty"` // moved forward
	// Rewritten branches no longer contain the commit they pointed at
	// (force-pushed). The old commits stay in earlier snapshots.
	Rewritten []string `json:"rewritten,omitempty"`
	Deleted   []string `json:"deleted,omitempty"`
	MovedTags []string `json:"movedTags,omitempty"`
	// Alerts describe changes that can mean damage or tampering.
	Alerts []string `json:"alerts,omitempty"`
	// Snapshot is the previous snapshot the refs were compared with.
	Snapshot string `json:"snapshot,omitempty"`
}

// massDeletion is the number of refs whose loss is worth an alert when at
// least half of a repository's refs are gone.
const massDeletion = 5

// compareRefs describes how refs changed since prev. rewritten reports
// whether a branch that pointed at old lost it on the way to now.
func compareRefs(prev model.SnapshotInfo, refs map[string]string, head string, rewritten func(old, now string) bool) *RefChanges {
	c := &RefChanges{Snapshot: prev.ID}
	before := 0
	for _, name := range slices.Sorted(maps.Keys(prev.Refs)) {
		branch, isBranch := strings.CutPrefix(name, "refs/heads/")
		tag, isTag := strings.CutPrefix(name, "refs/tags/")
		if !isBranch && !isTag {
			continue // pull request refs come and go
		}
		before++
		old, now := prev.Refs[name], refs[name]
		switch {
		case now == old:
		case now == "":
			c.Deleted = append(c.Deleted, name)
			if isTag {
				c.Alerts = append(c.Alerts, "tag "+tag+" was deleted")
			}
		case isTag:
			c.MovedTags = append(c.MovedTags, name)
			c.Alerts = append(c.Alerts, "tag "+tag+" now points to "+short(now)+" instead of "+short(old))
		case rewritten(old, now):
			c.Rewritten = append(c.Rewritten, name)
			if name == head || name == defaultRef(prev.Unit) {
				c.Alerts = append(c.Alerts, "history of the default branch "+branch+" was rewritten; "+short(old)+" is no longer part of it")
			}
		default:
			c.Updated++
		}
	}
	for name := range refs {
		if _, ok := prev.Refs[name]; !ok && (strings.HasPrefix(name, "refs/heads/") || strings.HasPrefix(name, "refs/tags/")) {
			c.Created++
		}
	}
	if d := defaultRef(prev.Unit); d != "" && slices.Contains(c.Deleted, d) {
		c.Alerts = append(c.Alerts, "default branch "+strings.TrimPrefix(d, "refs/heads/")+" was deleted")
	}
	if n := len(c.Deleted); n >= massDeletion && 2*n >= before {
		c.Alerts = append(c.Alerts, fmt.Sprintf("%d of %d branches and tags were deleted", n, before))
	}
	if c.Created == 0 && c.Updated == 0 && len(c.Rewritten) == 0 && len(c.Deleted) == 0 && len(c.MovedTags) == 0 {
		return nil
	}
	return c
}

func short(oid string) string { return oid[:min(len(oid), 10)] }

// defaultRef returns the full name of a unit's default branch. GitHub gives
// the short name, Azure DevOps the full one.
func defaultRef(u model.Unit) string {
	if u.Repo == nil || u.Repo.DefaultBranch == "" {
		return ""
	}
	if strings.HasPrefix(u.Repo.DefaultBranch, "refs/") {
		return u.Repo.DefaultBranch
	}
	return "refs/heads/" + u.Repo.DefaultBranch
}

// refChanges compares a fresh capture in repoDir with the newest snapshot.
// It returns nil when there is none to compare with.
func (e *Engine) refChanges(ctx context.Context, prev model.SnapshotInfo, m *model.UnitManifest, repoDir string) *RefChanges {
	if prev.ID == "" || len(prev.Refs) == 0 {
		return nil
	}
	return compareRefs(prev, m.Refs, m.HeadRef, func(old, now string) bool {
		ok, err := e.git.IsAncestor(ctx, repoDir, old, now)
		if err != nil {
			// The mirror holds everything the source still has. A commit
			// it lacks was dropped from every branch.
			e.log.Debug("previous commit is not in the mirror", "unit", m.Unit.Key(), "commit", old, "error", redact.Error(err))
			return true
		}
		return !ok
	})
}

// ----------------------------------------------------------------------------
// Units that appeared or disappeared
// ----------------------------------------------------------------------------

func (e *Engine) missingPath(policy string) string {
	return filepath.Join(e.cfg.Workspace.CacheDir, "state", "missing-"+model.SanitizeKeySegment(policy)+".json")
}

// compareUnits sets which units are new since the last backup and which
// were backed up before but are gone from the sources. Missing units are
// reported by the first run that misses them. It must only be used for runs
// that discovered everything in the policy.
func (e *Engine) compareUnits(pol *config.Policy, res *RunResult, units []discovered, newest map[string]map[string]model.SnapshotInfo) {
	known := map[string]model.Unit{}
	for _, byUnit := range newest {
		for k, s := range byUnit {
			known[k] = s.Unit
		}
	}
	if len(known) == 0 {
		return // first backup
	}
	found := map[string]bool{}
	for _, d := range units {
		k := d.unit.Key()
		found[k] = true
		if _, ok := known[k]; !ok {
			res.NewUnits = append(res.NewUnits, k)
		}
	}
	reported := map[string]bool{}
	e.readState(e.missingPath(pol.Name), &reported)
	missing := map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(known)) {
		if found[k] || !slices.Contains(pol.Sources, known[k].Source) {
			continue
		}
		missing[k] = true
		if !reported[k] {
			res.MissingUnits = append(res.MissingUnits, k)
		}
	}
	if err := writeState(e.missingPath(pol.Name), missing); err != nil {
		e.log.Warn("could not record missing repositories; they are reported again next time", "policy", pol.Name, "error", err.Error())
	}
}

// SourceAlerts lists the changes of a run that need attention.
func (r RunResult) SourceAlerts() []string {
	var out []string
	for _, k := range r.MissingUnits {
		out = append(out, k+": no longer found in the source (deleted, renamed, or out of reach); its snapshots are kept")
	}
	for _, u := range r.Units {
		if u.Changes != nil {
			for _, a := range u.Changes.Alerts {
				out = append(out, u.UnitKey+": "+a)
			}
		}
	}
	return out
}

func (e *Engine) notifySourceAlerts(ctx context.Context, pol *config.Policy, res *RunResult, base notify.Event) {
	alerts := res.SourceAlerts()
	if len(alerts) == 0 {
		return
	}
	e.log.Warn("sources changed in a way that needs attention", "policy", pol.Name, "run", res.RunID, "alerts", len(alerts), "first", alerts[0])
	ev := base
	ev.Type, ev.Severity = notify.EventSourceAlert, "warning"
	ev.Title = fmt.Sprintf("bilge-pump: %d changes in the sources of %s need attention", len(alerts), pol.Name)
	if len(alerts) == 1 {
		ev.Title = fmt.Sprintf("bilge-pump: a change in the sources of %s needs attention", pol.Name)
	}
	ev.Summary = "Branches, tags or repositories changed in a way that can mean damage or tampering. Earlier snapshots still hold the previous state."
	ev.Failures = alerts
	e.dispatch(ctx, pol.Notifications, ev)
}
