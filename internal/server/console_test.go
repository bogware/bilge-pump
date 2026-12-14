package server

import "testing"

func TestShortID(t *testing.T) {
	for in, want := range map[string]string{
		"20261214T191742Z-a616a5cc":        "a616a5cc",
		"cf3f9a40a6e5b7d81c2e4f6a8b9c0d1e": "cf3f9a40a6e5",
		"snap-0002":                        "snap-0002",
	} {
		if got := shortID(in); got != want {
			t.Errorf("shortID(%q) = %q, want %q", in, got, want)
		}
	}
}
