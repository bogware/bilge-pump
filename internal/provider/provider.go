// Package provider defines the interface implemented by VCS platforms
// (GitHub, Azure DevOps, ...) and a registry to construct them from config.
package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/gitx"
	"github.com/bogware/bilge-pump/internal/model"
)

// ErrNotImplemented is returned by stub providers and unsupported operations.
var ErrNotImplemented = errors.New("not implemented by this provider")

// Capabilities describes what a provider can back up and restore.
type Capabilities struct {
	// Backup lists artifact kinds the provider can export.
	Backup model.ArtifactSet
	// Restore lists artifact kinds the provider can import.
	Restore model.ArtifactSet
	// CreateRepos reports whether EnsureRepo can create repositories.
	CreateRepos bool
	// UnitTypes the provider discovers.
	UnitTypes []model.UnitType
}

// Provider is a configured VCS platform instance.
type Provider interface {
	// Name is the configured source name.
	Name() string
	// Kind is the provider type, e.g. "github".
	Kind() string
	Capabilities() Capabilities

	// Check verifies connectivity and credentials, returning a human readable
	// description of the authenticated identity and any permission warnings.
	Check(ctx context.Context) (CheckResult, error)

	// Discover enumerates units within the configured scope. Scope filters
	// (config.Scope) are applied by the caller through Filter; providers only
	// need to honour the structural scope (orgs/projects/users/repositories).
	// fn is called for each unit; returning an error stops discovery.
	Discover(ctx context.Context, fn func(model.Unit) error) error

	// GitCredentials returns credentials for cloning/pushing the unit's git
	// repositories (main and wiki).
	GitCredentials(ctx context.Context, u model.Unit) (gitx.Credentials, error)

	// Export writes metadata for the requested kinds into w. Git kinds
	// (git, pull-refs, lfs, wiki) are handled by the engine and must be
	// ignored. Kinds the provider cannot export must be reported through
	// w.Skip. A returned error fails the unit; partial problems should be
	// reported with w.Warn instead.
	Export(ctx context.Context, u model.Unit, kinds model.ArtifactSet, w MetadataWriter) error

	// EnsureRepo makes sure a repository exists at target (creating it when
	// allowed) and returns the resulting unit with clone URLs populated.
	EnsureRepo(ctx context.Context, target RepoTarget, source *model.UnitManifest) (model.Unit, error)

	// Import restores metadata kinds from r into the target unit.
	Import(ctx context.Context, target model.Unit, kinds model.ArtifactSet, r MetadataReader, opts ImportOptions) (*ImportReport, error)
}

