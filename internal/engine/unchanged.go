package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
	"github.com/bogware/bilge-pump/internal/version"
)

// changeDetector decides, per unit and destination, whether the newest
// snapshot already holds the source's current state.
//
// Decisions rest on what the destinations contain, never on a local record
// of past runs: a snapshot that was deleted, or that never got written, is
// simply not there to match. That also makes an interrupted run resumable.
type changeDetector struct {
	e *Engine
	// skip is false when every unit has to be captured.
	skip      bool
	fullEvery time.Duration
	kinds     model.ArtifactSet
	lister    gitx.RemoteLister
	// prints holds provider fingerprints by unit key.
	prints map[string]string
	// newest maps destination -> unit key -> newest snapshot of the policy.
	newest map[string]map[string]model.SnapshotInfo
	now    time.Time

	mu       sync.Mutex
	unlisted int // repositories whose refs could not be listed
	firstErr error
}

// newChangeDetector loads the newest snapshots and, unless full is set, the
// fingerprints of the sources. ctx must carry a capture guard.
func (e *Engine) newChangeDetector(ctx context.Context, pol *config.Policy, units []discovered, kinds model.ArtifactSet, dests map[string]*destination, full bool) *changeDetector {
	lister, _ := e.git.(gitx.RemoteLister)
	c := &changeDetector{e: e, skip: !full, fullEvery: pol.Incremental.FullEvery.D(), kinds: kinds, lister: lister,
		prints: map[string]string{}, newest: map[string]map[string]model.SnapshotInfo{}, now: nowUTC()}

	for _, name := range keys(dests) {
		list, err := dests[name].format.List(ctx, model.SnapshotFilter{Tags: map[string]string{model.TagPolicy: pol.Name}})
		if err != nil {
			e.log.Warn("could not list existing snapshots; every repository is captured", "destination", name, "error", redact.Error(err))
			continue
		}
		byUnit := map[string]model.SnapshotInfo{}
		for _, s := range latestPerUnit(list) {
			byUnit[s.UnitKey] = s
		}
		c.newest[name] = byUnit
	}
	if lister == nil || !config.BoolOr(pol.Incremental.SkipUnchanged, true) {
		c.lister, c.skip = nil, false
		return c
	}

	bySource := map[string][]model.Unit{}
	provs := map[string]provider.Provider{}
	for _, d := range units {
		if !skippableUnit(d.unit) || !c.needsFingerprint(d.prov) {
			continue
		}
		bySource[d.source] = append(bySource[d.source], d.unit)
		provs[d.source] = d.prov
	}
	for _, src := range slices.Sorted(maps.Keys(bySource)) {
		fp, ok := provs[src].(provider.Fingerprinter)
		if !ok {
			continue
		}
		got, err := fp.Fingerprints(ctx, bySource[src], kinds)
		if err != nil {
			e.log.Warn("could not check some repositories for changes; they are captured in full", "source", src, "error", redact.Error(err))
		}
		maps.Copy(c.prints, got)
	}
	return c
}

// previous returns the newest snapshot of a unit at any destination.
func (c *changeDetector) previous(unitKey string) model.SnapshotInfo {
	var out model.SnapshotInfo
	for _, name := range slices.Sorted(maps.Keys(c.newest)) {
		if s, ok := c.newest[name][unitKey]; ok && s.Time.After(out.Time) {
			out = s
		}
	}
	return out
}

// skippableUnit reports whether changes to u can be detected. Organization,
// project and gist units have no cheap signal and are always captured.
func skippableUnit(u model.Unit) bool {
	return u.Type == model.UnitRepo && u.Repo != nil && u.Repo.CloneURL != ""
}

func isGitKind(k model.ArtifactKind) bool {
	switch k {
	case model.ArtifactGit, model.ArtifactPullRefs, model.ArtifactLFS, model.ArtifactWiki:
		return true
	}
	return false
}

// needsFingerprint reports whether the run captures platform metadata from
// p, so that comparing git refs alone is not enough.
func (c *changeDetector) needsFingerprint(p provider.Provider) bool {
	caps := p.Capabilities().Backup
	for k := range c.kinds {
		if !isGitKind(k) && caps.Has(k) {
			return true
		}
	}
	return false
}

// sourceState is what a unit's source looked like just before a capture.
type sourceState struct {
	digest string // "" when the state could not be determined
	refs   map[string]string
}

