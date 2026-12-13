package retention

import (
	"fmt"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
)

func series(start time.Time, step time.Duration, n int) []model.SnapshotInfo {
	out := make([]model.SnapshotInfo, n)
	for i := range n {
		t := start.Add(time.Duration(i) * step)
		out[i] = model.SnapshotInfo{ID: fmt.Sprintf("s%03d", i), UnitKey: "u", Time: t}
	}
	return out
}

func kept(ds []Decision) map[string]bool {
	m := map[string]bool{}
	for _, d := range ds {
		if d.Keep {
			m[d.Snapshot.ID] = true
		}
	}
	return m
}

var base = time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC)

func TestNoRulesKeepsEverything(t *testing.T) {
	ds, err := Apply(config.Retention{}, series(base, time.Hour, 10), base)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept(ds)) != 10 {
		t.Fatalf("kept %d, want 10", len(kept(ds)))
	}
}

func TestKeepLast(t *testing.T) {
	ds, _ := Apply(config.Retention{KeepLast: 3}, series(base, time.Hour, 10), base)
	k := kept(ds)
	if len(k) != 3 || !k["s009"] || !k["s008"] || !k["s007"] {
		t.Fatalf("unexpected kept set %v", k)
	}
	if ds[0].Snapshot.ID != "s009" {
		t.Fatalf("decisions not newest-first")
	}
}

func TestKeepDailyUsesNewestPerBucket(t *testing.T) {
	// 4 snapshots per day for 5 days.
	ds, _ := Apply(config.Retention{KeepDaily: 3}, series(base, 6*time.Hour, 20), base)
	k := kept(ds)
	if len(k) != 3 {
		t.Fatalf("kept %d, want 3: %v", len(k), k)
	}
	for _, id := range []string{"s019", "s015", "s011"} {
		if !k[id] {
			t.Errorf("expected %s kept (newest of its day), got %v", id, k)
		}
	}
}

func TestGFS(t *testing.T) {
	// Daily snapshots for 2 years.
	snaps := series(base, 24*time.Hour, 730)
	r := config.Retention{KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 12, KeepYearly: 3}
	ds, _ := Apply(r, snaps, base)
	k := kept(ds)
	// 7 daily + up to 4 weekly + 12 monthly + 3 yearly, with overlaps.
	if len(k) < 12 || len(k) > 26 {
		t.Fatalf("unexpected GFS kept count %d", len(k))
	}
	if !k["s729"] {
		t.Fatal("newest snapshot must be kept")
	}
	for _, d := range ds {
		if d.Keep && len(d.Reasons) == 0 {
			t.Fatalf("kept snapshot %s without reasons", d.Snapshot.ID)
		}
	}
}

func TestKeepWithinIsRelativeToNewest(t *testing.T) {
	snaps := series(base, time.Hour, 48)
	d, _ := config.ParseDuration("12h")
	// "now" is far in the future: keepWithin must not drop everything.
	ds, _ := Apply(config.Retention{KeepWithin: d}, snaps, base.AddDate(5, 0, 0))
	if n := len(kept(ds)); n != 13 {
		t.Fatalf("kept %d, want 13 (12h window inclusive)", n)
	}
}

func TestKeepWithinDaily(t *testing.T) {
	snaps := series(base, 6*time.Hour, 40) // 10 days
	d, _ := config.ParseDuration("3d")
	ds, _ := Apply(config.Retention{KeepWithinDaily: d}, snaps, base)
	if n := len(kept(ds)); n < 3 || n > 4 {
		t.Fatalf("kept %d, want 3-4 days", n)
	}
}

func TestKeepTagsAndMinKeep(t *testing.T) {
	snaps := series(base, time.Hour, 5)
	snaps[0].Tags = map[string]string{"release": "v1"}
	snaps[1].Tags = map[string]string{"release": "v2"}
	ds, _ := Apply(config.Retention{KeepTags: []string{"release=v1"}, MinKeep: 2}, snaps, base)
	k := kept(ds)
	if !k["s000"] || k["s001"] {
		t.Fatalf("tag rule wrong: %v", k)
	}
	if !k["s004"] {
		t.Fatalf("minKeep should keep newest: %v", k)
	}
	if len(k) != 2 {
		t.Fatalf("kept %d, want 2", len(k))
	}
}

