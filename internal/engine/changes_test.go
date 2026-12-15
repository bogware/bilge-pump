package engine

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/bogware/bilge-pump/internal/model"
)

func TestCompareRefs(t *testing.T) {
	prev := model.SnapshotInfo{ID: "s1", Unit: model.Unit{Repo: &model.RepoInfo{DefaultBranch: "main"}}, Refs: map[string]string{
		"refs/heads/main": "m1", "refs/heads/dev": "d1", "refs/heads/topic": "t1", "refs/tags/v1": "a1", "refs/tags/v2": "b1", "refs/pull/1/head": "p1",
	}}
	with := func(change func(map[string]string)) map[string]string {
		refs := map[string]string{}
		for k, v := range prev.Refs {
			refs[k] = v
		}
		change(refs)
		return refs
	}
	// Targets starting with "x" are not descendants of the old ones.
	rewritten := func(_, now string) bool { return strings.HasPrefix(now, "x") }
	for name, c := range map[string]struct {
		refs   map[string]string
		want   *RefChanges
		alerts int
	}{
		"nothing":                {with(func(map[string]string) {}), nil, 0},
		"pull request refs only": {with(func(r map[string]string) { delete(r, "refs/pull/1/head"); r["refs/pull/2/head"] = "p2" }), nil, 0},
		"everyday work": {with(func(r map[string]string) {
			r["refs/heads/main"], r["refs/heads/new"], r["refs/heads/dev"] = "m2", "n1", "x1"
			delete(r, "refs/heads/topic")
		}), &RefChanges{Created: 1, Updated: 1, Rewritten: []string{"refs/heads/dev"}, Deleted: []string{"refs/heads/topic"}}, 0},
		"default branch rewritten": {with(func(r map[string]string) { r["refs/heads/main"] = "x1" }), &RefChanges{Rewritten: []string{"refs/heads/main"}}, 1},
		"default branch deleted":   {with(func(r map[string]string) { delete(r, "refs/heads/main") }), &RefChanges{Deleted: []string{"refs/heads/main"}}, 1},
		"tags moved and deleted": {with(func(r map[string]string) { r["refs/tags/v1"] = "a2"; delete(r, "refs/tags/v2") }),
			&RefChanges{MovedTags: []string{"refs/tags/v1"}, Deleted: []string{"refs/tags/v2"}}, 2},
		"emptied": {map[string]string{}, &RefChanges{Deleted: []string{"refs/heads/dev", "refs/heads/main", "refs/heads/topic", "refs/tags/v1", "refs/tags/v2"}}, 4},
	} {
		got := compareRefs(prev, c.refs, "refs/heads/main", rewritten)
		if got == nil || c.want == nil {
			if got != nil || c.want != nil {
				t.Errorf("%s: got %+v, want %+v", name, got, c.want)
			}
			continue
		}
		if len(got.Alerts) != c.alerts {
			t.Errorf("%s: alerts %q, want %d", name, got.Alerts, c.alerts)
		}
		got.Alerts, got.Snapshot = nil, ""
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, c.want)
		}
	}

	// Cleaning up a few of many branches is not an alert.
	many := model.SnapshotInfo{ID: "s2", Refs: map[string]string{}}
	now := map[string]string{}
	for i := range 40 {
		many.Refs[fmt.Sprintf("refs/heads/b%d", i)] = "c"
		if i >= 10 {
			now[fmt.Sprintf("refs/heads/b%d", i)] = "c"
		}
	}
	if got := compareRefs(many, now, "", rewritten); len(got.Deleted) != 10 || len(got.Alerts) != 0 {
		t.Errorf("cleanup: %d deleted, alerts %q", len(got.Deleted), got.Alerts)
	}
}
