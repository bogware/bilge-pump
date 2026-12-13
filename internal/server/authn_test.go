package server

import "testing"

func TestSafeNext(t *testing.T) {
	for _, tc := range []struct {
		next, want string
	}{
		{"/runs?x=1", "/runs?x=1"},
		{"/runs/abc", "/runs/abc"},
		{"/", "/"},
		{"", "/"},
		{"//evil.example.com", "/"},
		{"/\\evil.example.com", "/"},
		{"/%09/evil.example.com", "/"},
		{"/%0a/evil.example.com", "/"},
		{"/%5Cevil.example.com", "/"},
		{"/%5cevil.example.com", "/"},
		{"/%2F/evil.example.com", "/"},
		{"/%252F/evil.example.com", "/"},
		{"/%2509/evil.example.com", "/"},
		{"/\t/evil.example.com", "/"},
		{"https://evil.example.com", "/"},
		{"https:evil.example.com", "/"},
		{"javascript:alert(1)", "/"},
		{"evil.example.com", "/"},
		{"/runs?next=%5C", "/"},
		{"/%zz", "/"},
	} {
		if got := safeNext(tc.next); got != tc.want {
			t.Errorf("safeNext(%q) = %q, want %q", tc.next, got, tc.want)
		}
	}
}
