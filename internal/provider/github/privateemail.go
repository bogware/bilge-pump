package github

import (
	"context"
	"strings"
)

// PrivateEmails implements provider.PrivateEmailer. GitHub refuses (GH007)
// pushes of commits authored or committed with an address of the pushing
// account when the account keeps its addresses private and blocks command
// line pushes that expose them. Whether pushes are blocked is not visible
// through the API, so every address of an account that keeps them private
// is returned. Pushes made by a GitHub App are not subject to the check.
//
// Reading the addresses needs the user:email scope (classic tokens) or the
// email addresses permission (fine-grained tokens); without it the error is
// returned and the caller treats the risk as unknown.
func (p *Provider) PrivateEmails(ctx context.Context, owner string) ([]string, error) {
	if p.auth.method == authApp {
		return nil, nil
	}
	a, err := p.auth.forOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	var emails []obj
	if _, err := a.get(ctx, "user/emails", &emails); err != nil {
		return nil, err
	}
	private := false
	for _, e := range emails {
		if v, _ := e["visibility"].(string); v == "private" {
			private = true
		}
	}
	if !private {
		return nil, nil
	}
	var out []string
	for _, e := range emails {
		addr := strings.ToLower(strings.TrimSpace(str(e, "email")))
		if addr == "" || strings.HasSuffix(addr, "@users.noreply.github.com") {
			continue // noreply addresses are what GitHub asks pushes to use
		}
		out = append(out, addr)
	}
	return out, nil
}
