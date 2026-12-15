package engine_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/model"
)

// shardedPolicy has several repositories and one destination.
func shardedPolicy(t *testing.T, root, format string, repos int) (cfg func(cache string) *config.Config, works []string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	var list strings.Builder
	for i := range repos {
		name := fmt.Sprintf("repo%d", i)
		bare, work := newSourceRepo(t, root, name)
		works = append(works, work)
		fmt.Fprintf(&list, "        - {name: example-org/%s, url: %q}\n", name, fileURL(bare))
	}
	return func(cache string) *config.Config {
		c, err := config.Parse(fmt.Appendf(nil, `
version: 1
workspace: {cacheDir: %q}
git: {lfs: false}
sources:
  - name: local
    type: plaingit
    plaingit:
      repositories:
%sdestinations:
  - name: one
    format: %s
    storage: {type: filesystem, filesystem: {path: %q}}
    encryption: {mode: none}
policies:
  - name: nightly
    sources: [local]
    destinations: [one]
    retention: {keepLast: 1}
`, filepath.Join(root, cache), list.String(), format, filepath.Join(root, "store")), config.YAML)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}, works
}

// TestParallelShards splits a new policy across tasks that start together,
// each with its own cache, as separate containers would.
func TestParallelShards(t *testing.T) {
	for _, format := range []string{"kopia", "bundle", "mirror"} {
		t.Run(format, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			const repos, shards = 7, 3
			cfg, works := shardedPolicy(t, root, format, repos)
			engines := make([]*engine.Engine, shards)
			for i := range engines {
				e, err := engine.New(ctx, engine.Options{Config: cfg(fmt.Sprintf("cache%d", i))})
				if err != nil {
					t.Fatal(err)
				}
				defer e.Close()
				engines[i] = e
			}
			runAll := func(what string) (total, snapshots int) {
				t.Helper()
				type outcome struct {
					res *engine.RunResult
					err error
				}
				ch := make(chan outcome, shards)
				for i, e := range engines {
					go func() {
						res, err := e.Backup(ctx, engine.BackupRequest{Shard: fmt.Sprintf("%d/%d", i+1, shards)})
						ch <- outcome{res, err}
					}()
				}
				for range engines {
					o := <-ch
					if o.err != nil {
						t.Fatalf("%s: %v", what, o.err)
					}
					if o.res.Stats.UnitsTotal > 0 && o.res.Status != engine.StatusSuccess || len(o.res.Errors) > 0 {
						t.Fatalf("%s: shard %s: %s %v", what, o.res.Shard, o.res.Status, o.res.Errors)
					}
					for _, p := range o.res.Pruned {
						if len(p.Errors) > 0 {
							t.Fatalf("%s: prune: %v", what, p.Errors)
						}
					}
					if len(o.res.MissingUnits) > 0 {
						t.Fatalf("%s: shard %s reports units of other shards as missing: %v", what, o.res.Shard, o.res.MissingUnits)
					}
					total += o.res.Stats.UnitsTotal
					snapshots += o.res.Stats.Snapshots
				}
				return total, snapshots
			}
			if total, snaps := runAll("first run"); total != repos || snaps != repos {
				t.Fatalf("first run: %d units, %d snapshots; want %d each", total, snaps, repos)
			}
			if total, snaps := runAll("quiet run"); total != repos || snaps != 0 {
				t.Fatalf("quiet run: %d units, %d snapshots; want %d and none", total, snaps, repos)
			}
			for _, w := range works {
				commitFile(t, w, "new.txt", "new\n", "add new.txt")
				git(t, w, "push", "-q", "origin", "HEAD")
			}
			if _, snaps := runAll("all changed"); snaps != repos {
				t.Fatalf("all changed: %d snapshots, want %d", snaps, repos)
			}

			e, err := engine.New(ctx, engine.Options{Config: cfg("fresh")})
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			// Kopia processes that compact their lists of snapshots at the
			// same moment can bring a deleted one back; the next prune
			// deletes it for good.
			if _, err := e.Prune(ctx, engine.PruneRequest{Policy: "nightly"}); err != nil {
				t.Fatal(err)
			}
			list, err := e.Snapshots(ctx, "one", model.SnapshotFilter{})
			if err != nil {
				t.Fatal(err)
			}
			want := repos // keepLast: 1
			if format == "bundle" {
				want *= 2 // the newest one builds on the first
			}
			if len(list) != want {
				t.Fatalf("%d snapshots left, want %d", len(list), want)
			}
			res, err := e.Verify(ctx, engine.VerifyRequest{Policy: "nightly", ReadDataPercent: 100})
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range res {
				if r.Status != engine.StatusSuccess {
					t.Fatalf("verify: %+v", r)
				}
			}
		})
	}
}

