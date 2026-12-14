package guard

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Request is a classifier's verdict on one HTTP request.
type Request struct {
	// Mutating is true when the request can change remote state.
	Mutating bool
	// Create is set when the request creates a new resource.
	Create *Resource
	// Target is the existing resource the request changes.
	Target *Resource
	// Delete marks a request that deletes Target itself; it must pass
	// CheckDelete (only resources bilge-pump created, with a matching ID).
	Delete bool
	// UseScope means the target is the scope declared with WithScope (the
	// URL alone does not identify it, e.g. GraphQL mutations).
	UseScope bool
	// Op describes the operation for messages, e.g. "POST /repos/o/r/issues".
	Op string
}

// Classifier inspects a request. It must not consume the body (use
// PeekBody). Returning an error refuses the request.
type Classifier func(*http.Request) (Request, error)

// IsMutatingMethod reports whether an HTTP method can change state.
func IsMutatingMethod(m string) bool {
	switch strings.ToUpper(m) {
	case http.MethodGet, http.MethodHead, http.MethodOptions, "":
		return false
	}
	return true
}

// Transport returns a RoundTripper that refuses mutating requests the guard
// attached to the request context does not allow. Requests without a guard
// may only read.
func Transport(next http.RoundTripper, classify Classifier) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	return &transport{next: next, classify: classify}
}

type transport struct {
	next     http.RoundTripper
	classify Classifier
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := Check(req, t.classify); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.next.RoundTrip(req)
}

// Check applies the guard on req's context to req.
func Check(req *http.Request, classify Classifier) error {
	op := req.Method + " " + req.URL.Host + req.URL.EscapedPath()
	var c Request
	if classify != nil {
		var err error
		if c, err = classify(req); err != nil {
			return fmt.Errorf("%w: %s refused: %w", ErrDenied, op, err)
		}
	} else {
		c.Mutating = IsMutatingMethod(req.Method)
	}
	if !c.Mutating {
		return nil
	}
	if c.Op != "" {
		op = c.Op
	}
	g := FromContext(req.Context())
	if g == nil {
		return denied("%s refused: no write permission was granted for this operation", op)
	}
	scope := ScopeFrom(req.Context())
	switch {
	case c.Create != nil:
		r := fill(*c.Create, scope)
		if err := g.CheckCreate(r); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
		return nil
	case c.Target != nil:
		t := *c.Target
		check := g.CheckWrite
		if c.Delete {
			check = g.CheckDelete
			// A delete URL may name the resource without its immutable ID
			// (GitHub's DELETE /repos/{owner}/{repo}). The ID then comes
			// from the declared scope: the caller looked the resource up
			// and confirmed it. Without one, CheckDelete refuses.
			if t.ID == "" && scope != nil && scope.ID != "" && t.nameKey() != "" && t.nameKey() == scope.nameKey() {
				t.ID = scope.ID
			}
		}
		if err := check(t); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
		// When a scope is declared, a request must stay inside it.
		if scope != nil && !within(*c.Target, *scope) {
			return denied("%s refused: it targets %s outside the declared scope %s", op, *c.Target, *scope)
		}
		return nil
	case c.UseScope && scope != nil:
		if err := g.CheckWrite(*scope); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
		return nil
	default:
		return denied("%s refused: the target of this mutating request could not be identified", op)
	}
}

// fill completes missing fields of a creation request from the scope (e.g.
// the owner of POST /user/repos).
func fill(r Resource, scope *Resource) Resource {
	if scope == nil {
		return r
	}
	if r.Owner == "" {
		r.Owner = scope.Owner
	}
	if r.Host == "" {
		r.Host = scope.Host
	}
	if r.Name == "" && r.Kind == scope.Kind {
		r.Name = scope.Name
	}
	return r
}

// within reports whether t is the scope itself or contained in it (a repo
// in an owned project or org).
func within(t, scope Resource) bool {
	if t.Provider != "" && scope.Provider != "" && !strings.EqualFold(t.Provider, scope.Provider) {
		return false
	}
	if t.idKey() != "" && t.idKey() == scope.idKey() {
		return true
	}
	if t.nameKey() != "" && t.nameKey() == scope.nameKey() {
		return true
	}
	switch scope.Kind {
	case KindProject: // ADO repo owner is "org/project"
		return t.Kind == KindRepo && strings.EqualFold(t.Owner, scope.Owner+"/"+scope.Name)
	case KindOrg:
		return strings.EqualFold(t.Owner, scope.Owner) || strings.EqualFold(t.Owner, scope.Name)
	}
	return false
}

// PeekBody returns up to limit bytes of the request body and restores the
// body for sending. Bodies larger than limit return ErrBodyTooLarge (the
// body is still restored).
func PeekBody(req *http.Request, limit int64) ([]byte, error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}
	if req.GetBody != nil {
		rc, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		b, err := io.ReadAll(io.LimitReader(rc, limit+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > limit {
			return nil, ErrBodyTooLarge
		}
		return b, nil
	}
	b, err := io.ReadAll(io.LimitReader(req.Body, limit+1))
	rest := req.Body
	req.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(b), rest), rest}
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, ErrBodyTooLarge
	}
	return b, nil
}

// ErrBodyTooLarge is returned by PeekBody.
var ErrBodyTooLarge = errors.New("request body too large to inspect")
