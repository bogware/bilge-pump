package model

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// FuzzReadManifest decodes arbitrary manifest.json content. Accepted
// manifests must survive WriteManifest/ReadManifest unchanged.
func FuzzReadManifest(f *testing.F) {
	for _, s := range []string{
		`{}`,
		`{"formatVersion":1,"unit":{"type":"repo","provider":"github","host":"github.com","owner":"example-org","name":"widgets"},"capturedAt":"2026-01-02T03:04:05Z","refs":{"refs/heads/main":"0123456789abcdef0123456789abcdef01234567"},"headRef":"refs/heads/main","artifacts":[{"kind":"git","count":1}],"fsckPassed":true}`,
		`{"formatVersion":99}`,
		`{"formatVersion":-1}`,
		`{"capturedAt":"not a time"}`,
		`{"artifacts":null,"refs":{"":""},"skipped":[{"kind":"wiki","reason":"x"}]}`,
		`[]`, `null`, `{"formatVersion":1e3}`, `{"lfsBytes":-9223372036854775808}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		ws := t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, WorkspaceManifest), data, 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := ReadManifest(ws)
		if err != nil {
			return
		}
		if m.FormatVersion > ManifestFormatVersion {
			t.Fatalf("accepted newer format version %d", m.FormatVersion)
		}
		for _, a := range m.Artifacts {
			_, _ = m.Artifact(a.Kind)
		}
		if m.FormatVersion == 0 {
			// WriteManifest stamps the current version.
			m.FormatVersion = ManifestFormatVersion
		}
		if err := WriteManifest(ws, m); err != nil {
			t.Fatal(err)
		}
		again, err := ReadManifest(ws)
		if err != nil {
			t.Fatalf("re-reading written manifest: %v", err)
		}
		a, _ := json.Marshal(m)
		b, _ := json.Marshal(again)
		if string(a) != string(b) {
			t.Fatalf("manifest round trip changed:\n%s\n%s", a, b)
		}
	})
}

// FuzzSnapshotInfoJSON decodes snapshot descriptions and exercises the
// filter and lock helpers on them.
func FuzzSnapshotInfoJSON(f *testing.F) {
	for _, s := range []string{
		`{"id":"20260102T030405Z-0011aabb","unitKey":"github/github.com/example-org/repo/widgets","time":"2026-01-02T03:04:05Z","tags":{"run":"r1"},"legalHold":true}`,
		`{"retainUntil":"9999-12-31T23:59:59Z"}`,
		`{"time":"0001-01-01T00:00:00Z","tags":null}`,
		`{}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var s SnapshotInfo
		if json.Unmarshal(data, &s) != nil {
			return
		}
		_ = s.RunID()
		_ = s.Locked(s.Time)
		if !(SnapshotFilter{}).Match(s) {
			t.Fatal("empty filter must match every snapshot")
		}
		if !(SnapshotFilter{UnitKey: s.UnitKey, Tags: s.Tags, Before: s.Time, After: s.Time}).Match(s) {
			t.Fatalf("snapshot does not match a filter built from itself: %+v", s)
		}
		out, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var back SnapshotInfo
		if err := json.Unmarshal(out, &back); err != nil {
			t.Fatalf("re-decoding %s: %v", out, err)
		}
	})
}

// FuzzUnitKey checks that unit keys built from arbitrary provider data are
// path safe: no empty, "." or ".." segments, no backslashes or control
// characters, and segment sanitising is injective enough that different
// names never collapse to the same key.
func FuzzUnitKey(f *testing.F) {
	f.Add("github", "github.com", "example-org", "widgets", "other")
	f.Add("azuredevops", "dev.azure.com", "contoso/Project One", "repo:with*chars", "repo:with*chars ")
	f.Add("", "", "", "", ".")
	f.Add("..", "..", "../..", "..", "~2E~2E")
	f.Add(" a ", "h\\x", "a//b", "C:", "c~3A")
	f.Fuzz(func(t *testing.T, provider, host, owner, name, other string) {
		for _, typ := range []UnitType{UnitRepo, UnitOrg, UnitGist} {
			u := Unit{Type: typ, Provider: provider, Host: host, Owner: owner, Name: name}
			k := u.Key()
			for _, seg := range strings.Split(k, "/") {
				if seg == "" || seg == "." || seg == ".." {
					t.Fatalf("Key() of %+v has unsafe segment %q: %q", u, seg, k)
				}
			}
			if strings.ContainsAny(k, "\\:") || strings.IndexFunc(k, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
				t.Fatalf("Key() of %+v contains unsafe characters: %q", u, k)
			}
			if strings.TrimSpace(name) != strings.TrimSpace(other) && strings.TrimSpace(name) != "" && strings.TrimSpace(other) != "" {
				v := u
				v.Name = other
				if v.Key() == k && !reflect.DeepEqual(u, v) {
					t.Fatalf("distinct names %q and %q share key %q", name, other, k)
				}
			}
		}
	})
}
