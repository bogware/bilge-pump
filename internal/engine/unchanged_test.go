package engine

import (
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
)

func TestRefreshDue(t *testing.T) {
	const day = 24 * time.Hour
	week := 7 * day
	start := time.Date(2026, 3, 1, 1, 30, 0, 0, time.UTC)
	perDay := map[int]int{}
	const units = 700
	for i := range units {
		key := model.Unit{Type: model.UnitRepo, Provider: "github", Host: "github.com", Owner: "example-org", Name: "repo" + time.Duration(i).String()}.Key()
		// Daily runs: every unit is refreshed, never later than a week on.
		last, refreshes := start, 0
		for d := 1; d <= 28; d++ {
			now := start.Add(time.Duration(d) * day)
			if !refreshDue(key, last, now, week) {
				continue
			}
			if gap := now.Sub(last); gap > week {
				t.Fatalf("%s: refreshed after %s", key, gap)
			}
			last = now
			refreshes++
			if d <= 7 {
				perDay[d]++
			}
		}
		if refreshes < 4 || refreshes > 5 {
			t.Errorf("%s: %d refreshes in 28 days, want 4 or 5", key, refreshes)
		}
	}
	for d := 1; d <= 7; d++ {
		if perDay[d] < units/7/2 || perDay[d] > units/7*2 {
			t.Errorf("day %d refreshes %d of %d units; they should spread evenly", d, perDay[d], units)
		}
	}
}

func TestRefreshPeriodStaysInsideLock(t *testing.T) {
	week := 7 * 24 * time.Hour
	for _, c := range []struct {
		mode   string
		period time.Duration
		want   time.Duration
	}{
		{"none", 0, week}, {"governance", 30 * 24 * time.Hour, week}, {"compliance", 24 * time.Hour, 12 * time.Hour},
	} {
		if got := refreshPeriod(week, config.Immutability{Mode: c.mode, Period: config.Duration(c.period)}); got != c.want {
			t.Errorf("%s %s: refresh period %s, want %s", c.mode, c.period, got, c.want)
		}
	}
}

func TestPendingNeedsStoredRefs(t *testing.T) {
	now := time.Now()
	refs := map[string]string{"refs/heads/main": "a1"}
	snap := func(state string, refs map[string]string) map[string]model.SnapshotInfo {
		return map[string]model.SnapshotInfo{"unit": {ID: "s", Time: now, Refs: refs, Tags: map[string]string{model.TagSourceState: state}}}
	}
	c := &changeDetector{skip: true, now: now, fullEvery: 1000 * time.Hour, newest: map[string]map[string]model.SnapshotInfo{
		"same":      snap("d1", refs),
		"older":     snap("d0", refs),
		"untagged":  snap("", refs),
		"corrupted": snap("d1", map[string]string{"refs/heads/main": "b2"}),
	}}
	dests := map[string]*destination{}
	for _, n := range []string{"same", "older", "untagged", "corrupted", "empty"} {
		dests[n] = &destination{cfg: config.Destination{Name: n}}
	}
	got := c.pending("unit", sourceState{digest: "d1", refs: refs}, dests)
	if _, ok := got["same"]; ok || len(got) != 4 {
		t.Fatalf("pending = %v, want every destination but \"same\"", keys(got))
	}
	if got := c.pending("unit", sourceState{}, dests); len(got) != 5 {
		t.Fatalf("unknown state: pending = %v, want every destination", keys(got))
	}
	c.skip = false
	if got := c.pending("unit", sourceState{digest: "d1", refs: refs}, dests); len(got) != 5 {
		t.Fatalf("full run: pending = %v, want every destination", keys(got))
	}
}

func TestCheckAge(t *testing.T) {
	now := time.Now()
	pol := &config.Policy{Incremental: config.Incremental{FullEvery: config.Duration(7 * 24 * time.Hour)}, Drill: config.Drill{MaxAge: config.Duration(48 * time.Hour)}}
	conf := func(id string, ago time.Duration) confirmations {
		return confirmations{"s3": {"unit": {SnapshotID: id, At: now.Add(-ago)}}}
	}
	for name, c := range map[string]struct {
		hours float64
		conf  confirmations
		stale bool
	}{
		"fresh":                         {24, conf("other", 0), false},
		"old, confirmed last night":     {120, conf("s", 20*time.Hour), false},
		"old, confirmed long ago":       {120, conf("s", 72*time.Hour), true},
		"old, other snapshot":           {120, conf("other", time.Hour), true},
		"old, no record":                {120, nil, false},
		"older than refresh, no record": {240, nil, true},
	} {
		chk := SnapshotCheck{Destination: "s3", UnitKey: "unit", SnapshotID: "s", AgeHours: c.hours}
		checkAge(pol, &chk, c.conf, now)
		if (chk.Error != "") != c.stale {
			t.Errorf("%s: error %q, want stale=%v", name, chk.Error, c.stale)
		}
	}
}

func TestCompleteCapture(t *testing.T) {
	for reason, want := range map[string]bool{
		reasonWikiUnavailable + "remote: Repository not found.": true,
		reasonWikiUnavailable + "connection reset by peer":      false,
	} {
		m := &model.UnitManifest{Skipped: []model.SkippedArtifact{{Kind: model.ArtifactWiki, Reason: reason}}}
		if completeCapture(m) != want {
			t.Errorf("%q: complete = %v, want %v", reason, !want, want)
		}
	}
	if completeCapture(&model.UnitManifest{Skipped: []model.SkippedArtifact{{Kind: model.ArtifactLFS, Reason: reasonFetchFailed}}}) {
		t.Error("a failed LFS fetch counts as complete")
	}
}

func TestReusable(t *testing.T) {
	now := time.Now()
	pol := func(skip bool, every time.Duration) *config.Policy {
		return &config.Policy{Incremental: config.Incremental{SkipUnchanged: &skip, FullEvery: config.Duration(every)}}
	}
	man := func(id, tool string, captured, full time.Time) *model.UnitManifest {
		return &model.UnitManifest{Unit: model.Unit{Type: model.UnitRepo, Provider: "github", Owner: "example-org", Name: "widgets", ID: id}, ToolVersion: tool, CapturedAt: captured, MetadataFullAt: full}
	}
	const long = 100000 * time.Hour
	yesterday := now.Add(-24 * time.Hour)
	for name, c := range map[string]struct {
		pol  *config.Policy
		prev *model.UnitManifest
		want bool
	}{
		"last night":                {pol(true, long), man("1", "v1", yesterday, yesterday), true},
		"incremental turned off":    {pol(false, long), man("1", "v1", yesterday, yesterday), false},
		"other tool version":        {pol(true, long), man("1", "v0", yesterday, yesterday), false},
		"repository was recreated":  {pol(true, long), man("2", "v1", yesterday, yesterday), false},
		"written by an old version": {pol(true, long), man("1", "v1", yesterday, time.Time{}), false},
		"clock went back":           {pol(true, long), man("1", "v1", now.Add(time.Hour), yesterday), false},
		// The last capture is recent, but the last full one isn't.
		"full capture due": {pol(true, 7*24*time.Hour), man("1", "v1", yesterday, now.Add(-8*24*time.Hour)), false},
	} {
		if got := reusable(c.pol, c.prev, man("1", "v1", now, now)); got != c.want {
			t.Errorf("%s: reusable = %v, want %v", name, got, c.want)
		}
	}
}
