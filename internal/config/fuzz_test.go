package config

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// maskSensitiveEnv replaces credential-looking environment variables for
// the duration of a fuzz run so ${VAR} expansion never pulls real secrets
// into fuzz inputs, failures or crash reports.
func maskSensitiveEnv(f *testing.F) {
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		u := strings.ToUpper(k)
		for _, s := range []string{"PAT", "TOKEN", "SECRET", "PASS", "KEY", "CRED", "AUTH"} {
			if k != "" && strings.Contains(u, s) {
				f.Setenv(k, "masked")
				break
			}
		}
	}
}

func addExampleSeeds(f *testing.F) {
	paths, _ := filepath.Glob(filepath.Join("..", "..", "examples", "*", "bilge-pump.*"))
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		f.Add(b, uint8(slices.Index([]Encoding{YAML, TOML, JSON}, EncodingForPath(p))))
	}
}

// FuzzParse feeds arbitrary documents in every encoding to Parse. A
// successfully parsed configuration must survive Marshal and re-Parse.
func FuzzParse(f *testing.F) {
	maskSensitiveEnv(f)
	addExampleSeeds(f)
	for _, s := range []struct {
		doc string
		enc uint8
	}{
		{"version: 1\n", 0},
		{"version = 1\n", 1},
		{`{"version": 1}`, 2},
		{"version: 99\n", 0},
		{"sources: [{name: a, type: git, git: {urls: [\"https://example.com/a.git\"]}}]\n", 0},
		{"notifications:\n- name: n\n  on: [failure]\n", 0},
		{`{"notifications": [{"on": [], "events": []}]}`, 2},
		{"x: ${UNSET_FUZZ_VAR:-d} $$ ${\n", 0},
		{"a = [1, {b = 2}]\n[[c]]\n", 1},
		{"&a [*a, *a]\n", 0},
		{`{"version": 1e400}`, 2},
	} {
		f.Add([]byte(s.doc), s.enc)
	}
	f.Fuzz(func(t *testing.T, data []byte, encSel uint8) {
		if len(data) > 1<<16 {
			return
		}
		enc := []Encoding{YAML, TOML, JSON}[int(encSel)%3]
		cfg, err := Parse(data, enc)
		if err != nil {
			return
		}
		out, err := Marshal(cfg, enc)
		if err != nil {
			t.Fatalf("Marshal(%s) of a parsed config failed: %v", enc, err)
		}
		if strings.Contains(string(out), "$") {
			// Marshal emits literal values; re-parsing would expand them.
			return
		}
		again, err := Parse(out, enc)
		if err != nil {
			t.Fatalf("re-parsing marshaled %s config failed: %v\n%s", enc, err, out)
		}
		a, _ := json.Marshal(cfg)
		b, _ := json.Marshal(again)
		if string(a) != string(b) {
			t.Fatalf("%s round trip changed the config:\n%s\n%s", enc, a, b)
		}
	})
}

// FuzzExpandEnv checks ${VAR} expansion never panics and is the identity
// on text without "$".
func FuzzExpandEnv(f *testing.F) {
	for _, s := range []string{"", "a", "$", "$$", "${A}", "${A:-b}", "${", "${:-}", "$${A}", "${A}${B:-c}x"} {
		f.Add(s)
	}
	lookup := func(k string) (string, bool) {
		if k == "A" {
			return "val", true
		}
		return "", false
	}
	f.Fuzz(func(t *testing.T, s string) {
		out, err := ExpandEnv(s, lookup)
		if err == nil && !strings.Contains(s, "$") && out != s {
			t.Fatalf("ExpandEnv(%q) = %q", s, out)
		}
	})
}

// FuzzParseDuration checks ParseDuration never panics, never silently
// overflows (a non-negative input must not yield a negative value) and
// that String output parses back to the same value.
func FuzzParseDuration(f *testing.F) {
	for _, s := range []string{
		"30d", "1y6w", "36h30m", "1.5d", "-2w", "0", "", "90m", "1d12h", "abc",
		"5", "-", "1..5d", "1e9y", "9223372036s", "99999999999y", "300000y", "292y", "1y1y1y",
		"0.000000001ns", " 7d ", "1µs", ".5d", "d", "1x",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		d, err := ParseDuration(s)
		if err != nil {
			return
		}
		if !strings.HasPrefix(strings.TrimSpace(s), "-") && d < 0 {
			t.Fatalf("ParseDuration(%q) overflowed to %v", s, d.D())
		}
		back, err := ParseDuration(d.String())
		if err != nil {
			t.Fatalf("ParseDuration(%q).String() = %q does not parse: %v", s, d.String(), err)
		}
		if back != d {
			t.Fatalf("ParseDuration(%q) = %d; round trip via %q = %d", s, d, d.String(), back)
		}
	})
}

// FuzzDurationJSON checks the JSON decoder for durations (strings and
// numbers of seconds) never panics or overflows silently.
func FuzzDurationJSON(f *testing.F) {
	for _, s := range []string{`"30d"`, `3600`, `-1`, `1e300`, `-1e300`, `"x"`, `null`, `1.5`, `9223372037`, `"`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		var d Duration
		if err := d.UnmarshalJSON(b); err != nil {
			return
		}
		var secs float64
		if json.Unmarshal(b, &secs) == nil {
			want := secs * float64(time.Second)
			if math.Abs(want) < math.MaxInt64/2 && math.Abs(float64(d)-want) > 1 {
				t.Fatalf("UnmarshalJSON(%s) = %d, want ~%v", b, d, want)
			}
			if (secs > 0 && d < 0) || (secs < 0 && d > 0) {
				t.Fatalf("UnmarshalJSON(%s) overflowed to %v", b, d.D())
			}
		}
		out, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		var back Duration
		if err := json.Unmarshal(out, &back); err != nil || back != d {
			t.Fatalf("round trip %s -> %s -> %d (%v), want %d", b, out, back, err, d)
		}
	})
}

// FuzzValidateSecretRef checks that accepted references always have a
// known scheme and a non-empty value.
func FuzzValidateSecretRef(f *testing.F) {
	for _, s := range []string{"", "env:X", "file:/run/secrets/x", "plain:", "nope:x", "x", ":x", "env::", "vault:kv/data/x#k", "aws-sm:arn:aws:x"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		err := ValidateSecretRef(SecretRef(s))
		if err != nil || s == "" {
			return
		}
		scheme, rest, ok := strings.Cut(s, ":")
		if !ok || rest == "" || !slices.Contains(SecretSchemes, scheme) {
			t.Fatalf("ValidateSecretRef accepted %q", s)
		}
	})
}
