package common

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/storage"
)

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
		i := strings.Index(oi.Key, "/snapshots/")
		if i < 0 {
			return nil
		}
		rest := oi.Key[i+len("/snapshots/"):]
		id, _, ok := strings.Cut(rest, "/")
		if !ok {
			return nil
		}
		prefix := oi.Key[:i] + "/snapshots/" + id + "/"
		g := groups[prefix]
		if g == nil {
			g = &group{unitKey: strings.TrimPrefix(oi.Key[:i], UnitsPrefix), id: id}
			groups[prefix] = g
		}
		g.keys = append(g.keys, oi.Key)
		if strings.HasSuffix(oi.Key, "/"+DocName) {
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
