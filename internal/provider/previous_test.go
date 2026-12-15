package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bogware/bilge-pump/internal/model"
)

func idKey(b []byte) (string, error) {
	var r struct {
		ID string `json:"id"`
	}
	err := json.Unmarshal(b, &r)
	return r.ID, err
}

// captureOnce writes a small capture. Without finish it stops halfway, as a
// failed capture does.
func captureOnce(t *testing.T, ws string, finish bool) *Previous {
	t.Helper()
	w, err := NewWorkspaceWriterReusing(ws, func(*model.UnitManifest) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	prev := w.Previous()
	rw, err := w.Records(model.ArtifactIssues, "items")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "a"} {
		if err := rw.Write(map[string]string{"id": id, "text": "item " + id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := rw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Attachment(model.ArtifactIssues, "files/one.txt", strings.NewReader("content")); err != nil {
		t.Fatal(err)
	}
	if !finish {
		return prev
	}
	if err := w.Finish(); err != nil {
		t.Fatal(err)
	}
	entries, _, _ := w.Result()
	if err := model.WriteManifest(ws, &model.UnitManifest{CapturedAt: time.Now(), Artifacts: entries, Warnings: []string{"item 7 not captured"}}); err != nil {
		t.Fatal(err)
	}
	return prev
}

func TestPreviousCapture(t *testing.T) {
	ws := t.TempDir()
	if captureOnce(t, ws, true) != nil {
		t.Fatal("the first capture has a previous one")
	}
	if _, err := os.Stat(filepath.Join(ws, previousDir)); !os.IsNotExist(err) {
		t.Fatalf("previous capture left in the workspace: %v", err)
	}
	// A failed capture must not cost the completed one, however often.
	for range 2 {
		if captureOnce(t, ws, false) == nil {
			t.Fatal("no previous capture")
		}
	}
	w, err := NewWorkspaceWriterReusing(ws, func(*model.UnitManifest) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	prev := w.Previous()
	recs := prev.Records("items", idKey)
	got, ok := recs.Get("a")
	if !ok || len(got) != 2 || !strings.Contains(string(got[1]), "item a") {
		t.Errorf("records of a = %s, %v", got, ok)
	}
	if got, ok := recs.Get("zzz"); !ok || len(got) != 0 {
		t.Errorf("unknown key = %s, %v; want none from an available stream", got, ok)
	}
	recs.Close()
	if !prev.Warned("item 7 ") || prev.Warned("item 8 ") {
		t.Error("Warned does not match the manifest")
	}
	if !prev.Settled(time.Now().Add(-time.Hour)) || prev.Settled(time.Now()) || prev.Settled(time.Time{}) {
		t.Error("Settled: want only clearly older items")
	}

	for rel, want := range map[string]bool{
		"metadata/attachments/files/one.txt":       true,
		"metadata/attachments/files/two.txt":       false,
		"metadata/attachments/../../manifest.json": false,
		"manifest.json": false,
	} {
		if ok := w.ReuseAttachment(model.ArtifactIssues, rel, -1); ok != want {
			t.Errorf("ReuseAttachment(%s) = %v, want %v", rel, ok, want)
		}
	}
	if w.ReuseAttachment(model.ArtifactIssues, "metadata/attachments/files/one.txt", 99) {
		t.Error("attachment of another size reused")
	}
	if b, err := os.ReadFile(filepath.Join(ws, "metadata", "attachments", "files", "one.txt")); err != nil || string(b) != "content" {
		t.Errorf("reused attachment = %q, %v", b, err)
	}
	if entries, _, _ := w.Result(); len(entries) != 1 || entries[0].Count != 1 || entries[0].Bytes != 7 {
		t.Errorf("entries = %+v", entries)
	}

	// Damaged records are not reused.
	f := filepath.Join(ws, previousDir, "metadata", "items.jsonl")
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(strings.Replace(string(b), "item b", "item X", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if prev.Records("items", idKey) != nil {
		t.Error("a stream that does not match its checksum was accepted")
	}
}

func TestNoPreviousCapture(t *testing.T) {
	var p *Previous
	recs := p.Records("items", idKey)
	defer recs.Close()
	if _, ok := recs.Get("a"); ok || p.Warned("") || p.Settled(time.Unix(1, 0)) {
		t.Error("a missing previous capture holds something")
	}
	ws := t.TempDir()
	captureOnce(t, ws, true)
	w, err := NewWorkspaceWriterReusing(ws, func(*model.UnitManifest) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	if PreviousOf(w) != nil {
		t.Error("an unusable previous capture is offered")
	}
}

func TestFailedAttachmentLeavesNoFile(t *testing.T) {
	ws := t.TempDir()
	w, err := NewWorkspaceWriter(ws)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Attachment(model.ArtifactIssues, "cut.bin", &failingReader{}); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(filepath.Join(ws, "metadata", "attachments", "cut.bin")); !os.IsNotExist(err) {
		t.Errorf("half a file stays in the workspace: %v", err)
	}
}

type failingReader struct{ n int }

func (r *failingReader) Read(p []byte) (int, error) {
	if r.n++; r.n > 1 {
		return 0, os.ErrDeadlineExceeded
	}
	return copy(p, "half"), nil
}
