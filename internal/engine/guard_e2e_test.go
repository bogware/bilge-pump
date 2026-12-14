package engine_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
)

// refsOf returns the refs of a bare repository, to prove it was not changed.
func refsOf(t *testing.T, bare string) string {
	t.Helper()
	return git(t, bare, "for-each-ref", "--format=%(refname) %(objectname)")
}

// restoreRefused asserts that a restore was refused by the write guard.
func restoreRefused(t *testing.T, rr *engine.RestoreResult, err error, what string) {
	t.Helper()
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if rr != nil {
		msg += " " + rr.Error
		if rr.Status == engine.StatusSuccess || rr.Status == engine.StatusPartial {
			t.Fatalf("%s: restore succeeded, want write-guard refusal", what)
		}
	}
	if !strings.Contains(msg, "write guard") {
		t.Fatalf("%s: want a write-guard refusal, got %q", what, msg)
	}
}

func guardConfig(t *testing.T, root, cacheDir, srcURL, replicaTemplate string) *config.Config {
	t.Helper()
	replica := ""
	dests := "[primary]"
	if replicaTemplate != "" {
		replica = fmt.Sprintf(`
  - name: replica
    format: git-remote
    encryption:
      mode: none
    gitRemote:
      urlTemplate: %q`, replicaTemplate)
		dests = "[primary, replica]"
	}
	y := fmt.Sprintf(`
version: 1
workspace:
  cacheDir: %q
git:
  engine: system
  lfs: false
sources:
  - name: local
    type: plaingit
    plaingit:
      repositories:
        - name: example-org/widgets
          url: %q
destinations:
  - name: primary
    format: bundle
    storage:
      type: filesystem
      filesystem:
        path: %q
    encryption:
      mode: none%s
policies:
  - name: nightly
    sources: [local]
    destinations: %s
`, cacheDir, srcURL, filepath.Join(root, "backups"), replica, dests)
	cfg, err := config.Parse([]byte(y), config.YAML)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestWriteGuard tries every way bilge-pump could be pointed at its own input and
// checks that the source is never changed, while restores into new or
// bilge-pump-owned repositories still work.
func TestWriteGuard(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	ctx := context.Background()
	root := t.TempDir()
	srcBare, _ := newSourceRepo(t, root, "widgets")
	srcURL := fileURL(srcBare)
	before := refsOf(t, srcBare)

	// A git-remote replica whose template resolves to the source itself.
	replicaTmpl := fileURL(filepath.Join(root, "remotes")) + "/{name}.git"
	cfg := guardConfig(t, root, filepath.Join(root, "cache"), srcURL, replicaTmpl)
	var materialized atomic.Int32
	e, err := engine.New(ctx, engine.Options{Config: cfg, Events: engine.EventSinkFunc(func(ev engine.Event) {
		if ev.Type == engine.EvRestorePhase && ev.Message == "materializing snapshot" {
			materialized.Add(1)
		}
	})})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	run, err := e.Backup(ctx, engine.BackupRequest{Policy: "nightly"})
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Units) != 1 || !strings.Contains(run.Units[0].Error, "write guard") {
		t.Fatalf("replica pointing at the source must be refused by the write guard: %+v", run.Units)
	}
	if _, ok := run.Units[0].Snapshots["primary"]; !ok {
		t.Fatalf("the regular destination must still get its snapshot: %+v", run.Units[0])
	}
	if got := refsOf(t, srcBare); got != before {
		t.Fatalf("source changed by backup:\nbefore %s\nafter  %s", before, got)
	}

	// The backup recorded the source as protected, with its URL.
	protected := false
	for _, en := range e.GuardEntries() {
		if en.Role == guard.RoleProtected && en.Name == "widgets" {
			protected = true
		}
	}
	if !protected {
		t.Fatalf("backup did not record the source as protected: %+v", e.GuardEntries())
	}

	snaps, err := e.Snapshots(ctx, "primary", model.SnapshotFilter{})
	if err != nil || len(snaps) == 0 {
		t.Fatalf("snapshots: %v %v", snaps, err)
	}
	snapID := snaps[0].ID
	restoreTo := func(e *engine.Engine, url string, force bool) (*engine.RestoreResult, error) {
		return e.Restore(ctx, engine.RestoreRequest{Destination: "primary", SnapshotID: snapID,
			Target: engine.RestoreTarget{Type: engine.TargetGit, URL: url, Force: force}})
	}

	// 1. Restore onto the source itself, even with --force: refused.
	rr, err := restoreTo(e, srcURL, true)
	restoreRefused(t, rr, err, "restore onto source")
	if n := materialized.Load(); n != 0 {
		t.Fatalf("restore onto the source downloaded the snapshot (%d times) before being refused", n)
	}

	// 2. Restore into a populated repository bilge-pump did not create: refused.
	otherBare, _ := newSourceRepo(t, root, "unrelated")
	otherBefore := refsOf(t, otherBare)
	rr, err = restoreTo(e, fileURL(otherBare), true)
	restoreRefused(t, rr, err, "restore into populated, unowned repository")
	if refsOf(t, otherBare) != otherBefore {
		t.Fatal("unowned repository changed")
	}

	// 3. Restore into a new, empty repository: allowed, and bilge-pump owns it,
	//    so restoring into it again works.
	fresh := filepath.Join(root, "remotes", "restored.git")
	if err := os.MkdirAll(fresh, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, fresh, "init", "--bare", "--initial-branch=main")
	for i := 0; i < 2; i++ {
		rr, err = restoreTo(e, fileURL(fresh), true)
		if err != nil || rr.Status != engine.StatusSuccess {
			t.Fatalf("restore %d into new repository: %v %+v", i, err, rr)
		}
	}
	if refsOf(t, fresh) != before {
		t.Fatalf("restored refs differ from source:\nwant %s\ngot  %s", before, refsOf(t, fresh))
	}

	// 4. Adoption: refused for the source, allowed for a dedicated target.
	if _, err := e.GuardAdopt("git:"+srcURL, "test"); !errors.Is(err, guard.ErrDenied) {
		t.Fatalf("adopting the source: %v", err)
	}
	if _, err := e.GuardAdopt("git:"+fileURL(otherBare), "dedicated restore target"); err != nil {
		t.Fatalf("adopting a dedicated target: %v", err)
	}
	rr, err = restoreTo(e, fileURL(otherBare), true)
	if err != nil || rr.Status != engine.StatusSuccess {
		t.Fatalf("restore into adopted repository: %v %+v", err, rr)
	}

	// 5. A fresh disaster-recovery host (empty ledger) reading the same
	//    destination still refuses to write to the backed-up source.
	cfg2 := guardConfig(t, root, filepath.Join(root, "dr-cache"), "file:///nonexistent/elsewhere.git", "")
	e2, err := engine.New(ctx, engine.Options{Config: cfg2})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	if n := len(e2.GuardEntries()); n != 0 {
		t.Fatalf("fresh host ledger should be empty, has %d entries", n)
	}
	rr, err = restoreTo(e2, srcURL, true)
	restoreRefused(t, rr, err, "fresh host restore onto source")

	if got := refsOf(t, srcBare); got != before {
		t.Fatalf("source changed:\nbefore %s\nafter  %s", before, got)
	}
}