// observe returns the current state of a unit's source. It is taken before
// the capture: a change made while capturing then shows up as a difference
// in the next run.
func (c *changeDetector) observe(ctx context.Context, d discovered) sourceState {
	if c.lister == nil || !skippableUnit(d.unit) {
		return sourceState{}
	}
	fp := ""
	if c.needsFingerprint(d.prov) {
		if fp = c.prints[d.unit.Key()]; fp == "" {
			return sourceState{}
		}
	}
	creds, err := d.prov.GitCredentials(ctx, d.unit)
	if err != nil {
		return sourceState{}
	}
	list := func(url string) (map[string]string, error) {
		refs, err := c.lister.LsRemote(ctx, url, creds)
		if err != nil {
			return nil, err
		}
		if !c.kinds.Has(model.ArtifactPullRefs) {
			refs = slices.DeleteFunc(refs, func(r gitx.Ref) bool { return gitx.HasRefPrefix(r.Name, pullRefPrefixes) })
		}
		return refMap(refs), nil
	}
	refs, err := list(d.unit.Repo.CloneURL)
	if err != nil {
		c.e.log.Debug("could not list remote refs", "unit", d.unit.Key(), "error", redact.Error(err))
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.unlisted++; c.firstErr == nil {
			c.firstErr = err
		}
		return sourceState{}
	}
	// An uninitialized wiki is reported as missing; that is a state too.
	var wiki map[string]string
	if c.kinds.Has(model.ArtifactWiki) && capturesWiki(d.unit) {
		wiki, _ = list(d.unit.Repo.WikiURL)
	}
	info := *d.unit.Repo
	info.SizeKB, info.PushedAt, info.Language = 0, time.Time{}, "" // vary without a change worth capturing
	kinds := make([]string, 0, len(c.kinds))
	for k := range c.kinds {
		kinds = append(kinds, string(k))
	}
	slices.Sort(kinds)
	b, err := json.Marshal(map[string]any{
		"v": 1, "tool": version.Current(), "kinds": kinds, "lfs": config.BoolOr(c.e.cfg.Git.LFS, true),
		"repo": info, "refs": refs, "wiki": wiki, "metadata": fp,
	})
	if err != nil {
		return sourceState{}
	}
	sum := sha256.Sum256(b)
	return sourceState{digest: hex.EncodeToString(sum[:]), refs: refs}
}

// pending returns the destinations that need a new snapshot of the unit. A
// destination is left out only if its newest snapshot was taken from the
// same source state and really holds the refs the source has now; a write
// that failed verification does not.
func (c *changeDetector) pending(unitKey string, state sourceState, dests map[string]*destination) map[string]*destination {
	if !c.skip || state.digest == "" {
		return dests
	}
	out := map[string]*destination{}
	for name, d := range dests {
		s, ok := c.newest[name][unitKey]
		if !ok || s.Tags[model.TagSourceState] != state.digest || (d.cfg.Format != "git-remote" && !maps.Equal(s.Refs, state.refs)) || refreshDue(unitKey, s.Time, c.now, refreshPeriod(c.fullEvery, d.cfg.Immutability)) {
			out[name] = d
		}
	}
	return out
}

// report warns once per run about repositories that could not be checked.
func (c *changeDetector) report() {
	if c.unlisted > 0 {
		c.e.log.Warn("could not list the refs of some repositories to check them for changes; they are captured in full", "repositories", c.unlisted, "firstError", redact.Error(c.firstErr))
	}
}

// refreshPeriod caps fullEvery at half the lock period, so the newest
// snapshot of an unchanged unit never loses its lock.
func refreshPeriod(fullEvery time.Duration, im config.Immutability) time.Duration {
	if (im.Mode == "governance" || im.Mode == "compliance") && im.Period > 0 {
		return min(fullEvery, im.Period.D()/2)
	}
	return fullEvery
}

// refreshDue reports whether an unchanged unit is due for a full capture.
// Time is cut into periods that start at a different moment for each unit,
// and a unit is due in the first run after its boundary. Refreshes of
// thousands of units therefore spread over the period instead of all landing
// in one run, and no snapshot gets older than period plus one run interval.
func refreshDue(unitKey string, last, now time.Time, period time.Duration) bool {
	if period <= 0 || now.Sub(last) >= period {
		return true
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(unitKey))
	phase := int64(h.Sum64() % uint64(period)) //nolint:gosec // period is positive
	slot := func(t time.Time) int64 { return (t.UnixNano() + phase) / int64(period) }
	return slot(last) != slot(now)
}

