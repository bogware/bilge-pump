package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/notify"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/version"
)

// Reasons recorded for git artifacts that could not be captured.
const (
	reasonFetchFailed     = "fetch failed"
	reasonWikiUnavailable = "wiki not available: "
)

// pullRefPrefixes are the refs platforms keep for pull requests.
var pullRefPrefixes = []string{"refs/pull/", "refs/pull-requests/", "refs/merge-requests/"}

func capturesWiki(u model.Unit) bool {
	return u.Repo.WikiURL != "" && (u.Repo.HasWiki || u.Provider != "github")
}

func nowUTC() time.Time { return time.Now().UTC() }

// resolvePolicy returns the named policy, defaulting to the only policy.
func (e *Engine) resolvePolicy(name string) (*config.Policy, error) {
	if name == "" {
		switch len(e.cfg.Policies) {
		case 0:
			return nil, config.ErrNoPolicies
		case 1:
			return &e.cfg.Policies[0], nil
		default:
			names := make([]string, len(e.cfg.Policies))
			for i, p := range e.cfg.Policies {
				names[i] = p.Name
			}
			return nil, fmt.Errorf("several policies are configured; choose one of: %s", strings.Join(names, ", "))
		}
	}
	p, ok := e.cfg.Policy(name)
	if !ok {
		return nil, fmt.Errorf("unknown policy %q", name)
	}
	return p, nil
}

func subset(all, want []string, kind string) ([]string, error) {
	if len(want) == 0 {
		return all, nil
	}
	allowed := map[string]bool{}
	for _, a := range all {
		allowed[a] = true
	}
	for _, w := range want {
		if !allowed[w] {
			return nil, fmt.Errorf("%s %q is not part of the policy", kind, w)
		}
	}
	return want, nil
}

type discovered struct {
	source string
	prov   provider.Provider
	unit   model.Unit
}

func matchUnitFilter(u model.Unit, globs []string) bool {
	if len(globs) == 0 {
		return true
	}
	full := u.Owner
	if u.Name != "" {
		full += "/" + u.Name
	}
	for _, g := range globs {
		if provider.GlobMatch(g, u.Key()) || provider.GlobMatch(g, full) {
			return true
		}
	}
	return false
}

// unmatchedFilters returns the unit filters that match none of units.
func unmatchedFilters(units []discovered, globs []string) []string {
	var out []string
	for _, g := range globs {
		matched := false
		for _, d := range units {
			if matchUnitFilter(d.unit, []string{g}) {
				matched = true
				break
			}
		}
		if !matched {
			out = append(out, g)
		}
	}
	return out
}

func (e *Engine) discoverUnits(ctx context.Context, sources []string, globs []string) ([]discovered, []string) {
	var out []discovered
	var errs []string
	seen := map[string]bool{}
	for _, name := range sources {
		p, err := e.provider(ctx, name)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		src, _ := e.cfg.Source(name)
		filter, err := provider.NewFilter(src.Scope)
		if err != nil {
			errs = append(errs, fmt.Sprintf("source %s: %v", name, err))
			continue
		}
		count := 0
		err = p.Discover(ctx, func(u model.Unit) error {
			if u.Source == "" {
				u.Source = name
			}
			if ok, reason := filter.Match(u); !ok {
				e.log.Debug("unit out of scope", "unit", u.Key(), "reason", reason)
				return nil
			}
			if !matchUnitFilter(u, globs) || seen[u.Key()] {
				return nil
			}
			seen[u.Key()] = true
			out = append(out, discovered{source: name, prov: p, unit: u})
			count++
			return nil
		})
		if err != nil {
			errs = append(errs, fmt.Sprintf("source %s: discovery failed: %s", name, redact.Error(err)))
		}
		e.emit(Event{Type: EvDiscover, Message: fmt.Sprintf("discovered %d units in source %s", count, name), Fields: map[string]any{"source": name, "units": count}})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].unit.Key() < out[j].unit.Key() })
	return out, errs
}

