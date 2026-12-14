package engine_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	_ "github.com/bogware/bilge-pump/internal/format/all"
	"github.com/bogware/bilge-pump/internal/model"
	_ "github.com/bogware/bilge-pump/internal/provider/all"
	_ "github.com/bogware/bilge-pump/internal/storage/all"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Example User", "GIT_AUTHOR_EMAIL=user@example.com",
		"GIT_COMMITTER_NAME=Example User", "GIT_COMMITTER_EMAIL=user@example.com",
		"GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newSourceRepo creates a bare "remote" with one commit and returns its
// path and a working clone.
func newSourceRepo(t *testing.T, root, name string) (bare, work string) {
	t.Helper()
	bare = filepath.Join(root, "remotes", name+".git")
	work = filepath.Join(root, "work", name)
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, bare, "init", "--bare", "--initial-branch=main")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, work, "init", "--initial-branch=main")
	git(t, work, "remote", "add", "origin", bare)
	commitFile(t, work, "README.md", "# "+name+"\n", "initial commit")
	git(t, work, "push", "origin", "main")
	return bare, work
}

func commitFile(t *testing.T, work, file, content, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(work, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", file)
	git(t, work, "commit", "-m", msg)
}

func fileURL(p string) string {
	p = filepath.ToSlash(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + p
}

func TestEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	for _, format := range []string{"bundle", "archive", "mirror", "kopia"} {
		t.Run(format, func(t *testing.T) { runE2E(t, format) })
	}
}

func runE2E(t *testing.T, formatName string) {
	ctx := context.Background()
	root := t.TempDir()
	bareA, workA := newSourceRepo(t, root, "widgets")
	bareB, _ := newSourceRepo(t, root, "gadgets")
	t.Setenv("BILGE_PUMP_E2E_PASSPHRASE", "correct horse battery staple example")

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
        - name: example-org/gadgets
          url: %q
destinations:
  - name: primary
    format: %s
    storage:
      type: filesystem
      filesystem:
        path: %q
    encryption:
      mode: age
      wrappers:
        - type: passphrase
          passphrase: env:BILGE_PUMP_E2E_PASSPHRASE
policies:
  - name: nightly
    sources: [local]
    destinations: [primary]
    retention:
      keepLast: 2
    drill:
      enabled: true
      sampleSize: 2
`, filepath.Join(root, "cache"), fileURL(bareA), fileURL(bareB), formatName, filepath.Join(root, "backups"))
	cfg, err := config.Parse([]byte(yaml), config.YAML)
	if err != nil {
		t.Fatal(err)
	}
	rec := &engine.Recorder{}
	e, err := engine.New(ctx, engine.Options{Config: cfg, Events: rec})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	// First backup.
	r1, err := e.Backup(ctx, engine.BackupRequest{Policy: "nightly"})
	if err != nil {
		t.Fatal(err)
	}
	if r1.Status != engine.StatusSuccess {
		t.Fatalf("run 1 status %s: %+v", r1.Status, r1)
	}
	if r1.Stats.UnitsSucceeded != 2 {
		t.Fatalf("run 1 units ok = %d, want 2", r1.Stats.UnitsSucceeded)
	}
	// Metrics are labelled by policy: every per-run event must carry it.
	for _, ev := range rec.Snapshot() {
		switch ev.Type {
		case engine.EvSnapshot, engine.EvUnitDone, engine.EvUnitStart, engine.EvRunDone:
			if ev.Policy != "nightly" {
				t.Errorf("%s event without policy: %+v", ev.Type, ev)
			}
		}
	}
	firstHead := git(t, workA, "rev-parse", "HEAD")

	// Change the source and back up again (twice, to exercise retention).
	time.Sleep(1100 * time.Millisecond) // distinct snapshot timestamps
	commitFile(t, workA, "CHANGELOG.md", "v2\n", "second commit")
	git(t, workA, "tag", "v2")
	git(t, workA, "push", "origin", "main", "--tags")
	r2, err := e.Backup(ctx, engine.BackupRequest{Policy: "nightly"})
	if err != nil || r2.Status != engine.StatusSuccess {
		t.Fatalf("run 2: %v %+v", err, r2)
	}
	time.Sleep(1100 * time.Millisecond)
	commitFile(t, workA, "NOTES.md", "v3\n", "third commit")
	git(t, workA, "push", "origin", "main")
	r3, err := e.Backup(ctx, engine.BackupRequest{Policy: "nightly"})
	if err != nil || r3.Status != engine.StatusSuccess {
		t.Fatalf("run 3: %v %+v", err, r3)
	}

	unitKey := ""
	for _, u := range r1.Units {
		if strings.HasSuffix(u.UnitKey, "/widgets") {
			unitKey = u.UnitKey
		}
	}
	snaps, err := e.Snapshots(ctx, "primary", model.SnapshotFilter{UnitKey: unitKey})
	if err != nil {
		t.Fatal(err)
	}
	// keepLast=2 leaves runs 2 and 3. The bundle format additionally keeps
	// the full bundle of run 1 because the later differentials depend on it.
	wantSnaps := 2
	if formatName == "bundle" {
		wantSnaps = 3
	}
	if len(snaps) != wantSnaps {
		t.Fatalf("after keepLast=2 pruning there should be %d snapshots, got %d", wantSnaps, len(snaps))
	}
	run2 := snaps[len(snaps)-2]
	run3 := snaps[len(snaps)-1]

	// Restore run 2 as a working tree.
	out := filepath.Join(root, "restored")
	rr, err := e.Restore(ctx, engine.RestoreRequest{Destination: "primary", SnapshotID: run2.ID, Target: engine.RestoreTarget{Type: engine.TargetLocal, Path: out}})
	if err != nil || rr.Status != engine.StatusSuccess {
		t.Fatalf("restore: %v %+v", err, rr)
	}
	if _, err := os.Stat(filepath.Join(out, "CHANGELOG.md")); err != nil {
		t.Fatalf("restored tree missing CHANGELOG.md from run 2: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "NOTES.md")); err == nil {
		t.Fatal("restored tree must not contain NOTES.md (added after run 2)")
	}
	if got := git(t, out, "rev-parse", "v2"); got == "" {
		t.Fatal("tag v2 missing after restore")
	}
	_ = firstHead

	// Point-in-time restore of the latest snapshot as a bare workspace.
	bareOut := filepath.Join(root, "restored-bare")
	rr, err = e.Restore(ctx, engine.RestoreRequest{Destination: "primary", UnitKey: unitKey, At: time.Now().Add(time.Hour), Target: engine.RestoreTarget{Type: engine.TargetLocal, Path: bareOut, Bare: true}})
	if err != nil || rr.Status != engine.StatusSuccess {
		t.Fatalf("bare restore: %v %+v", err, rr)
	}
	if _, err := os.Stat(filepath.Join(bareOut, model.WorkspaceManifest)); err != nil {
		t.Fatalf("bare restore missing manifest: %v", err)
	}

	// Restore into a fresh git remote.
	target := filepath.Join(root, "target.git")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, target, "init", "--bare")
	rr, err = e.Restore(ctx, engine.RestoreRequest{Destination: "primary", UnitKey: unitKey, Target: engine.RestoreTarget{Type: engine.TargetGit, URL: fileURL(target)}})
	if err != nil || rr.Status != engine.StatusSuccess {
		t.Fatalf("git restore: %v %+v", err, rr)
	}
	if got, want := git(t, target, "rev-parse", "refs/heads/main"), git(t, workA, "rev-parse", "HEAD"); got != want {
		t.Fatalf("git restore main = %s, want %s", got, want)
	}

	// Single file restore.
	var buf bytes.Buffer
	if err := e.RestoreFile(ctx, "primary", run3.ID, "main", "NOTES.md", &buf); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(buf.String()) != "v3" {
		t.Fatalf("restored file content %q", buf.String())
	}

	// Verification and drill.
	vr, err := e.Verify(ctx, engine.VerifyRequest{Deep: true, ReadDataPercent: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range vr {
		if v.Status != engine.StatusSuccess {
			t.Fatalf("verify %s: %+v", v.Destination, v)
		}
	}
	dr, err := e.Drill(ctx, engine.DrillRequest{Policy: "nightly"})
	if err != nil || dr.Status != engine.StatusSuccess {
		t.Fatalf("drill: %v %+v", err, dr)
	}
	if len(dr.ReportFiles) != 3 {
		t.Fatalf("drill reports: %v", dr.ReportFiles)
	}

	// Doctor and keyring status.
	rep := e.Doctor(ctx)
	if rep.Failed() {
		t.Fatalf("doctor failed: %+v", rep.Checks)
	}
	ks, err := e.KeyringStatus(ctx, "primary")
	if err != nil || !ks.Exists || ks.Identities != 1 {
		t.Fatalf("keyring status: %v %+v", err, ks)
	}
	if err := e.RotateKey(ctx, "primary"); err != nil {
		t.Fatal(err)
	}
	// Data written before rotation must still restore.
	out2 := filepath.Join(root, "restored-after-rotate")
	if rr, err := e.Restore(ctx, engine.RestoreRequest{Destination: "primary", SnapshotID: run2.ID, Target: engine.RestoreTarget{Type: engine.TargetLocal, Path: out2}}); err != nil || rr.Status != engine.StatusSuccess {
		t.Fatalf("restore after rotation: %v %+v", err, rr)
	}

	if len(rec.Snapshot()) == 0 {
		t.Fatal("no events recorded")
	}
}
