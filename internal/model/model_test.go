package model

import (
	"strings"
	"testing"
	"time"
)

func TestUnitKeyIsStableAndSafe(t *testing.T) {
	u := Unit{Type: UnitRepo, Provider: "azuredevops", Host: "dev.azure.com", Owner: "contoso/Project One", Name: "repo:with*chars"}
	k := u.Key()
	if strings.ContainsAny(k, " :*") {
		t.Fatalf("key contains unsafe characters: %s", k)
	}
	if !strings.HasPrefix(k, "azuredevops/dev.azure.com/contoso/Project~20One/repo/") {
		t.Fatalf("unexpected key layout: %s", k)
	}
	if u.Key() != k {
		t.Fatal("key not deterministic")
	}
	dots := Unit{Type: UnitRepo, Provider: "github", Host: "github.com", Owner: "..", Name: "."}
	if strings.Contains(dots.Key(), "/../") || strings.HasSuffix(dots.Key(), "/.") {
		t.Fatalf("dot segments not escaped: %s", dots.Key())
	}
}

func TestSecretPlaceholder(t *testing.T) {
	if got := SecretPlaceholder("npm-token.v2"); got != "BILGE_PUMP_PLACEHOLDER_NPM_TOKEN_V2" {
		t.Fatalf("got %s", got)
	}
}

func TestSnapshotFilterAndLocks(t *testing.T) {
	now := time.Now()
	s := SnapshotInfo{UnitKey: "github/github.com/example-org/repo/widgets", Time: now, Tags: map[string]string{TagPolicy: "nightly"}}
	if !(SnapshotFilter{UnitKeyPrefix: "github/github.com/example-org/", Tags: map[string]string{TagPolicy: "nightly"}}).Match(s) {
		t.Fatal("expected match")
	}
	if (SnapshotFilter{Before: now.Add(-time.Hour)}).Match(s) {
		t.Fatal("before filter should exclude")
	}
	if s.Locked(now) {
		t.Fatal("not locked")
	}
	s.RetainUntil = now.Add(time.Hour)
	if !s.Locked(now) {
		t.Fatal("should be locked")
	}
}

func TestNewIDSortable(t *testing.T) {
	a := NewID(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	b := NewID(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC))
	if a >= b {
		t.Fatalf("ids not sortable: %s %s", a, b)
	}
}

func TestManifestRoundTripAndVersionGuard(t *testing.T) {
	dir := t.TempDir()
	m := &UnitManifest{Unit: Unit{Type: UnitRepo, Provider: "github", Owner: "example-org", Name: "widgets"}, Refs: map[string]string{"refs/heads/main": "abc"}}
	if err := WriteManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	got, err := ReadManifest(dir)
	if err != nil || got.Refs["refs/heads/main"] != "abc" || got.FormatVersion != ManifestFormatVersion {
		t.Fatalf("round trip failed: %v %+v", err, got)
	}
	m.FormatVersion = ManifestFormatVersion + 1
	if err := WriteManifest(dir, m); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(dir); err == nil {
		t.Fatal("expected newer-version error")
	}
}

func TestArtifactSetSorted(t *testing.T) {
	s := NewArtifactSet(ArtifactWiki, ArtifactGit, ArtifactKind("future-kind"))
	got := s.Sorted()
	if got[0] != ArtifactGit || got[1] != ArtifactWiki || got[2] != "future-kind" {
		t.Fatalf("sorted = %v", got)
	}
}

func TestDisplayKey(t *testing.T) {
	for key, want := range map[string]string{
		"github/github.com/example-org/repo/widgets":          "example-org/widgets",
		"azuredevops/dev.azure.com/contoso/Payments/repo/api": "contoso/Payments/api",
		"github/github.com/example-org/org":                   "example-org (org)",
		"plaingit/local/acme/repo/infra":                      "acme/infra",
		"something-else":                                      "something-else",
	} {
		if got := DisplayKey(key); got != want {
			t.Errorf("DisplayKey(%q) = %q, want %q", key, got, want)
		}
	}
}