// CheckResult is returned by Provider.Check.
type CheckResult struct {
	// Identity is who the credentials authenticate as, when there is one.
	Identity string `json:"identity"`
	// Summary describes the check when there is no identity (e.g. plain git
	// remotes, which are not contacted).
	Summary  string   `json:"summary,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// RateLimit describes remaining API budget, when known.
	RateLimit string `json:"rateLimit,omitempty"`
}

// RepoTarget identifies where to restore a repository.
type RepoTarget struct {
	Owner string // org/user (GitHub) or "organization/project" (Azure DevOps)
	Name  string
	// Visibility to use when creating ("" = same as source, or private).
	Visibility string
	// Create allows creating the repository when missing.
	Create bool
	// AllowExisting allows restoring into an existing non-empty repository.
	AllowExisting bool
}

// ImportOptions control metadata restore behaviour.
type ImportOptions struct {
	// UserMap maps source logins/emails to target logins.
	UserMap map[string]string
	// Attribution adds "Originally created by X on DATE" notes (default true).
	Attribution bool
	// DryRun reports what would be done without changing the target.
	DryRun bool
	// SourceUnit is the unit the metadata was captured from.
	SourceUnit model.Unit
	// NotifyUsers lets the restore notify people (assignments, review
	// requests, watchers, @mentions). Default false: restored items are not
	// assigned to anyone unless UserMap maps the user, providers ask the API
	// to suppress notifications where it can, and mentions are neutralized.
	NotifyUsers bool
}

// WriteAccessReporter is implemented by providers that can tell whether
// their configured credential is able to change remote state. bilge-pump only
// needs read access to back up; doctor warns about writable source
// credentials.
type WriteAccessReporter interface {
	// WriteAccess reports whether the credential can write. known is false
	// when the provider cannot tell (e.g. fine-grained tokens); detail names
	// the risky scopes or explains why it is unknown.
	WriteAccess(ctx context.Context) (canWrite, known bool, detail string, err error)
}

// Fingerprinter is implemented by providers that can cheaply tell whether a
// repository's metadata changed. It lets a run keep the existing snapshot of
// a quiet repository instead of exporting everything again.
type Fingerprinter interface {
	// Fingerprints returns, by unit key, a string that changes whenever the
	// platform signals activity in the unit (issues, pull requests,
	// releases, settings, ...). Git refs are compared by the engine and need
	// not be included. Units whose state cannot be determined are left out,
	// and are then captured in full. An error reports why units are
	// missing; the returned map is still valid. kinds are the artifacts the
	// run captures; providers may ignore activity in other kinds.
	Fingerprints(ctx context.Context, units []model.Unit, kinds model.ArtifactSet) (map[string]string, error)
}

// ImportReport summarises a metadata restore.
type ImportReport struct {
	Created  map[model.ArtifactKind]int `json:"created"`
	Skipped  map[model.ArtifactKind]int `json:"skipped"`
	Warnings []string                   `json:"warnings,omitempty"`
	// PlaceholderSecrets lists secrets created with placeholder values that
	// an operator must update. Format: "scope: NAME".
	PlaceholderSecrets []string `json:"placeholderSecrets,omitempty"`
	// ManualSteps lists follow-ups that could not be automated.
	ManualSteps []string `json:"manualSteps,omitempty"`
}

// NewImportReport returns an initialized report.
func NewImportReport() *ImportReport {
	return &ImportReport{Created: map[model.ArtifactKind]int{}, Skipped: map[model.ArtifactKind]int{}}
}

// MetadataWriter receives exported metadata for a unit. Implementations
// write into the unit workspace's metadata directory.
type MetadataWriter interface {
	// Records opens a JSONL stream for kind, stored as metadata/<name>.jsonl.
	// One kind may produce several named streams (e.g. "issues",
	// "issue_comments"). The returned writer must be closed.
	Records(kind model.ArtifactKind, name string) (RecordWriter, error)
	// Document stores a single JSON document as metadata/<name>.json.
	Document(kind model.ArtifactKind, name string, v any) error
	// Attachment stores a binary blob under metadata/attachments/<name>.
	// Returns the workspace-relative path to reference from records.
	Attachment(kind model.ArtifactKind, name string, r io.Reader) (string, error)
	// Skip records that kind was requested but not captured.
	Skip(kind model.ArtifactKind, reason string)
	// Warn records a non-fatal problem.
	Warn(format string, args ...any)
	// Unavailable records a part that was not captured because the feature
	// is disabled or not offered (plan, server version, owner type): there
	// is nothing to lose, so it is a note, not a warning.
	Unavailable(what, reason string)
}

// RecordWriter writes JSON records one per line.
type RecordWriter interface {
	Write(v any) error
	Close() error
}

// MetadataReader reads metadata from a materialized workspace.
type MetadataReader interface {
	// Records iterates metadata/<name>.jsonl, decoding each line into a new
	// value via fn(decode). Missing streams are not an error.
	Records(name string, fn func(decode func(v any) error) error) error
	// Document decodes metadata/<name>.json into v. Returns os.ErrNotExist
	// if missing.
	Document(name string, v any) error
	// Attachment opens a workspace-relative attachment path.
	Attachment(path string) (io.ReadCloser, error)
	// Has reports whether metadata/<name>.jsonl or .json exists.
	Has(name string) bool
}

// Options are passed to provider factories.
type Options struct {
	// Secrets resolves secret references.
	Secrets func(ctx context.Context, ref config.SecretRef) (string, error)
	// UserAgent for API requests.
	UserAgent string
	// Logger receives operational messages (long rate limit waits); nil
	// discards them.
	Logger *slog.Logger
}

// Factory constructs a provider from a source config.
type Factory func(ctx context.Context, src config.Source, opts Options) (Provider, error)

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
)

// Register makes a provider kind available. Called from init functions.
func Register(kind string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := factories[kind]; dup {
		panic("provider: duplicate registration of " + kind)
	}
	factories[kind] = f
}

// Kinds returns registered provider kinds.
func Kinds() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(factories))
	for k := range factories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// New constructs the provider for src.
func New(ctx context.Context, src config.Source, opts Options) (Provider, error) {
	mu.RLock()
	f, ok := factories[src.Type]
	mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown provider type %q (available: %v)", src.Type, Kinds())
	}
	return f(ctx, src, opts)
}

// Extra keys a provider sets on the target unit EnsureRepo returns.
const (
	// ExtraCommitLinksDisabled ("true") reports that the target repository
	// no longer acts on work item mentions in pushed commit messages, so the
	// engine need not check them (see CommitLinkDisabler).
	ExtraCommitLinksDisabled = "commitLinksDisabled"
	// ExtraCommitLinksError says why turning commit links off failed.
	ExtraCommitLinksError = "commitLinksError"
)

// CommitLinkDisabler is implemented by providers whose servers act on
// mentions in pushed commit messages (Azure Repos links and resolves work
// items mentioned as "#12") and whose EnsureRepo turns that off on the
// target repository, reporting success with ExtraCommitLinksDisabled. The
// engine checks commit messages only when it could not.
type CommitLinkDisabler interface {
	DisablesCommitLinks() bool
}

// DefaultBranchSetter is implemented by providers that can point a restored
// repository's default branch at ref (a full ref name such as
// "refs/heads/main") after its history is pushed. Without it, or if it
// fails, the restore reports a manual step.
type DefaultBranchSetter interface {
	SetDefaultBranch(ctx context.Context, target model.Unit, ref string) error
}

// PrivateEmailer is implemented by providers whose server may refuse a push
// of commits that carry the pushing account's private email address (GitHub
// GH007). PrivateEmails returns those addresses, lowercased, for pushes to
// owner; nil when the server cannot refuse the push for that reason, for
// example when the push is made by an app. An error means it is unknown.
type PrivateEmailer interface {
	PrivateEmails(ctx context.Context, owner string) ([]string, error)
}
