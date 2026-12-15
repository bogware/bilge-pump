package engine

import (
	"fmt"
	"testing"

	"github.com/bogware/bilge-pump/internal/model"
)

func TestParseShard(t *testing.T) {
	for in, want := range map[string]shard{"": {}, "1/1": {1, 1}, "2/4": {2, 4}, " 3 / 3 ": {3, 3}, "100/100": {100, 100}} {
		if got, err := parseShard(in); err != nil || got != want {
			t.Errorf("parseShard(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"1", "/", "0/2", "3/2", "-1/2", "1/0", "a/b", "1/101", "1/2/3"} {
		if got, err := parseShard(in); err == nil {
			t.Errorf("parseShard(%q) = %v, want an error", in, got)
		}
	}
}

func TestShardsCoverEveryUnitOnce(t *testing.T) {
	const units = 5000
	for _, count := range []int{1, 2, 4, 7, 100} {
		for i := range units {
			key := model.Unit{Type: model.UnitRepo, Provider: "github", Host: "github.com", Owner: "example-org", Name: fmt.Sprintf("repo-%d", i)}.Key()
			n := 0
			for idx := 1; idx <= count; idx++ {
				if (shard{idx, count}).has(key) {
					n++
				}
			}
			if n != 1 || !(shard{}).has(key) {
				t.Fatalf("%d shards: %s is in %d of them", count, key, n)
			}
		}
	}
	for idx := 1; idx <= 4; idx++ {
		n := 0
		for i := range units {
			if (shard{idx, 4}).has(fmt.Sprintf("github/github.com/example-org/repo/repo-%d", i)) {
				n++
			}
		}
		if n < units/4*8/10 || n > units/4*12/10 {
			t.Errorf("shard %d/4 has %d of %d units", idx, n, units)
		}
	}
}
