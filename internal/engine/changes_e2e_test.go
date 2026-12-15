package engine_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/engine"
	"github.com/bogware/bilge-pump/internal/notify"
)

type recordingNotifier struct {
	mu     sync.Mutex
	events []notify.Event
}

func (r *recordingNotifier) Notify(_ context.Context, _ []string, ev notify.Event) []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

func (r *recordingNotifier) take(kind string) []notify.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []notify.Event
	for _, e := range r.events {
		if e.Type == kind {
			out = append(out, e)
		}
	}
	r.events = nil
	return out
}

// TestSourceAlerts damages sources between runs and checks what is reported.
func TestSourceAlerts(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	for _, gitEngine := range []string{"system", "builtin"} {
		t.Run(gitEngine, func(t *testing.T) { runSourceAlerts(t, gitEngine) })
	}
}

func runSourceAlerts(t *testing.T, gitEngine string) {
	ctx := context.Background()
	root := t.TempDir()
	bareA, workA := newSourceRepo(t, root, "widgets")
	bareB, _ := newSourceRepo(t, root, "gadgets")
	bareC, _ := newSourceRepo(t, root, "gizmos")
	n := &recordingNotifier{}
	open := func(repos map[string]string) *engine.Engine {
		t.Helper()
		var list strings.Builder
		for name, url := range repos {
			fmt.Fprintf(&list, "        - {name: example-org/%s, url: %q}\n", name, fileURL(url))
		}
		cfg, err := config.Parse([]byte(fmt.Sprintf(`
version: 1
workspace: {cacheDir: %q}
git: {engine: %s, lfs: false}
sources:
  - name: local
    type: plaingit
    plaingit:
      repositories:
%sdestinations:
  - name: primary
    format: mirror
    storage: {type: filesystem, filesystem: {path: %q}}
    encryption: {mode: none}
notifications:
  - {name: ops, type: webhook, webhook: {url: "https://hooks.example.com/bilge-pump"}}
policies:
  - {name: nightly, sources: [local], destinations: [primary], notifications: [ops], incremental: {fullEvery: 100000h}}
`, filepath.Join(root, "cache"), gitEngine, list.String(), filepath.Join(root, "backups"))), config.YAML)
		if err != nil {
			t.Fatal(err)
		}
		e, err := engine.New(ctx, engine.Options{Config: cfg, Notifier: n})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	run := func(e *engine.Engine) *engine.RunResult {
		t.Helper()
		res, err := e.Backup(ctx, engine.BackupRequest{})
		if err != nil || res.Status != engine.StatusSuccess {
			t.Fatalf("backup: %v %+v", err, res)
		}
		return res
	}
	changes := func(res *engine.RunResult, name string) *engine.RefChanges {
		for _, u := range res.Units {
			if u.Unit.Name == name {
				return u.Changes
			}
		}
		t.Fatalf("no unit %s", name)
		return nil
	}

	git(t, workA, "tag", "v1")
	git(t, workA, "branch", "topic")
	git(t, workA, "push", "-q", "origin", "HEAD", "v1", "topic")
	branch := strings.TrimSpace(git(t, workA, "branch", "--show-current"))

	e := open(map[string]string{"widgets": bareA, "gadgets": bareB})
	if res := run(e); len(res.NewUnits) != 0 || len(n.take(notify.EventSourceAlert)) != 0 {
		t.Errorf("first backup reports changes: %+v", res.NewUnits)
	}

	// Ordinary work: a commit, and a deleted topic branch.
	commitFile(t, workA, "two.txt", "two\n", "two")
	git(t, workA, "push", "-q", "origin", "HEAD", ":topic")
	if c := changes(run(e), "widgets"); c == nil || c.Updated != 1 || len(c.Deleted) != 1 || len(c.Rewritten) != 0 || len(c.Alerts) != 0 {
		t.Errorf("ordinary work: %+v", c)
	}
	if a := n.take(notify.EventSourceAlert); len(a) != 0 {
		t.Errorf("ordinary work raised %+v", a)
	}

	// The default branch is force-pushed and a tag moves.
	git(t, workA, "commit", "-q", "--amend", "-m", "rewritten")
	git(t, workA, "tag", "-f", "v1")
	git(t, workA, "push", "-q", "--force", "origin", "HEAD", "v1")
	c := changes(run(e), "widgets")
	if c == nil || len(c.Rewritten) != 1 || c.Rewritten[0] != "refs/heads/"+branch || len(c.MovedTags) != 1 || len(c.Alerts) != 2 {
		t.Fatalf("force push: %+v", c)
	}
	a := n.take(notify.EventSourceAlert)
	if len(a) != 1 || len(a[0].Failures) != 2 || a[0].Severity != "warning" {
		t.Fatalf("force push raised %+v", a)
	}
	run(e)
	if a := n.take(notify.EventSourceAlert); len(a) != 0 {
		t.Errorf("the same change is reported again: %+v", a)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	// A repository disappears and another one appears.
	if err := os.RemoveAll(bareB); err != nil {
		t.Fatal(err)
	}
	e = open(map[string]string{"widgets": bareA, "gizmos": bareC})
	defer func() { e.Close() }()
	res := run(e)
	if len(res.NewUnits) != 1 || !strings.Contains(res.NewUnits[0], "gizmos") || len(res.MissingUnits) != 1 || !strings.Contains(res.MissingUnits[0], "gadgets") {
		t.Errorf("new %v, missing %v", res.NewUnits, res.MissingUnits)
	}
	if a := n.take(notify.EventSourceAlert); len(a) != 1 || !strings.Contains(a[0].Failures[0], "no longer found") {
		t.Errorf("missing repository raised %+v", a)
	}
	if res := run(e); len(res.MissingUnits) != 0 || len(n.take(notify.EventSourceAlert)) != 0 {
		t.Errorf("missing repository is reported again: %v", res.MissingUnits)
	}
}