// reusable reports whether the capture now may take the details of items
// with an unchanged revision from prev, the unit's last capture.
func reusable(pol *config.Policy, prev, now *model.UnitManifest) bool {
	return config.BoolOr(pol.Incremental.SkipUnchanged, true) &&
		prev.ToolVersion == now.ToolVersion && prev.Unit.Key() == now.Unit.Key() && prev.Unit.ID == now.Unit.ID &&
		!prev.MetadataFullAt.IsZero() && !now.CapturedAt.Before(prev.CapturedAt) &&
		!refreshDue(now.Unit.Key(), prev.MetadataFullAt, now.CapturedAt, pol.Incremental.FullEvery.D())
}

// completeCapture reports whether m holds everything the source state
// stands for. A snapshot of an incomplete capture must not be kept as
// "unchanged": the next run has to try again.
func completeCapture(m *model.UnitManifest) bool {
	for _, s := range m.Skipped {
		if (s.Kind == model.ArtifactLFS && s.Reason == reasonFetchFailed) ||
			(s.Kind == model.ArtifactWiki && strings.HasPrefix(s.Reason, reasonWikiUnavailable) && !strings.Contains(strings.ToLower(s.Reason), "not found")) {
			return false
		}
	}
	return true
}

// unchangedUnit is the result for a unit that needs no new snapshot.
func (e *Engine) unchangedUnit(pol *config.Policy, run *RunResult, d discovered) UnitResult {
	ur := UnitResult{UnitKey: d.unit.Key(), Unit: d.unit, Status: StatusUnchanged, SkipReason: "unchanged since the newest snapshot"}
	e.emit(Event{Type: EvUnitDone, Level: "info", RunID: run.RunID, Policy: pol.Name, UnitKey: ur.UnitKey,
		Message: fmt.Sprintf("%s: %s", d.unit.DisplayName(), ur.Status),
		Fields:  map[string]any{"status": string(ur.Status), "durationSec": 0.0, "bytes": int64(0), "error": ""}})
	return ur
}

// ----------------------------------------------------------------------------
// Confirmations
// ----------------------------------------------------------------------------

// confirmation records that a run found a unit unchanged since a snapshot.
// Drills use it so that a quiet repository is not reported as stale. It
// never influences what gets backed up.
type confirmation struct {
	SnapshotID string    `json:"snapshotId"`
	At         time.Time `json:"at"`
}

// confirmations maps destination -> unit key -> confirmation.
type confirmations map[string]map[string]confirmation

func (e *Engine) confirmationsPath(policy string) string {
	return filepath.Join(e.cfg.Workspace.CacheDir, "state", "unchanged-"+model.SanitizeKeySegment(policy)+".json")
}

// loadConfirmations returns nil when there is no record, for example when
// the cache directory does not survive between runs.
func (e *Engine) loadConfirmations(policy string) confirmations {
	var c confirmations
	e.readState(e.confirmationsPath(policy), &c)
	return c
}

func (e *Engine) saveConfirmations(ctx context.Context, policy string, add confirmations) error {
	// Parallel shards update the same file.
	if fl, err := lock.LockFile(ctx, e.confirmationsPath(policy)+".lock"); err == nil {
		defer func() { _ = fl.Unlock() }()
	}
	c := e.loadConfirmations(policy)
	if c == nil {
		c = confirmations{}
	}
	for dest, units := range add {
		if c[dest] == nil {
			c[dest] = map[string]confirmation{}
		}
		maps.Copy(c[dest], units)
	}
	return writeState(e.confirmationsPath(policy), c)
}

// readState reads a JSON record of earlier runs into v. These records only
// affect reporting, so one that is missing or damaged counts as empty.
func (e *Engine) readState(path string, v any) {
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, v)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.log.Warn("ignoring an unreadable record of earlier runs", "file", filepath.Base(path), "error", err.Error())
	}
}

func writeState(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // gone after the rename
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// checkAge fails a drill check whose snapshot is older than the policy
// allows, counting from the last run that found the source unchanged.
func checkAge(pol *config.Policy, c *SnapshotCheck, conf confirmations, now time.Time) {
	limit := pol.Drill.MaxAge.D()
	if limit <= 0 {
		return
	}
	age := time.Duration(c.AgeHours * float64(time.Hour))
	if u, ok := conf[c.Destination][c.UnitKey]; ok && u.SnapshotID == c.SnapshotID {
		c.ConfirmedAt = u.At
		age = min(age, now.Sub(u.At))
	} else if conf == nil && config.BoolOr(pol.Incremental.SkipUnchanged, true) {
		// Without a record, a snapshot up to one refresh period old may
		// simply belong to an unchanged repository.
		limit += pol.Incremental.FullEvery.D()
	}
	if age > limit {
		c.Error = fmt.Sprintf("latest snapshot is %.0fh old (max %s)", age.Hours(), config.Duration(limit))
	}
}
