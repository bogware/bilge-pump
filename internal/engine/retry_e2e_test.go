package engine_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/model"
)

// TestRetryOnlyFailedDestinations: when one destination fails, a unit retry
// must not write another snapshot to destinations that already succeeded
// (on immutable storage those extra snapshots could not be pruned).
func TestRetryOnlyFailedDestinations(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	ctx := context.Background()
	root := t.TempDir()
	bare, _ := newSourceRepo(t, root, "widgets")
	good, bad := filepath.Join(root, "good"), filepath.Join(root, "bad")

	yaml := fmt.Sprintf(`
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
  - name: bad
    format: bundle
    storage: {type: filesystem, filesystem: {path: %q}}
    encryption: {mode: none}
  - name: good
    format: bundle
    storage: {type: filesystem, filesystem: {path: %q}}
    encryption: {mode: none}
policies:
  - name: nightly
    sources: [local]
    destinations: [bad, good]
    retries: 1
`, filepath.Join(root, "cache"), fileURL(bare), bad, good)
	cfg, err := config.Parse([]byte(yaml), config.YAML)
	if err != nil {
		t.Fatal(err)
	}
	// Break "bad" once it is open: replace its directory with a file just
	// before the first write to it, so every write there fails.
	var once sync.Once
	sink := engine.EventSinkFunc(func(ev engine.Event) {
		if ev.Type == engine.EvUnitPhase && ev.Destination == "bad" {
			once.Do(func() {
				if err := os.RemoveAll(bad); err != nil {
					t.Error(err)
				}
				if err := os.WriteFile(bad, []byte("not a directory"), 0o600); err != nil {
					t.Error(err)
				}
			})
		}
	})
	e, err := engine.New(ctx, engine.Options{Config: cfg, Events: sink})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	res, err := e.Backup(ctx, engine.BackupRequest{Policy: "nightly"})
	if err == nil && res.Status == engine.StatusSuccess {
		t.Fatal("backup with a broken destination succeeded")
	}
	if len(res.Units) != 1 {
		t.Fatalf("units = %d", len(res.Units))
	}
	ur := res.Units[0]
	if ur.Snapshots["good"] == "" {
		t.Fatalf("snapshot on good destination not reported: %+v", ur)
	}
	snaps, err := e.Snapshots(ctx, "good", model.SnapshotFilter{})
	if err != nil {
		t.Fatal(err)
	}
	var n int
	for _, s := range snaps {
		if s.Unit.Type == model.UnitRepo {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("good destination has %d snapshots after one run with a retry, want 1", n)
	}
}

// TestDoctorDoesNotInitializeDestinations: doctor on a destination with no
// bilge-pump data warns and writes nothing (no keyring, no repository), so a
// mistyped path never silently becomes a new repository.
func TestDoctorDoesNotInitializeDestinations(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	t.Setenv("BILGE_PUMP_DOCTOR_PASSPHRASE", "correct horse battery staple example")
	dest := filepath.Join(root, "dest")
	yaml := fmt.Sprintf(`
version: 1
workspace: {cacheDir: %q}
git: {engine: system, lfs: false}
sources:
  - name: local
    type: plaingit
    plaingit: {repositories: [{name: example-org/widgets, url: "file:///nonexistent.git"}]}
destinations:
  - name: primary
    format: kopia
    storage: {type: filesystem, filesystem: {path: %q}}
    encryption:
      wrappers: [{type: passphrase, passphrase: env:BILGE_PUMP_DOCTOR_PASSPHRASE}]
policies:
  - {name: nightly, sources: [local], destinations: [primary]}
`, filepath.Join(root, "cache"), dest)
	cfg, err := config.Parse([]byte(yaml), config.YAML)
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(ctx, engine.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	rep := e.Doctor(ctx)
	var found bool
	for _, c := range rep.Checks {
		if c.Category == "destination" && c.Name == "primary" {
			found = true
			if c.Status != engine.CheckWarn {
				t.Errorf("uninitialized destination: status %s (%s), want warn", c.Status, c.Detail)
			}
		}
	}
	if !found {
		t.Fatal("no destination check")
	}
	var files []string
	_ = filepath.Walk(dest, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	if len(files) != 0 {
		t.Fatalf("doctor wrote to the destination: %v", files)
	}
}