func (e *Engine) discover(ctx context.Context, policy string, sources []string) ([]model.Unit, error) {
	if len(sources) == 0 {
		p, err := e.resolvePolicy(policy)
		if err != nil {
			return nil, err
		}
		sources = p.Sources
	}
	ds, errs := e.discoverUnits(ctx, sources, nil)
	if err := e.protectUnits(ctx, ds); err != nil {
		errs = append(errs, err.Error())
	}
	units := make([]model.Unit, len(ds))
	for i, d := range ds {
		units[i] = d.unit
	}
	if len(errs) > 0 {
		return units, errors.New(strings.Join(errs, "; "))
	}
	return units, nil
}

func (e *Engine) backup(ctx context.Context, req BackupRequest) (*RunResult, error) {
	pol, err := e.resolvePolicy(req.Policy)
	if err != nil {
		return nil, err
	}
	sources, err := subset(pol.Sources, req.Sources, "source")
	if err != nil {
		return nil, err
	}
	dests, err := subset(pol.Destinations, req.Destinations, "destination")
	if err != nil {
		return nil, err
	}
	kinds, err := pol.Artifacts.ArtifactSet()
	if err != nil {
		return nil, err
	}
	part, err := parseShard(req.Shard)
	if err != nil {
		return nil, err
	}
	if req.Trigger == "" {
		req.Trigger = TriggerManual
	}
	start := nowUTC()
	runID := req.RunID
	if runID == "" {
		runID = model.NewID(start)
	}
	res := &RunResult{RunID: runID, Policy: pol.Name, Trigger: req.Trigger, Status: StatusRunning, DryRun: req.DryRun, StartedAt: start, Tags: req.Tags, Shard: req.Shard,
		Full: req.Full || len(req.Tags) > 0} // a run with its own tags is meant to leave tagged snapshots behind
	whole := wholePolicy(req)
	if whole {
		release, ok, err := e.lockRun(pol, part)
		switch {
		case err != nil:
			e.log.Warn("could not check for another run of this policy", "policy", pol.Name, "error", err.Error())
		case !ok:
			return e.skipRun(pol, res), nil
		default:
			defer release()
		}
	}
	if pol.RunTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, pol.RunTimeout.D())
		defer cancel()
	}
	e.emit(Event{Type: EvRunStart, RunID: runID, Policy: pol.Name, Message: fmt.Sprintf("backup run %s of policy %s started (%s)", runID, pol.Name, req.Trigger)})

	// Sources are read under a capture guard (read-only, and every unit and
	// URL read is recorded as protected). Destination writes (git-remote
	// replicas) run under a write guard that can never reach a protected
	// source.
	capCtx := guard.WithGuard(ctx, guard.NewCapture(e.ledger, runID))
	wg := guard.New(guard.Write, e.ledger, runID)
	if err := wg.Protect(false, e.configuredScopes()...); err != nil {
		return nil, err
	}
	ctx = guard.WithGuard(ctx, wg)
	units, derrs := e.discoverUnits(capCtx, sources, req.Units)
	res.Errors = append(res.Errors, derrs...)
	// A unit asked for by name that is not found is an error, not an
	// empty success.
	for _, g := range unmatchedFilters(units, req.Units) {
		res.Errors = append(res.Errors, fmt.Sprintf("unit filter %q matched no discovered unit (give a unit key, or an owner/name glob in which * does not match \"/\"; Azure DevOps owners are org/project)", g))
	}
	// Every source is protected, including those of other shards.
	err = e.protectUnits(capCtx, units)
	all := units
	units = part.of(all)
	if part.count > 1 {
		e.emit(Event{Type: EvDiscover, RunID: runID, Policy: pol.Name, Message: fmt.Sprintf("shard %s has %d of %d units", req.Shard, len(units), len(all)),
			Fields: map[string]any{"units": len(units)}})
	}
	res.Stats.UnitsTotal = len(units)
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		res.Status = StatusFailed
		return e.finishRun(ctx, pol, res), nil
	}

	if req.DryRun {
		for _, d := range units {
			res.Units = append(res.Units, UnitResult{UnitKey: d.unit.Key(), Unit: d.unit, Status: StatusSkipped, SkipReason: "dry run"})
		}
		res.Stats.UnitsSkipped = len(units)
		return e.finishRun(ctx, pol, res), nil
	}

	// Open destinations up front so configuration problems fail fast.
	opened := map[string]*destination{}
	for _, name := range dests {
		d, err := e.destination(ctx, name)
		if err != nil {
			res.Errors = append(res.Errors, redact.Error(err))
			continue
		}
		opened[name] = d
	}
	if len(opened) == 0 {
		res.Errors = append(res.Errors, "no destination could be opened")
		res.Status = StatusFailed
		return e.finishRun(ctx, pol, res), nil
	}

	det := e.newChangeDetector(capCtx, pol, units, kinds, opened, res.Full)
	if whole && part.first() && len(derrs) == 0 {
		e.compareUnits(pol, res, all, det.newest)
	}
	confirmed := confirmations{}
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(pol.Concurrency)
	for _, d := range units {
		g.Go(func() error {
			state := det.observe(guard.WithGuard(gctx, guard.NewCapture(e.ledger, runID)), d)
			pending := det.pending(d.unit.Key(), state, opened)
			var ur UnitResult
			if len(pending) == 0 {
				ur = e.unchangedUnit(pol, res, d)
			} else {
				ur = e.backupUnitWithRetry(gctx, pol, res, d, kinds, pending, req.Tags, state.digest, det.previous(d.unit.Key()))
			}
			mu.Lock()
			defer mu.Unlock()
			res.Units = append(res.Units, ur)
			for name := range opened {
				if _, p := pending[name]; !p {
					if confirmed[name] == nil {
						confirmed[name] = map[string]confirmation{}
					}
					confirmed[name][ur.UnitKey] = confirmation{SnapshotID: det.newest[name][ur.UnitKey].ID, At: start}
				}
			}
			return nil
		})
	}
	_ = g.Wait()
	det.report()
	sort.Slice(res.Units, func(i, j int) bool { return res.Units[i].UnitKey < res.Units[j].UnitKey })
	if err := e.saveConfirmations(context.WithoutCancel(ctx), pol.Name, confirmed); err != nil {
		e.log.Warn("could not record unchanged repositories; drills may report them as old", "policy", pol.Name, "error", err.Error())
	}

	if config.BoolOr(pol.Retention.Prune, true) && ctx.Err() == nil {
		prs, err := e.prune(ctx, PruneRequest{Policy: pol.Name, Destinations: keys(opened)}, part)
		if err != nil {
			res.Errors = append(res.Errors, "prune: "+redact.Error(err))
		}
		res.Pruned = prs
	}
	for _, name := range keys(opened) {
		if ctx.Err() != nil {
			break
		}
		if err := e.maintain(ctx, name, opened[name]); err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("maintenance of destination %s: %s", name, redact.Error(err)))
		}
	}
	return e.finishRun(ctx, pol, res), nil
}

