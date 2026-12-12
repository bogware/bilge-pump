package config

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Duration is a time.Duration that also accepts day (d), week (w) and year
// (y = 365d) units, and combinations such as "1y6w" or "36h30m". It
// marshals to its string form.
type Duration time.Duration

// ParseDuration parses an extended duration string.
func ParseDuration(s string) (Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "0" {
		return 0, nil
	}
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
		if s == "" {
			return 0, fmt.Errorf("invalid duration %q", "-")
		}
	}
	var total time.Duration
	rest := s
	for rest != "" {
		i := 0
		for i < len(rest) && (rest[i] >= '0' && rest[i] <= '9' || rest[i] == '.') {
			i++
		}
		if i == 0 {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		num := rest[:i]
		rest = rest[i:]
		j := 0
		for j < len(rest) && (rest[j] < '0' || rest[j] > '9') && rest[j] != '.' {
			j++
		}
		unit := rest[:j]
		rest = rest[j:]
		var mult time.Duration
		switch unit {
		case "y":
			mult = 365 * 24 * time.Hour
		case "w":
			mult = 7 * 24 * time.Hour
		case "d":
			mult = 24 * time.Hour
		default:
			d, err := time.ParseDuration(num + unit)
			if err != nil {
				return 0, fmt.Errorf("invalid duration %q: %w", s, err)
			}
			if total > math.MaxInt64-d {
				return 0, fmt.Errorf("invalid duration %q: out of range", s)
			}
			total += d
			continue
		}
		f, err := strconv.ParseFloat(num, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q: %w", s, err)
		}
		v := f * float64(mult)
		// float64(math.MaxInt64) rounds up to 2^63, which no longer fits.
		if v >= float64(math.MaxInt64) || time.Duration(v) > math.MaxInt64-total {
			return 0, fmt.Errorf("invalid duration %q: out of range", s)
		}
		total += time.Duration(v)
	}
	if neg {
		total = -total
	}
	return Duration(total), nil
}

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// String formats using the largest exact day/week units where possible.
func (d Duration) String() string {
	td := time.Duration(d)
	if td == 0 {
		return "0s"
	}
	day := 24 * time.Hour
	if td%day == 0 {
		days := int64(td / day)
		if days%365 == 0 {
			return strconv.FormatInt(days/365, 10) + "y"
		}
		if days%7 == 0 {
			return strconv.FormatInt(days/7, 10) + "w"
		}
		return strconv.FormatInt(days, 10) + "d"
	}
	return td.String()
}

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// UnmarshalJSON accepts strings ("30d") and numbers (seconds).
func (d *Duration) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v, err := ParseDuration(s)
		if err != nil {
			return err
		}
		*d = v
		return nil
	}
	var secs float64
	if err := json.Unmarshal(b, &secs); err != nil {
		return fmt.Errorf("duration must be a string like \"30d\" or a number of seconds")
	}
	ns := secs * float64(time.Second)
	if math.IsNaN(ns) || math.Abs(ns) >= float64(math.MaxInt64) {
		return fmt.Errorf("duration %v seconds is out of range", secs)
	}
	*d = Duration(ns)
	return nil
}

// JSONSchema describes Duration as a string for schema generation.
func (Duration) JSONSchema() map[string]any {
	return map[string]any{
		"type":    "string",
		"pattern": `^-?([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h|d|w|y))+$|^0$`,
	}
}
