package common

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/storage"
)

// snapshotIDPattern matches snapshot IDs (model.NewID).
var snapshotIDPattern = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}$`)

// ParseSnapshotKey splits a key of the form
// "units/<unitKey>/snapshots/<id>/<name>" into its parts. Unit keys have a
// variable number of segments and may themselves contain "snapshots" or
// "mirror" (a repository named "snapshots"), so the key is parsed from its
// end: snapshot objects are always exactly one level below a valid
// snapshot ID.
func ParseSnapshotKey(key string) (unitKey, id, name string, ok bool) {
	rest, found := strings.CutPrefix(key, UnitsPrefix)
	if !found {
		return "", "", "", false
	}
	segs := strings.Split(rest, "/")
	n := len(segs)
	if n < 4 || segs[n-3] != "snapshots" || !snapshotIDPattern.MatchString(segs[n-2]) || segs[n-1] == "" {
		return "", "", "", false
	}
	unitKey = strings.Join(segs[:n-3], "/")
	if unitKey == "" || slices.Contains(segs[:n-3], "") {
		return "", "", "", false
	}
	return unitKey, segs[n-2], segs[n-1], true
}

// CleanupOrphans deletes objects under snapshot prefixes that have no
// snapshot.json (interrupted writes) and whose newest object is older than
// minAge, plus index entries pointing at missing snapshots. Objects under
// retention are skipped. It returns the number of objects deleted.
func CleanupOrphans(ctx context.Context, s *Store, minAge time.Duration) (int, error) {
	type group struct {
		keys    []string
		hasDoc  bool
		newest  time.Time
		unitKey string
		id      string
	}
	groups := map[string]*group{}
	err := s.B.List(ctx, UnitsPrefix, func(oi storage.ObjectInfo) error {
		unitKey, id, name, ok := ParseSnapshotKey(oi.Key)
		if !ok {
			return nil // mirror files, leases, ...
		}
		prefix := SnapshotPrefix(unitKey, id)
		g := groups[prefix]
		if g == nil {
			g = &group{unitKey: unitKey, id: id}
			groups[prefix] = g
		}
		g.keys = append(g.keys, oi.Key)
		if name == DocName {
			g.hasDoc = true
		}
		if oi.ModTime.After(g.newest) {
			g.newest = oi.ModTime
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("listing for orphan cleanup: %w", err)
	}
	// Files of the mirror format belong to a unit with snapshots; a key
	// such as units/<unit>/mirror/repo/refs/heads/snapshots/<id>/x only
	// looks like a snapshot object.
	liveUnits := map[string]bool{}
	for _, g := range groups {
		if g.hasDoc {
			liveUnits[g.unitKey] = true
		}
	}
	insideLiveMirror := func(unitKey string) bool {
		for u := range liveUnits {
			if strings.HasPrefix(unitKey, u+"/mirror/") {
				return true
			}
		}
		return false
	}
	deleted := 0
	cutoff := time.Now().Add(-minAge)
	live := map[string]bool{}
	for _, g := range groups {
		if g.hasDoc {
			live[g.id] = true
			continue
		}
		if g.newest.After(cutoff) {
			continue // possibly a write in progress
		}
		if insideLiveMirror(g.unitKey) {
			continue
		}
		for _, k := range g.keys {
			if err := s.B.Delete(ctx, k); err != nil {
				if errors.Is(err, storage.ErrImmutable) {
					continue
				}
				return deleted, err
			}
			deleted++
		}
	}
	var stale []string
	err = s.B.List(ctx, IndexPrefix, func(oi storage.ObjectInfo) error {
		id := strings.TrimSuffix(strings.TrimPrefix(oi.Key, IndexPrefix), ".json")
		if !live[id] && oi.ModTime.Before(cutoff) {
			stale = append(stale, oi.Key)
		}
		return nil
	})
	if err != nil {
		return deleted, err
	}
	for _, k := range stale {
		if err := s.B.Delete(ctx, k); err == nil {
			deleted++
		}
	}
	return deleted, nil
}

// Sampled deterministically selects roughly pct percent of keys.
func Sampled(key string, pct float64) bool {
	if pct <= 0 {
		return false
	}
	if pct >= 100 {
		return true
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return float64(h.Sum32()%10000) < pct*100
}
