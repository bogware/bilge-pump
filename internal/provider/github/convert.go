package github

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"

	"golang.org/x/crypto/nacl/box"
)

// sealSecret encrypts value for GitHub's secrets API using a libsodium
// sealed box with the repository/organization/environment public key.
func sealSecret(publicKeyB64, value string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(publicKeyB64)
	if err != nil {
		return "", fmt.Errorf("decoding public key: %w", err)
	}
	if len(raw) != 32 {
		return "", errors.New("public key must be 32 bytes")
	}
	var pk [32]byte
	copy(pk[:], raw)
	sealed, err := box.SealAnonymous(nil, []byte(value), &pk, rand.Reader)
	if err != nil {
		return "", fmt.Errorf("encrypting secret: %w", err)
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// protectionRequest converts a GET branch protection document into the body
// accepted by PUT .../branches/{branch}/protection. Users are mapped with
// mapUser; app restrictions are carried by slug.
func protectionRequest(p obj, mapUser func(string) string) obj {
	req := obj{}
	if rsc := sub(p, "required_status_checks"); rsc != nil {
		checks := []obj{}
		for _, c := range arr(rsc, "checks") {
			// app_id is installation specific: let any app satisfy the check.
			checks = append(checks, obj{"context": c["context"]})
		}
		if len(checks) == 0 {
			for _, ctx := range strs(rsc, "contexts") {
				checks = append(checks, obj{"context": ctx})
			}
		}
		req["required_status_checks"] = obj{"strict": boolean(rsc, "strict"), "checks": checks}
	} else {
		req["required_status_checks"] = nil
	}
	req["enforce_admins"] = boolean(sub(p, "enforce_admins"), "enabled")
	if rpr := sub(p, "required_pull_request_reviews"); rpr != nil {
		r := obj{
			"dismiss_stale_reviews":      boolean(rpr, "dismiss_stale_reviews"),
			"require_code_owner_reviews": boolean(rpr, "require_code_owner_reviews"),
			"require_last_push_approval": boolean(rpr, "require_last_push_approval"),
		}
		if n := str(rpr, "required_approving_review_count"); n != "" {
			v, _ := strconv.Atoi(n)
			r["required_approving_review_count"] = v
		}
		if dr := sub(rpr, "dismissal_restrictions"); dr != nil {
			r["dismissal_restrictions"] = actorLists(dr, mapUser, false)
		}
		if bp := sub(rpr, "bypass_pull_request_allowances"); bp != nil {
			r["bypass_pull_request_allowances"] = actorLists(bp, mapUser, true)
		}
		req["required_pull_request_reviews"] = r
	} else {
		req["required_pull_request_reviews"] = nil
	}
	if rs := sub(p, "restrictions"); rs != nil {
		req["restrictions"] = actorLists(rs, mapUser, true)
	} else {
		req["restrictions"] = nil
	}
	for _, k := range []string{"required_linear_history", "allow_force_pushes", "allow_deletions", "block_creations", "required_conversation_resolution", "lock_branch", "allow_fork_syncing"} {
		if s := sub(p, k); s != nil {
			req[k] = boolean(s, "enabled")
		}
	}
	return req
}

func actorLists(o obj, mapUser func(string) string, apps bool) obj {
	users := []string{}
	for _, u := range arr(o, "users") {
		if l := mapUser(str(u, "login")); l != "" {
			users = append(users, l)
		}
	}
	teams := []string{}
	for _, t := range arr(o, "teams") {
		if s := str(t, "slug"); s != "" {
			teams = append(teams, s)
		}
	}
	out := obj{"users": users, "teams": teams}
	if apps {
		list := []string{}
		for _, a := range arr(o, "apps") {
			if s := str(a, "slug"); s != "" {
				list = append(list, s)
			}
		}
		out["apps"] = list
	}
	return out
}

// portableRuleset strips identifiers that only make sense in the source
// organization. It returns the create body and descriptions of dropped
// elements for manual follow-up.
func portableRuleset(r obj) (obj, []string) {
	body := obj{
		"name":        r["name"],
		"target":      r["target"],
		"enforcement": r["enforcement"],
	}
	var dropped []string
	var actors []obj
	for _, a := range arr(r, "bypass_actors") {
		switch str(a, "actor_type") {
		case "OrganizationAdmin", "DeployKey", "EnterpriseOwner":
			actors = append(actors, a)
		case "RepositoryRole":
			// Built-in repository roles (1-5) have stable IDs everywhere.
			if id := num(a, "actor_id"); id >= 1 && id <= 5 {
				actors = append(actors, a)
			} else {
				dropped = append(dropped, "custom role bypass actor "+str(a, "actor_id"))
			}
		default:
			dropped = append(dropped, fmt.Sprintf("%s bypass actor %s", str(a, "actor_type"), str(a, "actor_id")))
		}
	}
	if actors == nil {
		actors = []obj{}
	}
	body["bypass_actors"] = actors
	if c := sub(r, "conditions"); c != nil {
		if _, ok := c["repository_id"]; ok {
			delete(c, "repository_id")
			dropped = append(dropped, "repository ID targeting conditions")
		}
		if len(c) > 0 {
			body["conditions"] = c
		}
	}
	var rules []any
	for _, rule := range arr(r, "rules") {
		if params := sub(rule, "parameters"); params != nil {
			for _, chk := range arr(params, "required_status_checks") {
				delete(chk, "integration_id")
			}
			for _, wf := range arr(params, "workflows") {
				if _, ok := wf["repository_id"]; ok {
					dropped = append(dropped, "required workflow "+str(wf, "path"))
				}
			}
		}
		rules = append(rules, rule)
	}
	if rules == nil {
		rules = []any{}
	}
	body["rules"] = rules
	return body, dropped
}