// skipRun ends a run that found another one of the same policy in progress.
func (e *Engine) skipRun(pol *config.Policy, res *RunResult) *RunResult {
	res.FinishedAt, res.Status = nowUTC(), StatusSkipped
	res.SkipReason = "another run of this policy is still in progress"
	e.emit(Event{Type: EvRunDone, Level: "warn", RunID: res.RunID, Policy: pol.Name,
		Message: fmt.Sprintf("backup run %s skipped: %s", res.RunID, res.SkipReason), Fields: map[string]any{"status": string(res.Status)}})
	return res
}

func keys(m map[string]*destination) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (e *Engine) finishRun(ctx context.Context, pol *config.Policy, res *RunResult) *RunResult {
	res.FinishedAt = nowUTC()
	for _, u := range res.Units {
		switch u.Status {
		case StatusSuccess:
			res.Stats.UnitsSucceeded++
		case StatusFailed:
			res.Stats.UnitsFailed++
		case StatusUnchanged:
			res.Stats.UnitsUnchanged++
		}
		res.Stats.Snapshots += len(u.Snapshots)
		res.Stats.BytesUploaded += u.Bytes
		res.Stats.Warnings += len(u.Warnings)
	}
	ok := res.Stats.UnitsSucceeded + res.Stats.UnitsUnchanged
	if res.Status != StatusFailed {
		switch {
		case ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled):
			res.Status = StatusCancelled
		case res.DryRun:
			res.Status = StatusSuccess
			if len(res.Errors) > 0 {
				res.Status = StatusPartial
			}
		case res.Stats.UnitsFailed == 0 && len(res.Errors) == 0:
			res.Status = StatusSuccess
		case ok > 0:
			res.Status = StatusPartial
		default:
			res.Status = StatusFailed
		}
	}
	dur := res.FinishedAt.Sub(res.StartedAt)
	lvl := "info"
	if res.Status != StatusSuccess {
		lvl = "error"
		if res.Status == StatusPartial {
			lvl = "warn"
		}
	}
	msg := fmt.Sprintf("backup run %s finished: %s (%d/%d units ok, %d unchanged, %d snapshots, %s)", res.RunID, res.Status, ok, res.Stats.UnitsTotal, res.Stats.UnitsUnchanged, res.Stats.Snapshots, dur.Round(time.Second))
	if res.DryRun {
		msg = fmt.Sprintf("backup dry run %s finished: %d units would be backed up, nothing written (%s)", res.RunID, res.Stats.UnitsTotal, dur.Round(time.Second))
	}
	e.emit(Event{Type: EvRunDone, Level: lvl, RunID: res.RunID, Policy: res.Policy,
		Message: msg,
		Fields: map[string]any{
			"status": string(res.Status), "durationSec": dur.Seconds(), "unitsTotal": res.Stats.UnitsTotal,
			"unitsSucceeded": res.Stats.UnitsSucceeded, "unitsUnchanged": res.Stats.UnitsUnchanged, "unitsFailed": res.Stats.UnitsFailed, "bytesUploaded": res.Stats.BytesUploaded,
		}})
	if !res.DryRun {
		e.notifyRun(context.WithoutCancel(ctx), pol, res)
	}
	return res
}

