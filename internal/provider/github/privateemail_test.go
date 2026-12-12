package github

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/bogware/bilge-pump/internal/config"
)

func TestPrivateEmails(t *testing.T) {
	for name, tc := range map[string]struct {
		visibility any
		want       []string
	}{
		"private": {"private", []string{"octo@example.com", "work@example.com"}},
		"public":  {"public", nil},
		"unset":   {nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGitHub(t)
			f.json(http.MethodGet, "/user/emails", http.StatusOK, []map[string]any{
				{"email": "Octo@Example.com", "primary": true, "verified": true, "visibility": tc.visibility},
				{"email": "work@example.com", "primary": false, "verified": true, "visibility": nil},
				{"email": "1+octo@users.noreply.github.com", "primary": false, "verified": true, "visibility": nil},
			})
			p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
			got, err := p.PrivateEmails(context.Background(), "example-sandbox")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("no permission", func(t *testing.T) {
		f := newFakeGitHub(t)
		f.json(http.MethodGet, "/user/emails", http.StatusNotFound, map[string]any{"message": "Not Found"})
		p := newTestProvider(t, f, config.GitHubSource{Organizations: []string{"example-org"}}, nil)
		if _, err := p.PrivateEmails(context.Background(), "example-sandbox"); err == nil {
			t.Fatal("expected an error when the addresses cannot be read")
		}
	})
}