func TestOverlappingRunIsSkipped(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg, _ := shardedPolicy(t, root, "archive", 2)
	e, err := engine.New(ctx, engine.Options{Config: cfg("cache")})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	fl, ok, err := lock.TryLockFile(filepath.Join(root, "cache", "state", "run-nightly.lock"))
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	run := func(req engine.BackupRequest) *engine.RunResult {
		t.Helper()
		res, err := e.Backup(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := run(engine.BackupRequest{}); res.Status != engine.StatusSkipped || res.SkipReason == "" || len(res.Units) > 0 {
		t.Fatalf("second run: %s %q, %d units; want it skipped", res.Status, res.SkipReason, len(res.Units))
	}
	// A run for chosen repositories, a dry run and another shard go ahead.
	for _, req := range []engine.BackupRequest{{Units: []string{"example-org/repo0"}}, {DryRun: true}, {Shard: "1/1"}, {Shard: "1/2"}} {
		res := run(req)
		if want := req.Shard == "1/1"; (res.Status == engine.StatusSkipped) != want {
			t.Errorf("%+v: %s, want skipped = %v", req, res.Status, want)
		}
	}
	if err := fl.Unlock(); err != nil {
		t.Fatal(err)
	}
	if res := run(engine.BackupRequest{}); res.Status != engine.StatusSuccess {
		t.Fatalf("after the other run: %s %v", res.Status, res.Errors)
	}
	if _, err := e.Backup(ctx, engine.BackupRequest{Shard: "5/4"}); err == nil {
		t.Error("shard 5/4 accepted")
	}
}

// Formats without a schedule of their own get full maintenance once a day,
// by one process at a time.
func TestMaintenanceOncePerDay(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg, _ := shardedPolicy(t, root, "archive", 1)
	e, err := engine.New(ctx, engine.Options{Config: cfg("cache")})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	backup := func() {
		t.Helper()
		res, err := e.Backup(ctx, engine.BackupRequest{})
		if err != nil || res.Status != engine.StatusSuccess {
			t.Fatal(err, res)
		}
	}
	// The remains of an interrupted write, two days old.
	orphan := filepath.Join(root, "store", "units", "plaingit", "example", "x", "repo", "gone", "snapshots", model.NewID(time.Now().Add(-48*time.Hour)), "data.tar")
	leave := func() {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(orphan), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(orphan, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(orphan, old, old); err != nil {
			t.Fatal(err)
		}
	}
	gone := func() bool { _, err := os.Stat(orphan); return os.IsNotExist(err) }

	leave()
	backup()
	if !gone() {
		t.Fatal("the first run did not clean up")
	}
	leave()
	backup()
	if gone() {
		t.Fatal("maintenance ran twice in a day")
	}
	state := filepath.Join(root, "cache", "state", "maintenance-one.json")
	b, _ := json.Marshal(map[string]time.Time{"last": time.Now().Add(-25 * time.Hour)})
	if err := os.WriteFile(state, b, 0o600); err != nil {
		t.Fatal(err)
	}
	backup()
	if !gone() {
		t.Fatal("maintenance did not run after a day")
	}
}