func (e *Engine) notifyRun(ctx context.Context, pol *config.Policy, res *RunResult) {
	ev := notify.Event{
		Time: res.FinishedAt, Policy: pol.Name, RunID: res.RunID,
		Facts: []notify.Fact{
			{Name: "Units", Value: fmt.Sprintf("%d backed up / %d unchanged / %d failed / %d total", res.Stats.UnitsSucceeded, res.Stats.UnitsUnchanged, res.Stats.UnitsFailed, res.Stats.UnitsTotal)},
			{Name: "Snapshots", Value: fmt.Sprint(res.Stats.Snapshots)},
			{Name: "Uploaded", Value: humanBytes(res.Stats.BytesUploaded)},
			{Name: "Duration", Value: res.FinishedAt.Sub(res.StartedAt).Round(time.Second).String()},
			{Name: "Trigger", Value: res.Trigger},
		},
	}
	switch res.Status {
	case StatusSuccess:
		ev.Type, ev.Severity = notify.EventSuccess, "info"
		ev.Title = fmt.Sprintf("bilge-pump: backup %s succeeded", pol.Name)
	case StatusPartial:
		ev.Type, ev.Severity = notify.EventPartial, "warning"
		ev.Title = fmt.Sprintf("bilge-pump: backup %s partially failed", pol.Name)
	default:
		ev.Type, ev.Severity = notify.EventFailure, "error"
		ev.Title = fmt.Sprintf("bilge-pump: backup %s %s", pol.Name, res.Status)
	}
	ev.Summary = fmt.Sprintf("Run %s finished with status %s.", res.RunID, res.Status)
	for _, u := range res.Units {
		if u.Status == StatusFailed {
			ev.Failures = append(ev.Failures, u.UnitKey+": "+u.Error)
		}
	}
	ev.Failures = append(ev.Failures, res.Errors...)
	if e.pubURL != "" {
		ev.URL = strings.TrimRight(e.pubURL, "/") + "/runs/" + res.RunID
	}
	if res.Stats.Warnings > 0 && res.Status == StatusSuccess {
		w := ev
		w.Type, w.Severity = notify.EventWarning, "warning"
		w.Title = fmt.Sprintf("bilge-pump: backup %s succeeded with %d warnings", pol.Name, res.Stats.Warnings)
		e.dispatch(ctx, pol.Notifications, w)
	}
	e.dispatch(ctx, pol.Notifications, ev)
	e.notifySourceAlerts(ctx, pol, res, ev)
}

