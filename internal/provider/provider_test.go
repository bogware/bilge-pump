package provider

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
)

func TestGlobMatch(t *testing.T) {
	cases := []struct {
		p, s string
		want bool
	}{
		{"example-org/*", "example-org/widgets", true},
		{"example-org/*", "example-org/sub/widgets", false},
		{"example-org/**", "example-org/sub/widgets", true},
		{"**/widgets", "contoso/project/widgets", true},
		{"Example-Org/W?dgets", "example-org/widgets", true},
		{"*/archive-*", "example-org/archive-2019", true},
		{"example-org/*", "other-org/widgets", false},
	}
	for _, c := range cases {
		if got := GlobMatch(c.p, c.s); got != c.want {
			t.Errorf("GlobMatch(%q, %q) = %v, want %v", c.p, c.s, got, c.want)
		}
	}
}

func repoUnit(name string, mod func(*model.RepoInfo)) model.Unit {
	r := &model.RepoInfo{Visibility: "private"}
	if mod != nil {
		mod(r)
	}
	return model.Unit{Type: model.UnitRepo, Provider: "github", Owner: "example-org", Name: name, Repo: r}
}

func TestFilter(t *testing.T) {
	f, err := NewFilter(config.Scope{
		Exclude:         []string{"example-org/legacy-*"},
		IncludeForks:    config.Bool(false),
		Visibility:      []string{"private", "internal"},
		ExcludeTopics:   []string{"no-backup"},
		MaxSizeMB:       100,
		PushedWithin:    config.Duration(30 * 24 * time.Hour),
		IncludeArchived: config.Bool(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	f.now = func() time.Time { return now }
	cases := map[string]struct {
		u    model.Unit
		want bool
	}{
		"plain":      {repoUnit("widgets", func(r *model.RepoInfo) { r.PushedAt = now }), true},
		"excluded":   {repoUnit("legacy-app", nil), false},
		"fork":       {repoUnit("forked", func(r *model.RepoInfo) { r.Fork = true }), false},
		"public":     {repoUnit("pub", func(r *model.RepoInfo) { r.Visibility = "public" }), false},
		"topic":      {repoUnit("t", func(r *model.RepoInfo) { r.Topics = []string{"No-Backup"} }), false},
		"too big":    {repoUnit("big", func(r *model.RepoInfo) { r.SizeKB = 200 * 1024 }), false},
		"stale":      {repoUnit("old", func(r *model.RepoInfo) { r.PushedAt = now.AddDate(-1, 0, 0) }), false},
		"archived":   {repoUnit("arch", func(r *model.RepoInfo) { r.Archived = true }), true},
		"org unit":   {model.Unit{Type: model.UnitOrg, Owner: "example-org"}, true},
		"org legacy": {model.Unit{Type: model.UnitOrg, Owner: "example-org", Name: "legacy-x"}, false},
	}
	for name, c := range cases {
		if got, reason := f.Match(c.u); got != c.want {
			t.Errorf("%s: got %v (%s), want %v", name, got, reason, c.want)
		}
	}
	if _, err := NewFilter(config.Scope{IncludeRegex: []string{"("}}); err == nil {
		t.Fatal("expected regex compile error")
	}
}

func TestWorkspaceWriterReader(t *testing.T) {
	dir := t.TempDir()
	// Stale metadata from a previous run must be removed.
	if err := os.MkdirAll(filepath.Join(dir, "metadata"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "metadata", "stale.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := NewWorkspaceWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	rw, err := w.Records(model.ArtifactIssues, "issues")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := rw.Write(map[string]any{"number": i, "title": "<b>html stays</b>"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := rw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Document(model.ArtifactLabels, "labels", []string{"bug", "docs"}); err != nil {
		t.Fatal(err)
	}
	p, err := w.Attachment(model.ArtifactReleaseAssets, "releases/1/app.zip", strings.NewReader("binary"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Records(model.ArtifactIssues, "../escape"); err == nil {
		t.Fatal("path traversal not rejected")
	}
	w.Skip(model.ArtifactDiscussions, "disabled")
	w.Warn("partial: %d", 1)

	entries, skipped, warnings := w.Result()
	if len(entries) != 3 || len(skipped) != 1 || len(warnings) != 1 {
		t.Fatalf("result: %+v %+v %+v", entries, skipped, warnings)
	}
	for _, e := range entries {
		if e.Kind == model.ArtifactIssues && (e.Count != 3 || e.SHA256 == "") {
			t.Fatalf("issues entry wrong: %+v", e)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "metadata", "stale.json")); err == nil {
		t.Fatal("stale metadata not removed")
	}

	r := NewWorkspaceReader(dir)
	n := 0
	err = r.Records("issues", func(decode func(any) error) error {
		var v struct {
			Number int    `json:"number"`
			Title  string `json:"title"`
		}
		if err := decode(&v); err != nil {
			return err
		}
		if v.Title != "<b>html stays</b>" {
			t.Fatalf("title escaped: %q", v.Title)
		}
		n++
		return nil
	})
	if err != nil || n != 3 {
		t.Fatalf("read %d records: %v", n, err)
	}
	var labels []string
	if err := r.Document("labels", &labels); err != nil || len(labels) != 2 {
		t.Fatalf("labels: %v %v", labels, err)
	}
	if !r.Has("issues") || r.Has("missing") {
		t.Fatal("Has wrong")
	}
	if err := r.Records("missing", func(func(any) error) error { return nil }); err != nil {
		t.Fatal("missing stream should not error")
	}
	rc, err := r.Attachment(p)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "binary" {
		t.Fatalf("attachment = %q", b)
	}
	if _, err := r.Attachment("metadata/issues.jsonl"); err == nil {
		t.Fatal("attachment outside attachments dir accepted")
	}
}

func TestWorkspaceReaderRefusesSymlinksOutOfMetadata(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "ws")
	secret := filepath.Join(root, "host-secret.txt")
	if err := os.WriteFile(secret, []byte("host secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	att := filepath.Join(ws, "metadata", "attachments", "releases")
	if err := os.MkdirAll(att, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(att, "abs.zip")); err != nil {
		t.Skip("symlinks not supported:", err)
	}
	// A relative chain: b -> ../../.. (the workspace root's parent) and
	// rel.zip -> b/host-secret.txt.
	if err := os.Symlink(filepath.Join("..", "..", ".."), filepath.Join(att, "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("b", "host-secret.txt"), filepath.Join(att, "rel.zip")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(ws, "metadata", "issues.jsonl")); err != nil {
		t.Fatal(err)
	}
	r := NewWorkspaceReader(ws)
	for _, p := range []string{"metadata/attachments/releases/abs.zip", "metadata/attachments/releases/rel.zip"} {
		if rc, err := r.Attachment(p); err == nil {
			b, _ := io.ReadAll(rc)
			rc.Close()
			t.Fatalf("%s followed a symlink out of the workspace: %q", p, b)
		}
	}
	err := r.Records("issues", func(func(any) error) error { t.Fatal("read a host file as records"); return nil })
	if err == nil {
		t.Fatal("records through a symlink out of the workspace")
	}
}
