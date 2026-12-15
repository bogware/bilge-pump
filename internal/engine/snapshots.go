package engine

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/crypto/keyring"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/retention"
	"github.com/bogware/bilge-pump/internal/storage"
)

func (e *Engine) snapshots(ctx context.Context, destination string, f model.SnapshotFilter) ([]model.SnapshotInfo, error) {
	names := []string{destination}
	if destination == "" {
		names = names[:0]
		for _, d := range e.cfg.Destinations {
			names = append(names, d.Name)
		}
	}
	var out []model.SnapshotInfo
	var errs []error
	for _, n := range names {
		d, err := e.destination(ctx, n)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		list, err := d.format.List(ctx, f)
		if err != nil {
			errs = append(errs, fmt.Errorf("listing %s: %w", n, err))
			continue
		}
		for i := range list {
			if list[i].Destination == "" {
				list[i].Destination = n
			}
		}
		out = append(out, list...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, errors.Join(errs...)
}

func (e *Engine) snapshot(ctx context.Context, destination, id string) (model.SnapshotInfo, error) {
	d, err := e.destination(ctx, destination)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	s, err := d.format.Get(ctx, id)
	if err == nil && s.Destination == "" {
		s.Destination = destination
	}
	return s, err
}

func (e *Engine) forget(ctx context.Context, destination, id string) error {
	d, err := e.destination(ctx, destination)
	if err != nil {
		return err
	}
	return d.format.Delete(ctx, id)
}

func (e *Engine) setLegalHold(ctx context.Context, destination, id string, on bool) error {
	d, err := e.destination(ctx, destination)
	if err != nil {
		return err
	}
	return d.format.SetLegalHold(ctx, id, on)
}

// findSnapshot resolves an exact ID or the newest snapshot of unitKey at or
// before at.
func (e *Engine) findSnapshot(ctx context.Context, d *destination, id, unitKey string, at time.Time) (model.SnapshotInfo, error) {
	if id != "" {
		return d.format.Get(ctx, id)
	}
	if unitKey == "" {
		return model.SnapshotInfo{}, errors.New("either a snapshot ID or a unit key is required")
	}
	resolved, err := e.resolveUnitKey(ctx, d, unitKey)
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	unitKey = resolved
	list, err := d.format.List(ctx, model.SnapshotFilter{UnitKey: unitKey, Before: at})
	if err != nil {
		return model.SnapshotInfo{}, err
	}
	if len(list) == 0 {
		when := "any time"
		if !at.IsZero() {
			when = at.UTC().Format(time.RFC3339)
		}
		return model.SnapshotInfo{}, fmt.Errorf("%w: no snapshot of %s at or before %s on %s", format.ErrSnapshotNotFound, unitKey, when, d.cfg.Name)
	}
	return list[len(list)-1], nil
}

func (e *Engine) prune(ctx context.Context, req PruneRequest, part shard) ([]PruneResult, error) {
	pol, err := e.resolvePolicy(req.Policy)
	if err != nil {
		return nil, err
	}
	dests, err := subset(pol.Destinations, req.Destinations, "destination")
	if err != nil {
		return nil, err
	}
	now := nowUTC()
	var out []PruneResult
	for _, name := range dests {
		pr := PruneResult{Destination: name, DryRun: req.DryRun}
		d, err := e.destination(ctx, name)
		if err != nil {
			pr.Errors = append(pr.Errors, redact.Error(err))
			out = append(out, pr)
			continue
		}
		if d.cfg.Format == "git-remote" {
			continue // replicas hold only the latest state
		}
		// Only snapshots written by this policy are subject to its rules.
		list, err := d.format.List(ctx, model.SnapshotFilter{Tags: map[string]string{model.TagPolicy: pol.Name}})
		if err != nil {
			pr.Errors = append(pr.Errors, redact.Error(err))
			out = append(out, pr)
			continue
		}
		list = slices.DeleteFunc(list, func(s model.SnapshotInfo) bool { return !part.has(s.UnitKey) })
		decisions, err := retention.ApplyAll(pol.Retention, list, now)
		if err != nil {
			return nil, err
		}
		// Delete oldest first so incremental chains (bundle format) unwind
		// from their tips where possible.
		sort.SliceStable(decisions, func(i, j int) bool {
			return decisions[i].Snapshot.Time.After(decisions[j].Snapshot.Time)
		})
		im := d.cfg.Immutability
		var extend, remove []string
		until := now.Add(im.Period.D())
		for _, dc := range decisions {
			switch {
			case req.DryRun:
			case dc.Keep:
				if im.ExtendOnRetain && im.Period > 0 && dc.Snapshot.RetainUntil.Before(until.Add(-renewalSlack(im.Period.D()))) {
					extend = append(extend, dc.Snapshot.ID)
				}
			case !dc.Locked:
				remove = append(remove, dc.Snapshot.ID)
			}
		}
		extendErrs := extendRetention(ctx, d.format, extend, until)
		removeErrs := deleteSnapshots(ctx, d.format, remove)
		for _, dc := range decisions {
			entry := RetentionEntry{SnapshotID: dc.Snapshot.ID, UnitKey: dc.Snapshot.UnitKey, Time: dc.Snapshot.Time, Reasons: dc.Reasons}
			switch {
			case dc.Keep:
				pr.Kept = append(pr.Kept, entry)
				if err := extendErrs[dc.Snapshot.ID]; err != nil {
					pr.Errors = append(pr.Errors, fmt.Sprintf("extending retention of %s: %s", dc.Snapshot.ID, redact.Error(err)))
				}
			case dc.Locked:
				pr.Locked = append(pr.Locked, entry)
			default:
				if err := removeErrs[dc.Snapshot.ID]; errors.Is(err, format.ErrLocked) {
					entry.Reasons = append(entry.Reasons, redact.Error(err))
					pr.Locked = append(pr.Locked, entry)
					continue
				} else if err != nil {
					pr.Errors = append(pr.Errors, fmt.Sprintf("deleting %s: %s", dc.Snapshot.ID, redact.Error(err)))
					continue
				}
				pr.Deleted = append(pr.Deleted, entry)
			}
		}
		e.emit(Event{Type: EvPrune, Policy: pol.Name, Destination: name,
			Message: fmt.Sprintf("retention: kept %d, deleted %d, locked %d%s", len(pr.Kept), len(pr.Deleted), len(pr.Locked), dryRunSuffix(req.DryRun)),
			Fields:  map[string]any{"kept": len(pr.Kept), "deleted": len(pr.Deleted), "locked": len(pr.Locked)}})
		out = append(out, pr)
	}
	return out, nil
}

// renewalSlack is how much of a lock period may pass before a lock is
// renewed, so that not every run renews every lock.
func renewalSlack(period time.Duration) time.Duration { return min(period/2, 24*time.Hour) }

func extendRetention(ctx context.Context, f format.Format, ids []string, until time.Time) map[string]error {
	if b, ok := f.(format.Batcher); ok {
		return b.ExtendRetentionBatch(ctx, ids, until)
	}
	errs := map[string]error{}
	for _, id := range ids {
		if err := f.ExtendRetention(ctx, id, until); err != nil {
			errs[id] = err
		}
	}
	return errs
}

func deleteSnapshots(ctx context.Context, f format.Format, ids []string) map[string]error {
	if b, ok := f.(format.Batcher); ok {
		return b.DeleteBatch(ctx, ids)
	}
	errs := map[string]error{}
	for _, id := range ids {
		if err := f.Delete(ctx, id); err != nil {
			errs[id] = err
		}
	}
	return errs
}

// maintenanceInterval is the time between full maintenance runs of formats
// that don't keep a schedule themselves.
const maintenanceInterval = 24 * time.Hour

// maintain runs the maintenance that is due on a destination: compaction,
// reclaiming the space of deleted snapshots, extending object locks. One
// process at a time does this; others leave it to that one.
func (e *Engine) maintain(ctx context.Context, name string, d *destination) error {
	if d.storage == nil {
		return nil
	}
	lease, err := lock.AcquireLease(ctx, d.storage, "bilge-pump/locks/maintenance.json", e.leaseOwner(), 30*time.Minute)
	if errors.Is(err, lock.ErrLeaseHeld) {
		e.log.Info("maintenance is already running elsewhere", "destination", name)
		return nil
	}
	if err != nil {
		return err
	}
	defer lease.Hold(ctx)()
	if im := d.cfg.Immutability; d.keyring != nil && (im.Mode == "governance" || im.Mode == "compliance") {
		// Renewed about once a day, so that it outlasts every backup.
		now, period := nowUTC(), im.Period.D()
		if err := keyring.LockHistory(ctx, d.storage, storage.RetentionMode(im.Mode), now.Add(period-renewalSlack(period)), now.Add(period)); err != nil {
			return fmt.Errorf("locking the keyring copy: %w", err)
		}
	}
	if d.cfg.Format == "kopia" {
		return d.format.Maintenance(ctx, false)
	}
	var st struct {
		Last time.Time `json:"last"`
	}
	path := filepath.Join(e.cfg.Workspace.CacheDir, "state", "maintenance-"+model.SanitizeKeySegment(name)+".json")
	e.readState(path, &st)
	if nowUTC().Sub(st.Last) < maintenanceInterval {
		return nil
	}
	if err := d.format.Maintenance(ctx, true); err != nil {
		return err
	}
	st.Last = nowUTC()
	return writeState(path, st)
}

func dryRunSuffix(dry bool) string {
	if dry {
		return " (dry run)"
	}
	return ""
}

// latestPerUnit returns the newest snapshot of every unit.
func latestPerUnit(list []model.SnapshotInfo) []model.SnapshotInfo {
	latest := map[string]model.SnapshotInfo{}
	for _, s := range list {
		if cur, ok := latest[s.UnitKey]; !ok || s.Time.After(cur.Time) {
			latest[s.UnitKey] = s
		}
	}
	out := make([]model.SnapshotInfo, 0, len(latest))
	for _, s := range latest {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UnitKey < out[j].UnitKey })
	return out
}

// resolveUnitKey accepts a full unit key, "owner/name" (case-insensitive) or
// a glob, and returns the unique matching unit key on the destination.
func (e *Engine) resolveUnitKey(ctx context.Context, d *destination, query string) (string, error) {
	all, err := d.format.List(ctx, model.SnapshotFilter{})
	if err != nil {
		return "", err
	}
	matches := map[string]bool{}
	for _, s := range all {
		if s.UnitKey == query {
			return query, nil
		}
		full := s.Unit.Owner
		if s.Unit.Name != "" {
			full += "/" + s.Unit.Name
		}
		if strings.EqualFold(full, query) || provider.GlobMatch(query, full) || provider.GlobMatch(query, s.UnitKey) {
			matches[s.UnitKey] = true
		}
	}
	switch len(matches) {
	case 0:
		return query, nil // let the caller report "no snapshot"
	case 1:
		for k := range matches {
			return k, nil
		}
	}
	keys := make([]string, 0, len(matches))
	for k := range matches {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return "", fmt.Errorf("%q matches several units on %s; use the full unit key: %s", query, d.cfg.Name, strings.Join(keys, ", "))
}