func (e *Engine) dispatch(ctx context.Context, names []string, ev notify.Event) {
	if e.notifier == nil || len(names) == 0 {
		return
	}
	for _, err := range e.notifier.Notify(ctx, names, ev) {
		e.log.Warn("notification failed", "error", redact.Error(err))
	}
}

// backupUnitWithRetry captures a unit and writes it to dests. state is the
// source state observed beforehand ("" when unknown), prev the unit's newest
// snapshot (zero when there is none).
func (e *Engine) backupUnitWithRetry(ctx context.Context, pol *config.Policy, run *RunResult, d discovered, kinds model.ArtifactSet, dests map[string]*destination, tags map[string]string, state string, prev model.SnapshotInfo) UnitResult {
	var ur UnitResult
	// A retry only writes to destinations that have not succeeded yet:
	// rewriting the others would add snapshots, which on immutable storage
	// cannot be pruned until their retention ends.
	pending := maps.Clone(dests)
	written := map[string]string{}
	var bytes int64
	finish := func() UnitResult {
		ur.Snapshots, ur.Bytes = written, bytes
		return ur
	}
	for attempt := 0; attempt <= pol.Retries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(1<<uint(attempt-1))*5*time.Second + time.Duration(rand.Int64N(int64(2*time.Second))) //nolint:gosec // retry jitter, not security-sensitive
			e.emit(Event{Type: EvWarning, Level: "warn", RunID: run.RunID, Policy: pol.Name, UnitKey: d.unit.Key(),
				Message: fmt.Sprintf("retrying unit in %s (attempt %d/%d, destinations %s): %s", backoff.Round(time.Second), attempt+1, pol.Retries+1, strings.Join(keys(pending), ", "), ur.Error)})
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return finish()
			}
		}
		ur = e.backupUnit(ctx, pol, run, d, kinds, pending, tags, state, prev)
		for name, id := range ur.Snapshots {
			written[name] = id
			delete(pending, name)
		}
		bytes += ur.Bytes
		if ur.Status != StatusFailed || ctx.Err() != nil || len(pending) == 0 {
			break
		}
	}
	return finish()
}

