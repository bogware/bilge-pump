// Package retention decides which snapshots to keep. Decisions are pure,
// deterministic and explainable: every kept snapshot carries the rules that
// kept it.
//
// Semantics (per unit series; callers group snapshots by unit key):
//
//   - keepLast N keeps the N newest snapshots.
//   - keepHourly/Daily/Weekly/Monthly/Yearly N keep the newest snapshot in
//     each of the N most recent calendar buckets that contain a snapshot
//     (ISO weeks; buckets computed in the configured timezone).
//   - keepWithin D keeps every snapshot no older than D before the NEWEST
//     snapshot (not "now"), so a series that stopped receiving backups is not
//     wiped out by time passing.
//   - keepWithinHourly/... D keep the newest snapshot per bucket among
//     snapshots within D of the newest snapshot.
//   - keepTags keeps snapshots carrying any listed tag ("key" or "key=value").
//   - minKeep guarantees at least that many of the newest snapshots survive.
//   - The newest snapshot is always kept (an implicit minKeep of 1), so a
//     policy whose rules match nothing (such as keepTags alone) never
//     deletes the backup that was just written.
//   - With no rules at all, everything is kept.
//
// Snapshots that are locked (retain-until in the future or legal hold) are
// never deleted; they are reported as Locked when rules would remove them.
package retention

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
)

// Decision is the outcome for one snapshot.
type Decision struct {
	Snapshot model.SnapshotInfo
	Keep     bool
	// Locked is set when the rules would delete the snapshot but it is
	// protected by immutability or legal hold.
	Locked  bool
	Reasons []string
}

// ReasonNewest is the decision reason for the newest snapshot of a series
// when no rule kept it.
const ReasonNewest = "newest snapshot (always kept)"

// HasRules reports whether r contains any keep rule.
func HasRules(r config.Retention) bool {
	return r.KeepLast > 0 || r.KeepHourly > 0 || r.KeepDaily > 0 || r.KeepWeekly > 0 ||
		r.KeepMonthly > 0 || r.KeepYearly > 0 || r.KeepWithin > 0 || r.KeepWithinHourly > 0 ||
		r.KeepWithinDaily > 0 || r.KeepWithinWeekly > 0 || r.KeepWithinMonthly > 0 ||
		r.KeepWithinYearly > 0 || len(r.KeepTags) > 0
}

type bucketFn func(t time.Time) string

var buckets = []struct {
	name string
	fn   bucketFn
}{
	{"hourly", func(t time.Time) string { return t.Format("2006-01-02T15") }},
	{"daily", func(t time.Time) string { return t.Format("2006-01-02") }},
	{"weekly", func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprintf("%04d-W%02d", y, w) }},
	{"monthly", func(t time.Time) string { return t.Format("2006-01") }},
	{"yearly", func(t time.Time) string { return t.Format("2006") }},
}

// Apply evaluates rules for one series of snapshots. The result is ordered
// newest first. now is used only for lock evaluation.
func Apply(r config.Retention, snaps []model.SnapshotInfo, now time.Time) ([]Decision, error) {
	loc := time.UTC
	if r.Timezone != "" {
		l, err := time.LoadLocation(r.Timezone)
		if err != nil {
			return nil, fmt.Errorf("retention timezone: %w", err)
		}
		loc = l
	}
	ds := make([]Decision, len(snaps))
	for i, s := range snaps {
		ds[i] = Decision{Snapshot: s}
	}
	sort.SliceStable(ds, func(i, j int) bool {
		if ds[i].Snapshot.Time.Equal(ds[j].Snapshot.Time) {
			return ds[i].Snapshot.ID > ds[j].Snapshot.ID
		}
		return ds[i].Snapshot.Time.After(ds[j].Snapshot.Time)
	})
	if len(ds) == 0 {
		return ds, nil
	}
	keep := func(i int, reason string) {
		ds[i].Keep = true
		ds[i].Reasons = append(ds[i].Reasons, reason)
	}

	if !HasRules(r) {
		for i := range ds {
			keep(i, "no retention rules")
		}
		return ds, nil
	}

	for i := 0; i < len(ds) && i < r.KeepLast; i++ {
		keep(i, fmt.Sprintf("last %d", r.KeepLast))
	}

	counts := []int{r.KeepHourly, r.KeepDaily, r.KeepWeekly, r.KeepMonthly, r.KeepYearly}
	for bi, b := range buckets {
		n := counts[bi]
		if n <= 0 {
			continue
		}
		seen := map[string]bool{}
		for i := range ds {
			if len(seen) >= n {
				break
			}
			key := b.fn(ds[i].Snapshot.Time.In(loc))
			if seen[key] {
				continue
			}
			seen[key] = true
			keep(i, fmt.Sprintf("%s %s", b.name, key))
		}
	}

	newest := ds[0].Snapshot.Time
	if r.KeepWithin > 0 {
		cut := newest.Add(-r.KeepWithin.D())
		for i := range ds {
			if !ds[i].Snapshot.Time.Before(cut) {
				keep(i, "within "+r.KeepWithin.String())
			}
		}
	}
	within := []config.Duration{r.KeepWithinHourly, r.KeepWithinDaily, r.KeepWithinWeekly, r.KeepWithinMonthly, r.KeepWithinYearly}
	for bi, b := range buckets {
		d := within[bi]
		if d <= 0 {
			continue
		}
		cut := newest.Add(-d.D())
		seen := map[string]bool{}
		for i := range ds {
			if ds[i].Snapshot.Time.Before(cut) {
				break
			}
			key := b.fn(ds[i].Snapshot.Time.In(loc))
			if seen[key] {
				continue
			}
			seen[key] = true
			keep(i, fmt.Sprintf("%s within %s", b.name, d))
		}
	}

	for _, t := range r.KeepTags {
		k, v, hasV := strings.Cut(t, "=")
		for i := range ds {
			tv, ok := ds[i].Snapshot.Tags[k]
			if ok && (!hasV || tv == v) {
				keep(i, "tag "+t)
			}
		}
	}

	if !ds[0].Keep {
		keep(0, ReasonNewest)
	}

	if r.MinKeep > 0 {
		kept := 0
		for i := range ds {
			if ds[i].Keep {
				kept++
			}
		}
		for i := 0; i < len(ds) && kept < r.MinKeep; i++ {
			if !ds[i].Keep {
				keep(i, fmt.Sprintf("min keep %d", r.MinKeep))
				kept++
			}
		}
	}

	for i := range ds {
		if !ds[i].Keep && ds[i].Snapshot.Locked(now) {
			ds[i].Locked = true
			if ds[i].Snapshot.LegalHold {
				ds[i].Reasons = append(ds[i].Reasons, "legal hold")
			} else {
				ds[i].Reasons = append(ds[i].Reasons, "retained until "+ds[i].Snapshot.RetainUntil.UTC().Format(time.RFC3339))
			}
		}
	}
	return ds, nil
}

// ApplyAll groups snapshots by unit key and applies r to each series.
func ApplyAll(r config.Retention, snaps []model.SnapshotInfo, now time.Time) ([]Decision, error) {
	series := map[string][]model.SnapshotInfo{}
	var keys []string
	for _, s := range snaps {
		if _, ok := series[s.UnitKey]; !ok {
			keys = append(keys, s.UnitKey)
		}
		series[s.UnitKey] = append(series[s.UnitKey], s)
	}
	sort.Strings(keys)
	var out []Decision
	for _, k := range keys {
		ds, err := Apply(r, series[k], now)
		if err != nil {
			return nil, err
		}
		out = append(out, ds...)
	}
	return out, nil
}
