// Package guard keeps bilge-pump from changing what it backs up.
//
// The rule it enforces: bilge-pump never writes to a backup source, and it writes
// only to resources it created itself (or that an operator explicitly
// adopted). It is applied in independent layers, each failing closed:
//
//  1. Provider HTTP transports (Transport) classify every API request. Reads
//     always pass. Any mutating request needs a write-mode Guard on the
//     request context and a target the Guard allows; without a Guard,
//     mutating requests are refused.
//  2. The git engine wrapper (Git) refuses pushes without a write-mode Guard
//     and to remotes that are not owned, and marks every fetched URL as
//     protected.
//  3. The engine asks the Guard before creating, writing to or deleting a
//     restore target and records what it creates in the Ledger.
//
// Protection always wins over ownership: a resource that is (or was) a backup
// source is never writable, even if the ledger also lists it as owned.
package guard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/bogware/bilge-pump/internal/model"
)

// ErrDenied is returned (wrapped) for every refused operation.
var ErrDenied = errors.New("write guard")

// Kind is the kind of remote resource.
type Kind string

// Resource kinds.
const (
	KindRepo    Kind = "repo"    // repository (GitHub, Azure DevOps, plain git)
	KindGist    Kind = "gist"    // GitHub gist
	KindOrg     Kind = "org"     // GitHub organization or user account
	KindProject Kind = "project" // Azure DevOps project
	KindRemote  Kind = "remote"  // a git remote known only by URL
)

// Resource identifies a remote resource.
type Resource struct {
	// Provider kind ("github", "azuredevops", "plaingit", "git").
	Provider string `json:"provider"`
	// Host is the provider host, e.g. "github.com" or "dev.azure.com".
	Host string `json:"host,omitempty"`
	Kind Kind   `json:"kind"`
	// Owner is the org/user, or "organization/project" for Azure DevOps
	// repositories, or the organization for Azure DevOps projects.
	Owner string `json:"owner,omitempty"`
	Name  string `json:"name,omitempty"`
	// ID is the provider's immutable identifier, when known.
	ID string `json:"id,omitempty"`
	// URLs are git URLs of the resource (clone, push, wiki).
	URLs []string `json:"urls,omitempty"`
}

// String is a human-readable name.
func (r Resource) String() string {
	s := string(r.Kind) + " "
	switch {
	case r.Owner != "" && r.Name != "":
		s += r.Owner + "/" + r.Name
	case r.Name != "":
		s += r.Name
	case r.Owner != "":
		s += r.Owner
	case r.ID != "":
		s += r.ID
	case len(r.URLs) > 0:
		s += r.URLs[0]
	}
	if r.Host != "" {
		s += " on " + r.Host
	}
	return s
}

// nameKey identifies a resource by name (case-insensitive). Empty when the
// resource has no name.
func (r Resource) nameKey() string {
	if r.Owner == "" && r.Name == "" {
		return ""
	}
	return strings.ToLower(strings.Join([]string{r.Provider, r.Host, string(r.Kind), r.Owner, r.Name}, "|"))
}

// idKey identifies a resource by provider ID. Empty when the ID is unknown.
func (r Resource) idKey() string {
	if r.ID == "" {
		return ""
	}
	return strings.ToLower(strings.Join([]string{r.Provider, r.Host, string(r.Kind), r.ID}, "|"))
}

// FromUnit converts a unit to a Resource.
func FromUnit(u model.Unit) Resource {
	r := Resource{Provider: u.Provider, Host: strings.ToLower(u.Host), Owner: u.Owner, Name: u.Name, ID: u.ID}
	switch u.Type {
	case model.UnitOrg:
		r.Kind, r.Name = KindOrg, ""
		// Azure DevOps project units have Owner "org/project".
		if org, project, ok := strings.Cut(u.Owner, "/"); ok {
			r.Kind, r.Owner, r.Name = KindProject, org, project
		}
	case model.UnitGist:
		r.Kind = KindGist
	default:
		r.Kind = KindRepo
	}
	if u.Repo != nil {
		for _, s := range []string{u.Repo.CloneURL, u.Repo.SSHURL, u.Repo.WikiURL} {
			if s != "" {
				r.URLs = append(r.URLs, s)
			}
		}
	}
	return r
}

// Mode selects what a Guard permits.
type Mode int

// Modes.
const (
	// ReadOnly refuses every mutating operation (backup, discover, check,
	// verify).
	ReadOnly Mode = iota
	// Write permits creating new resources and writing to owned ones
	// (restore, drills, git-remote replicas).
	Write
)

func (m Mode) String() string {
	if m == Write {
		return "write"
	}
	return "read-only"
}

// Guard decides whether an operation is allowed. It is safe for concurrent
// use. A Guard belongs to one run (backup, restore, drill...).
type Guard struct {
	mode   Mode
	ledger *Ledger
	runID  string

	// protectFetches marks every git URL fetched from as protected.
	protectFetches bool

	mu        sync.Mutex
	protected index // protected for this run only (in addition to the ledger)
}

