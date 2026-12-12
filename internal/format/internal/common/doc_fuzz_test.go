package common

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/memory"
)

// FuzzSnapshotDoc stores arbitrary snapshot.json, state.json and index
// documents and loads them through the Store. Nothing may panic, and a
// document returned for an id must describe that id (a tampered index or
// document must not make LoadDoc hand back a different snapshot).
func FuzzSnapshotDoc(f *testing.F) {
	valid := `{"formatVersion":1,"format":"bundle","id":"20260102T030405Z-0011aabb","unitKey":"u/k","unit":{"type":"repo","provider":"github","host":"github.com","owner":"example-org","name":"widgets"},"time":"2026-01-02T03:04:05Z","encrypted":false,"codec":"zstd","size":10,"objects":[{"name":"repo.bundle","key":"units/u/k/snapshots/20260102T030405Z-0011aabb/repo.bundle","size":10,"sha256":"00","codec":"zstd"}],"manifest":{"formatVersion":1,"refs":{"refs/heads/main":"0123"},"artifacts":[{"kind":"git","count":1}]}}`
	for _, s := range []struct{ doc, state, index string }{
		{valid, `{"legalHold":true,"retainUntil":"2030-01-01T00:00:00Z","updated":"2026-01-02T03:04:05Z"}`, `{"unitKey":"u/k"}`},
		{valid, ``, ``},
		{`{"formatVersion":2,"id":"20260102T030405Z-0011aabb"}`, ``, `{"unitKey":"u/k"}`},
		{`{"id":"other","unitKey":"x"}`, `{}`, `{"unitKey":"u/k"}`},
		{`{"id":"20260102T030405Z-0011aabb","manifestObject":{"name":"manifest.json","key":"k"}}`, `[]`, `{"unitKey":"../../x"}`},
		{`null`, `null`, `null`},
		{`{"objects":null,"tags":{"run":"r"},"manifest":null}`, `{"retainUntil":"bad"}`, `{"unitKey":""}`},
	} {
		f.Add([]byte(s.doc), []byte(s.state), []byte(s.index))
	}
	const id = "20260102T030405Z-0011aabb"
	const unitKey = "u/k"
	f.Fuzz(func(t *testing.T, doc, state, index []byte) {
		ctx := context.Background()
		b := memory.New("fuzz")
		put := func(key string, data []byte) {
			if len(data) == 0 {
				return
			}
			if err := b.Put(ctx, key, bytes.NewReader(data), int64(len(data)), storage.PutOptions{}); err != nil {
				t.Fatal(err)
			}
		}
		put(DocKey(unitKey, id), doc)
		put(StateKey(unitKey, id), state)
		put(IndexKey(id), index)
		s := &Store{B: b, Format: "bundle", Dest: "fuzz", CacheDir: t.TempDir()}

		docs, err := s.ListDocs(ctx, model.SnapshotFilter{})
		if err == nil {
			for _, d := range docs {
				info := s.Info(d)
				if !(model.SnapshotFilter{}).Match(info) {
					t.Fatal("empty filter must match")
				}
				_, _ = d.Object("repo.bundle")
				_ = s.docObjectKeys(d)
				if d.Manifest != nil {
					if _, err := s.LoadManifest(ctx, d); err != nil {
						t.Fatalf("embedded manifest: %v", err)
					}
				}
				if _, err := json.Marshal(d); err != nil {
					t.Fatalf("re-encoding document: %v", err)
				}
			}
		}
		// Twice: the second read is served from the local document cache.
		for range 2 {
			d, err := s.LoadDoc(ctx, id)
			if err != nil {
				continue
			}
			if d.ID != id {
				t.Fatalf("LoadDoc(%q) returned document for %q", id, d.ID)
			}
			if d.FormatVersion > DocFormatVersion {
				t.Fatalf("accepted newer document version %d", d.FormatVersion)
			}
		}
	})
}
