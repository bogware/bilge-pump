package common

import "testing"

func TestParseSnapshotKey(t *testing.T) {
	const id = "20260102T030405Z-0011aabb"
	for key, want := range map[string]string{
		"units/github/github.com/example-org/repo/widgets/snapshots/" + id + "/snapshot.json":     "github/github.com/example-org/repo/widgets",
		"units/github/github.com/example-org/repo/snapshots/snapshots/" + id + "/repo.bundle":     "github/github.com/example-org/repo/snapshots",
		"units/github/github.com/mirror/repo/widgets/snapshots/" + id + "/state.json":             "github/github.com/mirror/repo/widgets",
		"units/github/github.com/example-org/repo/snapshots/mirror/repo/objects/pack/pack-a.pack": "",
		"units/github/github.com/example-org/repo/snapshots/mirror/repo/HEAD":                     "",
		"units/github/github.com/example-org/repo/widgets/snapshots/not-an-id/snapshot.json":      "",
		"units/github/github.com/example-org/repo/widgets/lock":                                   "",
		"units//snapshots/" + id + "/x":                                                           "",
		"index/" + id + ".json":                                                                   "",
	} {
		uk, gotID, _, ok := ParseSnapshotKey(key)
		if ok != (want != "") || uk != want || (ok && gotID != id) {
			t.Errorf("ParseSnapshotKey(%q) = %q, %q, %v; want unit %q", key, uk, gotID, ok, want)
		}
	}
}