// NewCapture returns a read-only guard for capturing backup sources: every
// git URL fetched under it is recorded in the ledger as protected.
func NewCapture(ledger *Ledger, runID string) *Guard {
	g := New(ReadOnly, ledger, runID)
	g.protectFetches = true
	return g
}

// New returns a Guard. ledger may be nil (nothing owned except what this run
// creates, nothing protected except what this run marks).
func New(mode Mode, ledger *Ledger, runID string) *Guard {
	if ledger == nil {
		ledger = NewMemoryLedger()
	}
	return &Guard{mode: mode, ledger: ledger, runID: runID, protected: newIndex()}
}

// Mode returns the guard's mode.
func (g *Guard) Mode() Mode { return g.mode }

// Ledger returns the guard's ledger.
func (g *Guard) Ledger() *Ledger { return g.ledger }

// Protect marks resources as protected for this run. Persist marks them in
// the ledger as well (backups do this for every unit they read).
func (g *Guard) Protect(persist bool, rs ...Resource) error {
	g.mu.Lock()
	for _, r := range rs {
		g.protected.add(Entry{Resource: r, Role: RoleProtected, How: HowRun, RunID: g.runID})
	}
	g.mu.Unlock()
	if persist {
		return g.ledger.Protect(g.runID, rs...)
	}
	return nil
}

// ProtectURL marks a git URL as protected for this run and in the ledger.
func (g *Guard) ProtectURL(url string) error {
	if NormalizeURL(url) == "" {
		return nil
	}
	return g.Protect(true, Resource{Provider: "git", Kind: KindRemote, URLs: []string{url}})
}

func (g *Guard) isProtected(r Resource) (Entry, bool) {
	g.mu.Lock()
	e, ok := g.protected.match(r)
	g.mu.Unlock()
	if ok {
		return e, true
	}
	return g.ledger.protectedMatch(r)
}

func denied(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrDenied, fmt.Sprintf(format, args...))
}

// CheckCreate allows creating r if the guard is in write mode and r is not
// protected. Fields may be partial (e.g. the ID is unknown before creation).
func (g *Guard) CheckCreate(r Resource) error {
	if g == nil || g.mode != Write {
		return denied("creating %s refused: this operation is read-only", r)
	}
	if e, ok := g.protectedWithin(r); ok {
		return denied("creating %s refused: it is inside backup source %s (bilge-pump never adds to what it backs up; restore into a sandbox organization or project)", r, e.Resource)
	}
	for _, u := range r.URLs {
		if e, ok := g.protectedRemote(u); ok {
			return denied("creating %s refused: it is inside backup source %s (bilge-pump never adds to what it backs up; restore into a sandbox organization or project)", RedactURL(u), e.Resource)
		}
	}
	return nil
}

// protectedRemote reports whether a git URL names a repository that is, or
// sits inside, a protected organization, project or repository. Protection
// recorded by name does not carry URLs, so the URL is mapped to the
// provider resources it may name.
func (g *Guard) protectedRemote(url string) (Entry, bool) {
	for _, c := range URLResources(url) {
		if e, ok := g.protectedWithin(c); ok {
			return e, true
		}
	}
	return Entry{}, false
}

// Created records that this run created r; r becomes owned.
func (g *Guard) Created(r Resource) error {
	if err := g.CheckCreate(r); err != nil {
		return err
	}
	return g.ledger.Own(Entry{Resource: r, Role: RoleOwned, How: HowCreated, RunID: g.runID})
}

// CheckWrite allows changing r if the guard is in write mode, r is not
// protected and r is owned (created by bilge-pump or adopted).
func (g *Guard) CheckWrite(r Resource) error {
	if g == nil || g.mode != Write {
		return denied("changing %s refused: this operation is read-only", r)
	}
	if e, ok := g.protectedWithin(r); ok {
		return denied("changing %s refused: it is (inside) backup source %s", r, e.Resource)
	}
	if !g.owns(r) {
		return denied("changing %s refused: bilge-pump did not create it (adopt it explicitly with `bilge-pump guard adopt` if it is a dedicated restore target)", r)
	}
	return nil
}

// owns reports whether r, or a project/org containing it, is owned.
func (g *Guard) owns(r Resource) bool {
	if _, ok := g.ledger.ownedMatch(r); ok {
		return true
	}
	for _, c := range Containers(r) {
		if _, ok := g.ledger.ownedMatch(c); ok {
			return true
		}
	}
	return false
}

// protectedWithin reports whether r or anything containing it is protected.
// Everything inside a backed-up organization, user account or project is an
// input: bilge-pump neither changes it nor adds to it.
func (g *Guard) protectedWithin(r Resource) (Entry, bool) {
	if e, ok := g.isProtected(r); ok {
		return e, true
	}
	for _, c := range Containers(r) {
		if e, ok := g.isProtected(c); ok {
			return e, true
		}
	}
	return Entry{}, false
}

