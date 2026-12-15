package engine

import (
	"fmt"
	"hash/fnv"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/lock"
	"github.com/bogware/bilge-pump/internal/model"
)

// maxShards bounds the number of parts a policy can be split into.
const maxShards = 100

// shard is one part of a policy that is split across several runs. The zero
// value stands for the whole policy.
type shard struct{ index, count int }

// parseShard reads "INDEX/COUNT", for example "2/4".
func parseShard(s string) (shard, error) {
	if s == "" {
		return shard{}, nil
	}
	a, b, ok := strings.Cut(s, "/")
	i, err1 := strconv.Atoi(strings.TrimSpace(a))
	n, err2 := strconv.Atoi(strings.TrimSpace(b))
	if !ok || err1 != nil || err2 != nil || n < 1 || n > maxShards || i < 1 || i > n {
		return shard{}, fmt.Errorf("shard %q must be INDEX/COUNT, such as 1/4, with a count of at most %d", s, maxShards)
	}
	return shard{i, n}, nil
}

// has reports whether a unit belongs to the shard. The assignment depends on
// the unit alone, so it is the same in every run and for every task.
func (s shard) has(unitKey string) bool {
	if s.count <= 1 {
		return true
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(unitKey))
	return int(h.Sum32()%uint32(s.count)) == s.index-1 //nolint:gosec // at most maxShards
}

// first reports whether the shard does the work that is done once per policy.
func (s shard) first() bool { return s.index <= 1 }

// suffix distinguishes files of parallel shards.
func (s shard) suffix() string {
	if s.count <= 1 {
		return ""
	}
	return fmt.Sprintf("-%d-of-%d", s.index, s.count)
}

func (s shard) of(units []discovered) []discovered {
	return slices.DeleteFunc(slices.Clone(units), func(d discovered) bool { return !s.has(d.unit.Key()) })
}

// lockRun claims a policy (or one shard of it) for a whole run. ok is false
// when another run holds it: a first backup of a large organization can take
// longer than the schedule interval, and a second run would only compete
// with it for the same repositories and API budget.
func (e *Engine) lockRun(pol *config.Policy, s shard) (release func(), ok bool, err error) {
	p := filepath.Join(e.cfg.Workspace.CacheDir, "state", "run-"+model.SanitizeKeySegment(pol.Name)+s.suffix()+".lock")
	fl, ok, err := lock.TryLockFile(p)
	if err != nil || !ok {
		return nil, false, err
	}
	return func() { _ = fl.Unlock() }, true, nil
}

// wholePolicy reports whether req covers everything in the policy or shard.
func wholePolicy(req BackupRequest) bool {
	return !req.DryRun && len(req.Units) == 0 && len(req.Sources) == 0 && len(req.Destinations) == 0
}