func (e *Engine) backupUnit(ctx context.Context, pol *config.Policy, run *RunResult, d discovered, kinds model.ArtifactSet, dests map[string]*destination, tags map[string]string, state string, prev model.SnapshotInfo) (ur UnitResult) {
	u := d.unit
	ur = UnitResult{UnitKey: u.Key(), Unit: u, Status: StatusRunning, Snapshots: map[string]string{}}
	start := time.Now()
	defer func() {
		ur.DurationSec = time.Since(start).Seconds()
		lvl := "info"
		if ur.Status == StatusFailed {
			lvl = "error"
		}
		e.emit(Event{Type: EvUnitDone, Level: lvl, RunID: run.RunID, Policy: pol.Name, UnitKey: ur.UnitKey,
			Message: fmt.Sprintf("%s: %s", u.DisplayName(), ur.Status),
			Fields:  map[string]any{"status": string(ur.Status), "durationSec": ur.DurationSec, "bytes": ur.Bytes, "error": ur.Error}})
	}()
	if pol.UnitTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, pol.UnitTimeout.D())
		defer cancel()
	}
	e.emit(Event{Type: EvUnitStart, RunID: run.RunID, Policy: pol.Name, UnitKey: ur.UnitKey, Message: "backing up " + u.DisplayName()})

	ws := e.workspaceDir(u)
	if err := os.MkdirAll(ws, 0o700); err != nil {
		ur.Status, ur.Error = StatusFailed, err.Error()
		return ur
	}
	fl, err := lock.LockFile(ctx, ws+".lock")
	if err != nil {
		ur.Status, ur.Error = StatusFailed, fmt.Sprintf("locking workspace: %v", err)
		return ur
	}
	defer func() { _ = fl.Unlock() }()

	m, err := e.capture(guard.WithGuard(ctx, guard.NewCapture(e.ledger, run.RunID)), pol, run, d, kinds, ws)
	if err != nil {
		ur.Status, ur.Error = StatusFailed, redact.Error(err)
		return ur
	}
	ur.Warnings = m.Warnings
	ur.Skipped = m.Skipped
	if kinds.Has(model.ArtifactGit) {
		ur.Changes = e.refChanges(ctx, prev, m, filepath.Join(ws, model.WorkspaceRepoDir))
	}

	snapTags := map[string]string{model.TagRun: run.RunID, model.TagPolicy: pol.Name, model.TagSource: d.source, model.TagTrigger: run.Trigger, model.TagHost: e.hostname, model.TagToolVersion: version.Current()}
	if state != "" && completeCapture(m) {
		snapTags[model.TagSourceState] = state
	}
	for k, v := range pol.Tags {
		snapTags["user."+k] = v
	}
	for k, v := range tags {
		snapTags["user."+k] = v
	}
	var failed []string
	for _, name := range keys(dests) {
		dst := dests[name]
		e.emit(Event{Type: EvUnitPhase, RunID: run.RunID, Policy: pol.Name, UnitKey: ur.UnitKey, Destination: name, Message: "writing snapshot to " + name, Fields: map[string]any{"phase": "write"}})
		wr := format.WriteRequest{Workspace: ws, Manifest: m, Tags: snapTags, Time: m.CapturedAt}
		if im := dst.cfg.Immutability; im.Mode == "governance" || im.Mode == "compliance" {
			wr.RetainUntil = m.CapturedAt.Add(im.Period.D())
			wr.Retention = storage.RetentionMode(im.Mode)
		}
		wr.LegalHold = dst.cfg.Immutability.LegalHold
		info, err := dst.format.Write(ctx, wr)
		if err != nil {
			failed = append(failed, fmt.Sprintf("%s: %s", name, redact.Error(err)))
			continue
		}
		if config.BoolOr(pol.Verify.AfterWrite, true) {
			if err := e.checkWritten(ctx, dst, info, m); err != nil {
				failed = append(failed, fmt.Sprintf("%s: post-write verification failed: %s", name, redact.Error(err)))
				continue
			}
		}
		ur.Snapshots[name] = info.ID
		ur.Bytes += info.Size
		e.emit(Event{Type: EvSnapshot, RunID: run.RunID, Policy: pol.Name, UnitKey: ur.UnitKey, Destination: name, Message: fmt.Sprintf("snapshot %s written (%s)", info.ID, humanBytes(info.Size)), Fields: map[string]any{"bytes": info.Size, "snapshotId": info.ID}})
	}
	if len(failed) > 0 {
		ur.Status, ur.Error = StatusFailed, strings.Join(failed, "; ")
		return ur
	}
	ur.Status = StatusSuccess
	return ur
}

// checkWritten re-reads snapshot metadata and compares refs with the manifest.
func (e *Engine) checkWritten(ctx context.Context, d *destination, info model.SnapshotInfo, m *model.UnitManifest) error {
	got, err := d.format.Get(ctx, info.ID)
	if err != nil {
		return err
	}
	if got.Refs == nil {
		return nil // format does not expose refs without materializing
	}
	if d.cfg.Format == "git-remote" {
		return nil // remote may carry refs outside the mirrored set
	}
	for ref, oid := range m.Refs {
		if got.Refs[ref] != oid {
			return fmt.Errorf("ref %s: stored %q, expected %q", ref, got.Refs[ref], oid)
		}
	}
	if len(got.Refs) != len(m.Refs) {
		return fmt.Errorf("stored %d refs, expected %d", len(got.Refs), len(m.Refs))
	}
	return nil
}