// Container returns the resource that directly contains r: the project
// (Azure DevOps) or organization/user (GitHub) of a repository, or the
// organization of an Azure DevOps project.
func Container(r Resource) (Resource, bool) {
	switch {
	case r.Kind == KindRepo && r.Owner != "":
		if org, project, ok := strings.Cut(r.Owner, "/"); ok {
			return Resource{Provider: r.Provider, Host: r.Host, Kind: KindProject, Owner: org, Name: project}, true
		}
		return Resource{Provider: r.Provider, Host: r.Host, Kind: KindOrg, Owner: r.Owner}, true
	case r.Kind == KindProject && r.Owner != "":
		return Resource{Provider: r.Provider, Host: r.Host, Kind: KindOrg, Owner: r.Owner}, true
	case r.Kind == KindGist && r.Owner != "":
		return Resource{Provider: r.Provider, Host: r.Host, Kind: KindOrg, Owner: r.Owner}, true
	}
	return Resource{}, false
}

// Containers returns every resource containing r, innermost first.
func Containers(r Resource) []Resource {
	var out []Resource
	for c, ok := Container(r); ok; c, ok = Container(c) {
		out = append(out, c)
	}
	return out
}

// CheckDelete allows deleting r only if bilge-pump created it (adopted resources
// are never deleted) and it is not protected.
func (g *Guard) CheckDelete(r Resource) error {
	if err := g.CheckWrite(r); err != nil {
		return err
	}
	e, _ := g.ledger.ownedMatch(r)
	if e.How != HowCreated {
		return denied("deleting %s refused: bilge-pump did not create it (%s)", r, e.How)
	}
	if r.ID == "" || e.ID == "" {
		return denied("deleting %s refused: its immutable ID is unknown, so it cannot be confirmed as the resource bilge-pump created", r)
	}
	return nil
}

// OwnContained records r as owned because a container of it is owned (e.g.
// an Azure DevOps repository in a project bilge-pump created), so later pushes to
// its URLs are recognized. It cannot make r deletable.
func (g *Guard) OwnContained(r Resource) error {
	if err := g.CheckWrite(r); err != nil {
		return err
	}
	if e, ok := g.ledger.ownedMatch(r); ok && (e.How == HowCreated || e.How == HowAdopted) && covers(e.Resource, r) {
		return nil
	}
	return g.ledger.Own(Entry{Resource: r, How: HowContained, RunID: g.runID})
}

// Deleted removes r from the owned set after a successful delete.
func (g *Guard) Deleted(r Resource) error { return g.ledger.Forget(r) }

// CheckPush allows pushing to a git URL if the guard is in write mode, the
// URL is not protected and it belongs to an owned resource.
func (g *Guard) CheckPush(url string) error {
	r := Resource{Provider: "git", Kind: KindRemote, URLs: []string{url}}
	if g == nil || g.mode != Write {
		return denied("pushing to %s refused: this operation is read-only", RedactURL(url))
	}
	if e, ok := g.isProtected(r); ok {
		return denied("pushing to %s refused: it is backup source %s", RedactURL(url), e.Resource)
	}
	if e, ok := g.protectedRemote(url); ok {
		return denied("pushing to %s refused: it is (inside) backup source %s", RedactURL(url), e.Resource)
	}
	if _, ok := g.ledger.ownedMatch(r); !ok {
		return denied("pushing to %s refused: bilge-pump did not create that repository", RedactURL(url))
	}
	return nil
}

// OwnsURL reports whether a git URL belongs to an owned, unprotected
// resource.
func (g *Guard) OwnsURL(url string) bool { return g.CheckPush(url) == nil }

// ClaimEmptyRemote records a plain git remote that the caller has verified
// to be empty (no refs) as owned: bilge-pump is about to populate it. Protected
// remotes are refused.
func (g *Guard) ClaimEmptyRemote(url string) error {
	r := Resource{Provider: "git", Kind: KindRemote, URLs: []string{url}}
	if err := g.CheckCreate(r); err != nil {
		return err
	}
	return g.ledger.Own(Entry{Resource: r, Role: RoleOwned, How: HowClaimed, RunID: g.runID})
}

// ---------------------------------------------------------------------------
// Context
// ---------------------------------------------------------------------------

type ctxKey int

const (
	guardKey ctxKey = iota
	scopeKey
)

// WithGuard attaches g to ctx.
func WithGuard(ctx context.Context, g *Guard) context.Context {
	return context.WithValue(ctx, guardKey, g)
}

// FromContext returns the guard attached to ctx, or nil.
func FromContext(ctx context.Context) *Guard {
	g, _ := ctx.Value(guardKey).(*Guard)
	return g
}

// WithScope declares the resource that mutating requests made with ctx act
// on, for requests whose URL does not identify it (e.g. GraphQL mutations).
func WithScope(ctx context.Context, r Resource) context.Context {
	return context.WithValue(ctx, scopeKey, &r)
}

// ScopeFrom returns the scope declared with WithScope, or nil.
func ScopeFrom(ctx context.Context) *Resource {
	r, _ := ctx.Value(scopeKey).(*Resource)
	return r
}
