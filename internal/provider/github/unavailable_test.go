package github

import (
	"net/http"
	"testing"

	gh "github.com/google/go-github/v93/github"
)

func TestFeatureUnavailable(t *testing.T) {
	e := func(status int, msg string) error {
		return &gh.ErrorResponse{Response: &http.Response{StatusCode: status, Request: &http.Request{Method: http.MethodGet}}, Message: msg}
	}
	for _, c := range []struct {
		err  error
		want bool
	}{
		{e(403, "Secret scanning is disabled on this repository."), true},
		{e(403, "Dependabot alerts are disabled for this repository."), true},
		{e(404, "no analysis found"), true},
		{e(403, "Upgrade to GitHub Pro or make this repository public to enable this feature."), true},
		{e(404, "Branch not protected"), true},
		{e(403, "Advanced Security must be enabled for this repository to use code scanning."), true},
		{e(403, "Must have admin rights to Repository."), false}, // a permission problem: warn
		{e(404, "Not Found"), false},
		{e(500, "feature disabled"), false},
	} {
		if got := featureUnavailable(c.err); got != c.want {
			t.Errorf("featureUnavailable(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
