package engine_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
)

// TestUnchangedRepositoriesKeepTheirSnapshot walks a policy with two
// destinations through quiet runs, a change, a lost snapshot and forced runs.
func TestUnchangedRepositoriesKeepTheirSnapshot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	for _, format := range []string{"bundle", "archive", "mirror", "kopia"} {
		for _, gitEngine := range []string{"system", "builtin"} {
			if format == "bundle" && gitEngine == "builtin" {
				continue // bundles need system git
			}
			t.Run(format+"/"+gitEngine, func(t *testing.T) { runUnchanged(t, format, gitEngine) })
		}
	}
}

func runUnchanged(t *testing.T, format, gitEngine string) {
	ctx := context.Background()
	root := t.TempDir()
	bareA, workA := newSourceRepo(t, root, "widgets")
	bareB, _ := newSourceRepo(t, root, "gadgets")
	yaml := fmt.Sprintf(`
version: 1
workspace: {cacheDir: %q}
git: {engine: %s, lfs: false}
sources:
  - name: local
    type: plaingit
    plaingit:
      repositories:
        - {name: example-org/widgets, url: %q}
        - {name: example-org/gadgets, url: %q}
destinations:
  - name: one
    format: %s
    storage: {type: filesystem, filesystem: {path: %q}}
    encryption: {mode: none}
  - name: two
    format: %s
    storage: {type: filesystem, filesystem: {path: %q}}
    encryption: {mode: none}
policies:
  - name: nightly
    sources: [local]
    destinations: [one, two]
    incremental: {fullEvery: 100000h}
    retention: {keepLast: 5}
`, filepath.Join(root, "cache"), gitEngine, fileURL(bareA), fileURL(bareB), format, filepath.Join(root, "one"), format, filepath.Join(root, "two"))
	cfg, err := config.Parse([]byte(yaml), config.YAML)
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(ctx, engine.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { e.Close() }()

	// run backs up and checks how many units changed and how many
	// snapshots were written.
	run := func(what string, req engine.BackupRequest, unchanged, snapshots int) *engine.RunResult {
		t.Helper()
		res, err := e.Backup(ctx, req)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if res.Status != engine.StatusSuccess || res.Stats.UnitsUnchanged != unchanged || res.Stats.Snapshots != snapshots || res.Stats.UnitsSucceeded != 2-unchanged {
			t.Fatalf("%s: status %s, stats %+v; want %d unchanged and %d snapshots", what, res.Status, res.Stats, unchanged, snapshots)
		}
		return res
	}
	run("first run", engine.BackupRequest{}, 0, 4)
	run("quiet run", engine.BackupRequest{}, 2, 0)

	commitFile(t, workA, "new.txt", "new\n", "add new.txt")
	git(t, workA, "push", "-q", "origin", "HEAD")
	run("one repository changed", engine.BackupRequest{}, 1, 2)
	run("quiet again", engine.BackupRequest{}, 2, 0)

	// A destination that lost its data is filled again; the other keeps
	// its snapshots.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(root, "two"), filepath.Join(root, "cache")} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	if e, err = engine.New(ctx, engine.Options{Config: cfg}); err != nil {
		t.Fatal(err)
	}
	run("destination lost", engine.BackupRequest{}, 0, 2)

	// Deciding needs no local record: a new host skips as well.
	if err := os.RemoveAll(filepath.Join(root, "cache", "state")); err != nil {
		t.Fatal(err)
	}
	run("no local state", engine.BackupRequest{}, 2, 0)
	run("--full", engine.BackupRequest{Full: true}, 0, 4)
	run("after --full", engine.BackupRequest{}, 2, 0)
	run("--tag", engine.BackupRequest{Tags: map[string]string{"reason": "audit"}}, 0, 4)
}