// capture updates the unit workspace and writes its manifest.
func (e *Engine) capture(ctx context.Context, pol *config.Policy, run *RunResult, d discovered, kinds model.ArtifactSet, ws string) (*model.UnitManifest, error) {
	runID := run.RunID
	u := d.unit
	caps := d.prov.Capabilities()
	m := &model.UnitManifest{FormatVersion: model.ManifestFormatVersion, Unit: u, CapturedAt: nowUTC(), ToolVersion: version.Current(), RunID: runID}
	phase := func(p string) {
		e.emit(Event{Type: EvUnitPhase, RunID: runID, UnitKey: u.Key(), Message: p, Fields: map[string]any{"phase": p}})
	}

	hasGit := (u.Type == model.UnitRepo || u.Type == model.UnitGist) && u.Repo != nil && u.Repo.CloneURL != ""
	if hasGit && kinds.Has(model.ArtifactGit) {
		creds, err := d.prov.GitCredentials(ctx, u)
		if err != nil {
			return nil, fmt.Errorf("git credentials: %w", err)
		}
		phase("fetch")
		opts := gitx.MirrorOptions{Credentials: creds}
		if !kinds.Has(model.ArtifactPullRefs) {
			opts.ExcludeRefPrefixes = pullRefPrefixes
		}
		repoDir := filepath.Join(ws, model.WorkspaceRepoDir)
		empty := false
		if err := e.git.Mirror(ctx, u.Repo.CloneURL, repoDir, opts); err != nil {
			if !errors.Is(err, gitx.ErrEmptyRepository) {
				return nil, fmt.Errorf("mirroring repository: %w", err)
			}
			empty = true
			m.Warnings = append(m.Warnings, "repository is empty")
		}
		refs, err := e.git.ListRefs(ctx, repoDir)
		if err != nil {
			return nil, fmt.Errorf("listing refs: %w", err)
		}
		m.Refs = refMap(refs)
		if head, err := e.git.Head(ctx, repoDir); err == nil {
			m.HeadRef = head
		}
		if of, err := e.git.ObjectFormat(ctx, repoDir); err == nil {
			m.GitObjectFormat = of
		}
		size, _ := dirSize(repoDir)
		m.Artifacts = append(m.Artifacts, model.ArtifactEntry{Kind: model.ArtifactGit, Path: model.WorkspaceRepoDir, Count: len(refs), Bytes: size})
		if kinds.Has(model.ArtifactPullRefs) {
			n := 0
			for _, r := range refs {
				if strings.HasPrefix(r.Name, "refs/pull/") {
					n++
				}
			}
			m.Artifacts = append(m.Artifacts, model.ArtifactEntry{Kind: model.ArtifactPullRefs, Path: model.WorkspaceRepoDir, Count: n})
		}

		if kinds.Has(model.ArtifactLFS) && !empty {
			switch {
			case !config.BoolOr(e.cfg.Git.LFS, true):
				m.Skipped = append(m.Skipped, model.SkippedArtifact{Kind: model.ArtifactLFS, Reason: "disabled by git.lfs"})
			case !e.git.Capabilities().LFS:
				m.Skipped = append(m.Skipped, model.SkippedArtifact{Kind: model.ArtifactLFS, Reason: "git-lfs is not available to the " + e.git.Name() + " git engine"})
			default:
				phase("lfs")
				lfsDir := filepath.Join(ws, model.WorkspaceLFSDir)
				st, err := e.git.LFSFetchAll(ctx, repoDir, u.Repo.CloneURL, lfsDir, creds)
				if err != nil {
					m.Warnings = append(m.Warnings, "LFS fetch failed: "+redact.Error(err))
					m.Skipped = append(m.Skipped, model.SkippedArtifact{Kind: model.ArtifactLFS, Reason: reasonFetchFailed})
				} else {
					m.LFSObjects, m.LFSBytes = st.Objects, st.Bytes
					m.Artifacts = append(m.Artifacts, model.ArtifactEntry{Kind: model.ArtifactLFS, Path: model.WorkspaceLFSDir, Count: st.Objects, Bytes: st.Bytes})
				}
			}
		}

		if kinds.Has(model.ArtifactWiki) && capturesWiki(u) {
			phase("wiki")
			wikiDir := filepath.Join(ws, model.WorkspaceWikiDir)
			if err := e.git.Mirror(ctx, u.Repo.WikiURL, wikiDir, gitx.MirrorOptions{Credentials: creds}); err != nil {
				if errors.Is(err, gitx.ErrEmptyRepository) {
					_ = os.RemoveAll(wikiDir)
				} else {
					// Uninitialized wikis are reported as "not found" by most platforms.
					_ = os.RemoveAll(wikiDir)
					m.Skipped = append(m.Skipped, model.SkippedArtifact{Kind: model.ArtifactWiki, Reason: reasonWikiUnavailable + redact.Error(err)})
				}
			} else if wrefs, err := e.git.ListRefs(ctx, wikiDir); err == nil {
				m.WikiRefs = refMap(wrefs)
				size, _ := dirSize(wikiDir)
				m.Artifacts = append(m.Artifacts, model.ArtifactEntry{Kind: model.ArtifactWiki, Path: model.WorkspaceWikiDir, Count: len(wrefs), Bytes: size})
			}
		}

		if config.BoolOr(pol.Verify.Fsck, true) && !empty {
			phase("fsck")
			fr, err := e.git.Fsck(ctx, repoDir)
			if err != nil {
				return nil, fmt.Errorf("fsck: %w", err)
			}
			ok := fr.OK
			m.FsckPassed = &ok
			if !fr.OK {
				return nil, fmt.Errorf("git fsck reported problems: %s", strings.Join(fr.Problems, "; "))
			}
		}
	}

	// Platform metadata.
	// Kinds the provider does not support at all (e.g. work items on GitHub)
	// are silently ignored; kinds it supports but cannot capture for this
	// unit are reported by the provider through MetadataWriter.Skip.
	meta := model.ArtifactSet{}
	for k := range kinds {
		if !isGitKind(k) && caps.Backup.Has(k) {
			meta[k] = true
		}
	}
	m.MetadataFullAt = m.CapturedAt
	ww, err := provider.NewWorkspaceWriterReusing(ws, func(prev *model.UnitManifest) bool { return !run.Full && reusable(pol, prev, m) })
	if err != nil {
		return nil, err
	}
	if prev := ww.Previous(); prev != nil {
		m.MetadataFullAt = prev.FullAt()
	}
	if len(meta) > 0 {
		phase("metadata")
		if err := d.prov.Export(ctx, u, meta, ww); err != nil {
			return nil, fmt.Errorf("exporting metadata: %w", err)
		}
	}
	if err := ww.Finish(); err != nil {
		return nil, err
	}
	entries, skipped, warnings := ww.Result()
	m.Artifacts = append(m.Artifacts, entries...)
	m.Skipped = append(m.Skipped, skipped...)
	m.Warnings = append(m.Warnings, warnings...)
	for i := range m.Warnings {
		m.Warnings[i] = redact.String(m.Warnings[i])
	}
	for _, n := range ww.UnavailableNotes() {
		m.Unavailable = append(m.Unavailable, redact.String(n))
	}
	if err := model.WriteManifest(ws, m); err != nil {
		return nil, fmt.Errorf("writing manifest: %w", err)
	}
	return m, nil
}

func refMap(refs []gitx.Ref) map[string]string {
	m := make(map[string]string, len(refs))
	for _, r := range refs {
		m[r.Name] = r.Target
	}
	return m
}

func dirSize(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n, err
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// protectUnits records discovered units as protected backup sources in the
// write-guard ledger, so no later run can write to them.
func (e *Engine) protectUnits(ctx context.Context, ds []discovered) error {
	g := guard.FromContext(ctx)
	if g == nil || len(ds) == 0 {
		return nil
	}
	// Each unit is an input; so is everything inside it (a protected org or
	// project protects what it contains). What a unit merely sits in is an
	// input only when it is itself backed up or configured as a source
	// scope (configuredScopes): backing up two projects of an organization
	// does not make the rest of that organization off-limits.
	rs := make([]guard.Resource, 0, len(ds))
	for _, d := range ds {
		rs = append(rs, e.unitScopes(d.unit)...)
	}
	if err := g.Protect(true, rs...); err != nil {
		return fmt.Errorf("recording backup sources in the write-guard ledger: %w", err)
	}
	return nil
}
