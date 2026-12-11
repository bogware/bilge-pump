package when

import (
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	loc := time.FixedZone("TEST", 2*3600)
	now := time.Date(2026, 3, 10, 15, 30, 0, 0, loc)
	cases := []struct {
		in   string
		want time.Time
	}{
		{"", time.Time{}},
		{"now", now},
		{"today", time.Date(2026, 3, 10, 0, 0, 0, 0, loc)},
		{"Yesterday", time.Date(2026, 3, 9, 0, 0, 0, 0, loc)},
		{"2d ago", now.Add(-48 * time.Hour)},
		{"36h ago", now.Add(-36 * time.Hour)},
		{"1w2d ago", now.Add(-9 * 24 * time.Hour)},
		{"-6h", now.Add(-6 * time.Hour)},
		{"2026-01-02T03:04:05Z", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		{"2026-01-02 03:04", time.Date(2026, 1, 2, 3, 4, 0, 0, loc)},
		{"2026-01-02", time.Date(2026, 1, 2, 0, 0, 0, 0, loc)},
	}
	for _, c := range cases {
		got, err := Parse(c.in, now)
		if err != nil {
			t.Fatalf("Parse(%q): %v", c.in, err)
		}
		if !got.Equal(c.want) {
			t.Errorf("Parse(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"soon", "2d", "0d ago", "abc ago", "2026-13-01"} {
		if _, err := Parse(bad, now); err == nil {
			t.Errorf("Parse(%q) expected error", bad)
		}
	}
}
