// Package gitx abstracts git operations behind an Engine interface with two
// implementations: the system git binary (full feature set, including LFS
// and bundles) and a pure-Go engine based on go-git (no external
// dependencies; no LFS, bundles or fsck --full).
package gitx

import (
	"context"
	"errors"
	"io"
)

// ErrUnsupported is returned when the engine lacks a capability.
var ErrUnsupported = errors.New("operation not supported by this git engine")

// ErrEmptyRepository is returned when the remote has no refs.
var ErrEmptyRepository = errors.New("remote repository is empty")

// ErrEmptyBundle is returned by BundleCreate when there is nothing to bundle
// (no refs, or every ref is already contained in the basis).
var ErrEmptyBundle = errors.New("nothing to bundle")

// Credentials authenticate git operations. Exactly one mechanism is used:
// HTTP basic (Username/Password), HTTP bearer (Bearer), or SSH key.
type Credentials struct {
	Username string
	Password string
	// Bearer is sent as an Authorization: Bearer header (Azure DevOps with
	// Entra ID tokens). Takes precedence over Username/Password.
	Bearer string
	// SSHKey is a PEM/OpenSSH private key for ssh URLs.
	SSHKey           []byte
	SSHKeyPassphrase string
	KnownHostsFile   string
}

// IsZero reports whether no credentials are set.
func (c Credentials) IsZero() bool {
	return c.Username == "" && c.Password == "" && c.Bearer == "" && len(c.SSHKey) == 0
}

// Ref is a reference and the object it points to.
type Ref struct {
	Name   string // full name, e.g. refs/heads/main
	Target string // object id (hex)
}

// Capabilities describes optional engine features.
type Capabilities struct {
	LFS      bool
	Bundle   bool
	FsckFull bool
	SHA256   bool
}

// MirrorOptions control mirror clone/fetch.
type MirrorOptions struct {
	Credentials Credentials
	// RefSpecs restrict fetched refs (default: +refs/*:refs/*).
	RefSpecs []string
	// ExcludeRefPrefixes drops refs with these prefixes after fetching
	// (e.g. "refs/pull/" when pull refs are not wanted).
	ExcludeRefPrefixes []string
	// Progress receives human readable progress output.
	Progress io.Writer
}

// PushOptions control pushes during restore / git-remote replication.
type PushOptions struct {
	Credentials Credentials
	// RefPrefixes selects refs to push (default: refs/heads/, refs/tags/, refs/notes/).
	RefPrefixes []string
	// Rename maps a source ref prefix to a destination prefix
	// (e.g. "refs/pull/" -> "refs/bilge-pump/pull/").
	Rename map[string]string
	// Prune deletes remote refs that do not exist locally (mirror semantics).
	Prune bool
	// Force allows non-fast-forward updates.
	Force    bool
	Progress io.Writer
}

// FsckResult reports repository integrity.
type FsckResult struct {
	OK       bool
	Output   string
	Problems []string
}

// LFSStats describes LFS content in a workspace.
type LFSStats struct {
	Objects int
	Bytes   int64
}

// Commit is one commit seen by Engine.Commits: its hash, the email
// addresses recorded for its author and committer, and its full message.
type Commit struct {
	OID            string
	AuthorEmail    string
	CommitterEmail string
	Message        string
}

// Engine performs git operations on bare repositories.
type Engine interface {
	// Name is "system" or "builtin".
	Name() string
	Capabilities() Capabilities
	// Version returns the engine version string.
	Version(ctx context.Context) (string, error)

	// Mirror creates (clone --mirror) or updates (fetch --prune) a bare
	// mirror of url at dir. Returns ErrEmptyRepository for empty remotes
	// (dir is still initialized).
	Mirror(ctx context.Context, url, dir string, opts MirrorOptions) error
	// ListRefs returns all refs of the bare repository at dir.
	ListRefs(ctx context.Context, dir string) ([]Ref, error)
	// Commits calls fn once for every commit reachable from the refs whose
	// names start with one of refPrefixes. An error from fn stops the walk
	// and is returned.
	Commits(ctx context.Context, dir string, refPrefixes []string, fn func(Commit) error) error
	// IsAncestor reports whether commit old is contained in the history of
	// commit now. It returns an error if either is not in the repository.
	IsAncestor(ctx context.Context, dir, old, now string) (bool, error)
	// Head returns the symbolic target of HEAD (e.g. refs/heads/main).
	Head(ctx context.Context, dir string) (string, error)
	// SetHead updates the symbolic HEAD.
	SetHead(ctx context.Context, dir, ref string) error
	// ObjectFormat returns "sha1" or "sha256".
	ObjectFormat(ctx context.Context, dir string) (string, error)
	// Fsck verifies repository integrity.
	Fsck(ctx context.Context, dir string) (FsckResult, error)
	// Push pushes refs from the bare repository at dir to url.
	Push(ctx context.Context, dir, url string, opts PushOptions) error
	// InitBare initializes an empty bare repository.
	InitBare(ctx context.Context, dir, objectFormat string) error
	// UpdateRefs sets refs to the given targets, deleting refs not listed
	// when prune is true (used for point-in-time restore from mirrors).
	UpdateRefs(ctx context.Context, dir string, refs []Ref, prune bool) error

	// BundleCreate writes a bundle of all refs to w. If basis is non-empty
	// the bundle is incremental and excludes objects reachable from basis.
	BundleCreate(ctx context.Context, dir string, basis []string, w io.Writer) error
	// BundleUnbundle fetches all refs from a bundle file into the bare repo.
	BundleUnbundle(ctx context.Context, dir, bundlePath string) error
	// BundleVerify checks a bundle against the repository's prerequisites.
	BundleVerify(ctx context.Context, dir, bundlePath string) error

	// LFSFetchAll downloads all LFS objects referenced by any ref into
	// lfsDir (which becomes <dir>/lfs via the lfs.storage setting).
	LFSFetchAll(ctx context.Context, dir, url, lfsDir string, creds Credentials) (LFSStats, error)
	// LFSPushAll uploads all LFS objects from lfsDir to url.
	LFSPushAll(ctx context.Context, dir, url, lfsDir string, creds Credentials) error
	// LFSCheckout populates LFS files in a working tree created by Checkout
	// using objects already present in lfsDir (no network access).
	LFSCheckout(ctx context.Context, worktree, lfsDir string) error

	// CatFile streams the contents of path at rev.
	CatFile(ctx context.Context, dir, rev, path string, w io.Writer) error
	// Archive writes a tar of the tree at rev (optionally limited to paths).
	Archive(ctx context.Context, dir, rev string, paths []string, w io.Writer) error
	// Checkout creates a working tree clone of the bare repo at dir in dst
	// with rev checked out.
	Checkout(ctx context.Context, dir, dst, rev string) error
}
