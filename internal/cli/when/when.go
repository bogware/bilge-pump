// Package when parses the human friendly time expressions accepted by the
// bilge-pump CLI and wizards (--at, --before, --after):
//
//	2026-03-01T14:00:00Z     RFC 3339
//	2026-03-01 14:00         local date and time
//	2026-03-01               local midnight
//	now | today | yesterday
//	2d ago | 36h ago | 1w2d ago | -6h
package when

import (
	"fmt"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/config"
)

var layouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
}

// Parse interprets s relative to now. An empty string yields the zero time.
// Times without an explicit zone are interpreted in now's location.
func Parse(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, nil
	}
	loc := now.Location()
	lower := strings.ToLower(s)
	switch lower {
	case "now":
		return now, nil
	case "today":
		y, m, d := now.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, loc), nil
	case "yesterday":
		y, m, d := now.AddDate(0, 0, -1).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, loc), nil
	}
	if rel, ok := strings.CutSuffix(lower, " ago"); ok {
		return relative(strings.TrimSpace(rel), now, s)
	}
	if strings.HasPrefix(lower, "-") {
		return relative(lower[1:], now, s)
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	for _, l := range layouts[1:] {
		if t, err := time.ParseInLocation(l, s, loc); err == nil {
			return t, nil
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", s, loc); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot parse time %q (use RFC 3339, YYYY-MM-DD[ HH:MM], now, today, yesterday, or a relative value like \"2d ago\")", s)
}

func relative(dur string, now time.Time, orig string) (time.Time, error) {
	d, err := config.ParseDuration(dur)
	if err != nil || d <= 0 {
		return time.Time{}, fmt.Errorf("cannot parse relative time %q (examples: \"2d ago\", \"36h ago\", \"1w ago\")", orig)
	}
	return now.Add(-d.D()), nil
}