func TestLockedSnapshotsAreReported(t *testing.T) {
	snaps := series(base, time.Hour, 3)
	snaps[0].RetainUntil = base.Add(30 * 24 * time.Hour)
	snaps[1].LegalHold = true
	ds, _ := Apply(config.Retention{KeepLast: 1}, snaps, base)
	locked := 0
	for _, d := range ds {
		if d.Locked {
			locked++
			if d.Keep {
				t.Fatal("locked decision must not be marked keep")
			}
		}
	}
	if locked != 2 {
		t.Fatalf("locked %d, want 2", locked)
	}
}

func TestTimezoneBuckets(t *testing.T) {
	// Two snapshots on the same UTC day but different days in Tokyo.
	snaps := []model.SnapshotInfo{
		{ID: "a", UnitKey: "u", Time: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)},
		{ID: "b", UnitKey: "u", Time: time.Date(2026, 3, 1, 16, 0, 0, 0, time.UTC)},
	}
	utc, _ := Apply(config.Retention{KeepDaily: 5}, snaps, base)
	if n := len(kept(utc)); n != 1 {
		t.Fatalf("UTC: kept %d, want 1", n)
	}
	tokyo, err := Apply(config.Retention{KeepDaily: 5, Timezone: "Asia/Tokyo"}, snaps, base)
	if err != nil {
		t.Skip("tzdata unavailable:", err)
	}
	if n := len(kept(tokyo)); n != 2 {
		t.Fatalf("Tokyo: kept %d, want 2", n)
	}
}

func TestApplyAllGroupsByUnit(t *testing.T) {
	a := series(base, time.Hour, 3)
	b := series(base, time.Hour, 3)
	for i := range b {
		b[i].UnitKey = "v"
		b[i].ID = "v" + b[i].ID
	}
	ds, _ := ApplyAll(config.Retention{KeepLast: 1}, append(a, b...), base)
	if n := len(kept(ds)); n != 2 {
		t.Fatalf("kept %d, want 1 per unit", n)
	}
}

// A policy whose rules keep nothing recent (keepTags alone) must not delete
// the snapshot that was just written.
func TestNewestSnapshotIsAlwaysKept(t *testing.T) {
	snaps := series(base, time.Hour, 4)
	snaps[1].Tags = map[string]string{"release": "v1"}
	ds, err := ApplyAll(config.Retention{KeepTags: []string{"release"}}, snaps, base)
	if err != nil {
		t.Fatal(err)
	}
	k := kept(ds)
	if len(k) != 2 || !k["s003"] || !k["s001"] {
		t.Fatalf("kept %v, want the newest and the tagged snapshot", k)
	}
	if r := ds[0].Reasons; ds[0].Snapshot.ID != "s003" || len(r) != 1 || r[0] != ReasonNewest {
		t.Fatalf("newest decision: %+v", ds[0])
	}
	// No tag matches at all: only the newest survives, in every series.
	other := series(base, time.Hour, 3)
	for i := range other {
		other[i].UnitKey = "v"
	}
	ds, _ = ApplyAll(config.Retention{KeepTags: []string{"legal"}}, append(series(base, time.Hour, 3), other...), base)
	k = kept(ds)
	if len(k) != 1 {
		t.Fatalf("kept %v", k)
	}
	n := 0
	for _, d := range ds {
		if d.Keep {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("kept %d snapshots across two units, want 2 (the newest of each)", n)
	}
	// When a rule keeps the newest, the implicit reason is not added.
	ds, _ = Apply(config.Retention{KeepLast: 1}, series(base, time.Hour, 3), base)
	if len(ds[0].Reasons) != 1 || ds[0].Reasons[0] != "last 1" {
		t.Fatalf("reasons: %v", ds[0].Reasons)
	}
}
